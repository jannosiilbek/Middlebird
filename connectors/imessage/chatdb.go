package imessage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNoAccess means macOS denied reading the Messages database: the process
// lacks Full Disk Access.
var ErrNoAccess = errors.New("macOS denied access to ~/Library/Messages/chat.db; grant Full Disk Access (System Settings › Privacy & Security › Full Disk Access) to the app that runs `middlebird serve`, then wait up to a minute")

// chatDB reads Messages.app's chat.db, strictly read-only. Messages.app keeps
// writing it; SQLite's WAL lets us read consistent snapshots meanwhile.
type chatDB struct {
	db   *sql.DB
	path string
	// version is a connection held for PRAGMA data_version, which is only
	// comparable on the same connection.
	version *sql.Conn
	// Optional message columns, which older macOS versions lack. Missing ones
	// are selected as constants.
	dateEdited, dateRetracted, threadOriginator, isAudio, isDelivered string
	isArchived, isSticker, fileName                                   string
	assocGUID, assocEmoji                                             string
}

// Columns chat.db must have. Apple only adds columns, so a missing one means
// the schema changed in a way this connector does not understand.
var requiredColumns = map[string][]string{
	"message":                 {"guid", "text", "attributedBody", "handle_id", "is_from_me", "date", "item_type", "associated_message_type", "cache_has_attachments", "is_read", "error", "is_sent"},
	"chat":                    {"guid", "chat_identifier", "style", "display_name", "service_name"},
	"handle":                  {"id"},
	"chat_message_join":       {"chat_id", "message_id"},
	"chat_handle_join":        {"chat_id", "handle_id"},
	"attachment":              {"mime_type", "transfer_name", "total_bytes"},
	"message_attachment_join": {"message_id", "attachment_id"},
}

func openChatDB(ctx context.Context, path string) (*chatDB, error) {
	f, err := os.Open(path) // #nosec G304 -- fixed location of the Messages database
	if errors.Is(err, os.ErrPermission) {
		return nil, ErrNoAccess
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s does not exist; open Messages.app and sign in to iMessage first", path)
	}
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	db, err := sqlindex.OpenReadOnly(path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(3)
	c := &chatDB{db: db, path: path}
	err = c.checkSchema(ctx)
	if err == nil {
		c.version, err = db.Conn(ctx)
	}
	if err != nil {
		_ = db.Close()
		if isAuthErr(err) {
			return nil, ErrNoAccess
		}
		return nil, err
	}
	return c, nil
}

// DataVersion is SQLite's data_version on the held connection: it changes
// whenever another connection (Messages.app) commits. Empty on error.
func (c *chatDB) DataVersion(ctx context.Context) string {
	var v string
	if err := c.version.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&v); err != nil {
		return ""
	}
	return v
}

func isAuthErr(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "authorization denied") || strings.Contains(s, "operation not permitted") || strings.Contains(s, "unable to open")
}

func (c *chatDB) Close() error {
	_ = c.version.Close()
	return c.db.Close()
}

func (c *chatDB) columns(ctx context.Context, table string) (map[string]bool, error) {
	names, err := sqlindex.QueryStrings(ctx, c.db, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for _, n := range names {
		cols[n] = true
	}
	return cols, nil
}

func (c *chatDB) checkSchema(ctx context.Context) error {
	all := map[string]map[string]bool{}
	for table, want := range requiredColumns {
		cols, err := c.columns(ctx, table)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			return fmt.Errorf("chat.db has no %s table; this macOS version's Messages database is not supported", table)
		}
		for _, w := range want {
			if !cols[w] {
				return fmt.Errorf("chat.db table %s has no %s column; this macOS version's Messages database is not supported", table, w)
			}
		}
		all[table] = cols
	}
	// opt returns alias.col if the column exists, else the fallback constant.
	opt := func(table, alias, col, fallback string) string {
		if all[table][col] {
			return alias + "." + col
		}
		return fallback
	}
	c.dateEdited = opt("message", "m", "date_edited", "0")
	c.dateRetracted = opt("message", "m", "date_retracted", "0")
	c.threadOriginator = opt("message", "m", "thread_originator_guid", "NULL")
	c.isAudio = opt("message", "m", "is_audio_message", "0")
	c.isDelivered = opt("message", "m", "is_delivered", "0")
	c.isArchived = opt("chat", "ch", "is_archived", "0")
	c.isSticker = opt("attachment", "a", "is_sticker", "0")
	c.fileName = opt("attachment", "a", "filename", "''")
	c.assocGUID = opt("message", "m", "associated_message_guid", "NULL")
	c.assocEmoji = opt("message", "m", "associated_message_emoji", "NULL")
	return nil
}

// --- rows ---

// msgRow is one message as stored in chat.db, joined with its chat.
type msgRow struct {
	RowID         int64
	GUID          string
	Text          string
	Body          []byte
	FromMe        bool
	Date          int64
	DateEdited    int64
	DateRetracted int64
	ThreadGUID    string
	HasAttachment bool
	Audio         bool
	ChatIdent     string
	ChatStyle     int
	Handle        string
	Error         int
	Sent          bool
	Delivered     bool
	// A tapback (reaction) row: its kind (associated_message_type), the
	// message it is on and, for an emoji tapback, the emoji.
	Tapback      int
	TapbackOn    string
	TapbackEmoji string
}

// appleEpoch is 2001-01-01T00:00:00Z, the reference date of chat.db times.
const appleEpoch = 978307200

// appleTime converts a chat.db date: nanoseconds since 2001 on current
// macOS, seconds on very old databases.
func appleTime(v int64) time.Time {
	switch {
	case v <= 0:
		return time.Time{}
	case v > 1e14:
		return time.Unix(appleEpoch, v).UTC()
	default:
		return time.Unix(appleEpoch+v, 0).UTC()
	}
}

func (c *chatDB) messageSelect() string {
	return `SELECT m.ROWID, COALESCE(m.guid, ''), COALESCE(m.text, ''), m.attributedBody, COALESCE(m.is_from_me, 0), COALESCE(m.date, 0),
		COALESCE(` + c.dateEdited + `, 0), COALESCE(` + c.dateRetracted + `, 0), COALESCE(` + c.threadOriginator + `, ''),
		COALESCE(m.cache_has_attachments, 0), COALESCE(` + c.isAudio + `, 0), COALESCE(ch.chat_identifier, ''), COALESCE(ch.style, 0),
		COALESCE(h.id, ''), COALESCE(m.error, 0), COALESCE(m.is_sent, 0), COALESCE(` + c.isDelivered + `, 0),
		COALESCE(m.associated_message_type, 0), COALESCE(` + c.assocGUID + `, ''), COALESCE(` + c.assocEmoji + `, '')
	FROM message m
	JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
	JOIN chat ch ON ch.ROWID = cmj.chat_id
	LEFT JOIN handle h ON h.ROWID = m.handle_id
	WHERE COALESCE(m.item_type, 0) = 0 AND `
}

// Rows by associated_message_type: plain messages, and tapbacks (2000 to
// 2006 set one, 3000 to 3006 take it back; sticker tapbacks are left out).
const (
	plainRows       = `COALESCE(m.associated_message_type, 0) = 0`
	plainOrTapbacks = `(COALESCE(m.associated_message_type, 0) = 0 OR m.associated_message_type BETWEEN 2000 AND 2006 OR m.associated_message_type BETWEEN 3000 AND 3006)`
)

func (c *chatDB) queryMessages(ctx context.Context, where string, args ...any) ([]msgRow, error) {
	rows, err := c.db.QueryContext(ctx, c.messageSelect()+where, args...) // #nosec G202 -- column names and conditions are constants
	return sqlindex.Collect(rows, err, func(rs sqlindex.Scanner) (msgRow, error) {
		var r msgRow
		var fromMe, att, audio, sent, delivered int
		err := rs.Scan(&r.RowID, &r.GUID, &r.Text, &r.Body, &fromMe, &r.Date, &r.DateEdited, &r.DateRetracted, &r.ThreadGUID,
			&att, &audio, &r.ChatIdent, &r.ChatStyle, &r.Handle, &r.Error, &sent, &delivered, &r.Tapback, &r.TapbackOn, &r.TapbackEmoji)
		r.FromMe, r.HasAttachment, r.Audio, r.Sent, r.Delivered = fromMe != 0, att != 0, audio != 0, sent != 0, delivered != 0
		return r, err
	})
}

// MessagesAfter returns up to limit messages and tapbacks with ROWID >
// after, oldest first.
func (c *chatDB) MessagesAfter(ctx context.Context, after int64, limit int) ([]msgRow, error) {
	return c.queryMessages(ctx, plainOrTapbacks+` AND m.ROWID > ? ORDER BY m.ROWID LIMIT ?`, after, limit)
}

// TapbacksUpTo returns the tapbacks with ROWID <= upTo, oldest first.
func (c *chatDB) TapbacksUpTo(ctx context.Context, upTo int64) ([]msgRow, error) {
	return c.queryMessages(ctx, plainOrTapbacks+` AND COALESCE(m.associated_message_type, 0) != 0 AND m.ROWID <= ? ORDER BY m.ROWID`, upTo)
}

// ChangedSince returns messages edited or unsent after the given chat.db
// time (both columns are nanoseconds since 2001).
func (c *chatDB) ChangedSince(ctx context.Context, since int64) ([]msgRow, error) {
	if c.dateEdited == "0" && c.dateRetracted == "0" {
		return nil, nil
	}
	return c.queryMessages(ctx, plainRows+` AND (COALESCE(`+c.dateEdited+`, 0) > ? OR COALESCE(`+c.dateRetracted+`, 0) > ?) ORDER BY m.ROWID`, since, since)
}

// SentAfter returns the user's own messages in a conversation with ROWID >
// after, oldest first. Used to confirm a send.
func (c *chatDB) SentAfter(ctx context.Context, chatIdent string, after int64) ([]msgRow, error) {
	return c.queryMessages(ctx, plainRows+` AND m.ROWID > ? AND m.is_from_me = 1 AND ch.chat_identifier = ? ORDER BY m.ROWID`, after, chatIdent)
}

// MessageByRowID re-reads one message, e.g. to follow its send status.
func (c *chatDB) MessageByRowID(ctx context.Context, rowID int64) (msgRow, error) {
	rs, err := c.queryMessages(ctx, plainRows+` AND m.ROWID = ? LIMIT 1`, rowID)
	if err != nil {
		return msgRow{}, err
	}
	if len(rs) == 0 {
		return msgRow{}, sql.ErrNoRows
	}
	return rs[0], nil
}

// MaxRowID returns the newest message's ROWID.
func (c *chatDB) MaxRowID(ctx context.Context) (int64, error) {
	var n int64
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(ROWID), 0) FROM message`).Scan(&n)
	return n, err
}

// attachmentRow describes a message's first attachment.
type attachmentRow struct {
	MIMEType string
	Name     string
	Size     int64
	Sticker  bool
}

// Attachment returns the first attachment of a message, if any.
func (c *chatDB) Attachment(ctx context.Context, messageRowID int64) (*attachmentRow, error) {
	var a attachmentRow
	var sticker int
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(a.mime_type, ''), COALESCE(a.transfer_name, ''), COALESCE(a.total_bytes, 0), COALESCE(`+c.isSticker+`, 0)
		FROM attachment a JOIN message_attachment_join maj ON maj.attachment_id = a.ROWID
		WHERE maj.message_id = ? ORDER BY a.ROWID LIMIT 1`, messageRowID).Scan(&a.MIMEType, &a.Name, &a.Size, &sticker) // #nosec G202 -- constant column name
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.Sticker = sticker != 0
	return &a, nil
}

// AttachmentPath returns where the first attachment of message guid is on
// disk, as chat.db records it (often starting with ~/), or "".
func (c *chatDB) AttachmentPath(ctx context.Context, guid string) (string, error) {
	var p string
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(`+c.fileName+`, '') FROM attachment a JOIN message_attachment_join maj ON maj.attachment_id = a.ROWID
		JOIN message m ON m.ROWID = maj.message_id WHERE m.guid = ? ORDER BY a.ROWID LIMIT 1`, guid).Scan(&p) // #nosec G202 -- constant column name
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return p, err
}

// chatRow is a row of the chat table. Several rows can share one
// chat_identifier (the same person over iMessage and SMS).
type chatRow struct {
	RowID       int64
	GUID        string
	Ident       string
	Style       int
	DisplayName string
	Service     string
	Archived    bool
	Members     []string // handle IDs
}

// Chat styles in chat.style.
const (
	styleGroup  = 43
	styleDirect = 45
)

// Chats returns every chat with its members, most recently used first.
func (c *chatDB) Chats(ctx context.Context) ([]chatRow, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT ch.ROWID, COALESCE(ch.guid, ''), COALESCE(ch.chat_identifier, ''), COALESCE(ch.style, 0),
		COALESCE(ch.display_name, ''), COALESCE(ch.service_name, ''), COALESCE(`+c.isArchived+`, 0)
		FROM chat ch LEFT JOIN chat_message_join cmj ON cmj.chat_id = ch.ROWID
		GROUP BY ch.ROWID ORDER BY COALESCE(MAX(cmj.message_id), 0) DESC, ch.ROWID DESC`) // #nosec G202 -- constant column name
	out, err := sqlindex.Collect(rows, err, func(rs sqlindex.Scanner) (chatRow, error) {
		var r chatRow
		var archived int
		err := rs.Scan(&r.RowID, &r.GUID, &r.Ident, &r.Style, &r.DisplayName, &r.Service, &archived)
		r.Archived = archived != 0
		return r, err
	})
	if err != nil {
		return nil, err
	}
	idx := make(map[int64]int, len(out))
	for i, r := range out {
		idx[r.RowID] = i
	}
	mrows, err := c.db.QueryContext(ctx, `SELECT chj.chat_id, h.id FROM chat_handle_join chj JOIN handle h ON h.ROWID = chj.handle_id ORDER BY chj.chat_id, h.ROWID`)
	return out, sqlindex.Each(mrows, err, func(r *sql.Rows) error {
		var chatID int64
		var h string
		if err := r.Scan(&chatID, &h); err != nil {
			return err
		}
		if i, ok := idx[chatID]; ok {
			out[i].Members = append(out[i].Members, h)
		}
		return nil
	})
}

// chatsFor returns the chats with chat_identifier ident to send to, most
// recently used first.
func (c *chatDB) chatsFor(ctx context.Context, ident string) ([]chatTarget, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT ch.guid, COALESCE(ch.service_name, ''), COALESCE(ch.style, 0)
		FROM chat ch LEFT JOIN chat_message_join cmj ON cmj.chat_id = ch.ROWID
		WHERE ch.chat_identifier = ? AND COALESCE(ch.guid, '') != ''
		GROUP BY ch.ROWID ORDER BY COALESCE(MAX(cmj.message_id), 0) DESC, ch.ROWID DESC`, ident)
	return sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (chatTarget, error) {
		var t chatTarget
		err := r.Scan(&t.GUID, &t.Service, &t.Style)
		return t, err
	})
}

// Unread counts unread incoming messages per chat_identifier.
func (c *chatDB) Unread(ctx context.Context) (map[string]int, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT ch.chat_identifier, COUNT(*) FROM message m
		JOIN chat_message_join cmj ON cmj.message_id = m.ROWID JOIN chat ch ON ch.ROWID = cmj.chat_id
		WHERE m.is_read = 0 AND m.is_from_me = 0 AND COALESCE(m.item_type, 0) = 0 AND COALESCE(m.associated_message_type, 0) = 0
		GROUP BY ch.chat_identifier`)
	out := map[string]int{}
	return out, sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id string
		var n int
		err := r.Scan(&id, &n)
		out[id] = n
		return err
	})
}
