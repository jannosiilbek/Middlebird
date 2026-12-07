package messaging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned when a conversation or message does not exist.
var ErrNotFound = errors.New("not found")

// IgnoreNotFound returns err, or nil when it is ErrNotFound: for a change
// to a conversation or message that was never indexed.
func IgnoreNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS people (
	id        TEXT PRIMARY KEY,
	name      TEXT NOT NULL DEFAULT '',
	name_rank INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS conversations (
	id              TEXT PRIMARY KEY,
	network         TEXT NOT NULL,
	type            TEXT NOT NULL,
	name            TEXT NOT NULL DEFAULT '',
	name_rank       INTEGER NOT NULL DEFAULT 0,
	unread_count    INTEGER NOT NULL DEFAULT 0,
	archived        INTEGER NOT NULL DEFAULT 0,
	last_message_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS conversations_recent ON conversations (network, last_message_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS participants (
	conversation_id TEXT NOT NULL,
	person_id       TEXT NOT NULL,
	is_admin        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (conversation_id, person_id)
);
CREATE TABLE IF NOT EXISTS messages (
	seq             INTEGER PRIMARY KEY AUTOINCREMENT,
	id              TEXT NOT NULL UNIQUE,
	conversation_id TEXT NOT NULL,
	sender_id       TEXT NOT NULL,
	sender_name     TEXT NOT NULL DEFAULT '',
	from_me         INTEGER NOT NULL DEFAULT 0,
	ts              INTEGER NOT NULL,
	kind            TEXT NOT NULL,
	text            TEXT NOT NULL DEFAULT '',
	reply_to        TEXT NOT NULL DEFAULT '',
	media_mime      TEXT NOT NULL DEFAULT '',
	media_file_name TEXT NOT NULL DEFAULT '',
	media_size      INTEGER NOT NULL DEFAULT 0,
	media_duration  INTEGER NOT NULL DEFAULT 0,
	has_media       INTEGER NOT NULL DEFAULT 0,
	edited          INTEGER NOT NULL DEFAULT 0,
	deleted         INTEGER NOT NULL DEFAULT 0,
	change_seq      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_by_conversation ON messages (conversation_id, ts DESC, seq DESC);
CREATE INDEX IF NOT EXISTS messages_by_change ON messages (change_seq);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5 (
	text, content='messages', content_rowid='seq', tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts (rowid, text) VALUES (new.seq, new.text);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts (messages_fts, rowid, text) VALUES ('delete', old.seq, old.text);
END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF text ON messages BEGIN
	INSERT INTO messages_fts (messages_fts, rowid, text) VALUES ('delete', old.seq, old.text);
	INSERT INTO messages_fts (rowid, text) VALUES (new.seq, new.text);
END;
`

// Store is the local message index. It is either a connector's own SQLite
// file or one network's view of the shared index (see OpenNetwork); the
// schema is the same.
type Store struct {
	db *sql.DB          // reads; sh.Read
	sh *sqlindex.Shared // the file's write connection and lock
	// network is set for a view of the shared index. Meta keys are then
	// prefixed with it, so connectors' keys don't collide.
	network string
}

// Open opens (creating if needed) the store at path with owner-only
// permissions. Stores opened on the same path in one process share their
// connections and write lock.
func Open(ctx context.Context, path string) (*Store, error) {
	return wrap(sqlindex.OpenShared(ctx, path, migrations))
}

// OpenMemory opens a throwaway in-memory store, for tests.
func OpenMemory(ctx context.Context) (*Store, error) {
	return wrap(sqlindex.OpenSharedMemory(ctx, migrations))
}

func wrap(sh *sqlindex.Shared, err error) (*Store, error) {
	if err != nil {
		return nil, err
	}
	return &Store{db: sh.Read, sh: sh}, nil
}

// ChangeSeq grows with every change to the store's messages (change_seq,
// the sequence inbox_get_updates follows) and to conversation and contact
// state (state_seq: unread, archived, organisations), for change events.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CAST(value AS INTEGER)), 0) FROM meta WHERE key IN ('change_seq', 'state_seq')`).Scan(&n)
	return n, err
}

// Close releases the store. The underlying database closes when the last
// store using it is closed.
func (s *Store) Close() error { return s.sh.Close() }

func (s *Store) metaKey(key string) string {
	if s.network == "" {
		return key
	}
	return s.network + ":" + key
}

// Batch is one write transaction for several changes, e.g. a page of synced
// messages with their conversations and people. Its methods are the
// Store's writes; they take effect together when the Batch's function
// returns nil.
type Batch struct {
	arrival bool
	s       *Store
	tx      *sql.Tx
}

// Batch runs fn in one write transaction, committing when fn returns nil.
func (s *Store) Batch(ctx context.Context, fn func(b *Batch) error) error {
	var b Batch
	err := s.sh.Tx(ctx, func(tx *sql.Tx) error {
		b = Batch{s: s, tx: tx}
		return fn(&b)
	})
	if err == nil && b.arrival {
		select {
		case s.sh.Committed <- struct{}{}:
		default:
		}
	}
	return err
}

// Tx is the batch's transaction, for the tables of a domain kept in the
// index next to its conversations (email, see internal/email).
func (b *Batch) Tx() *sql.Tx { return b.tx }

// Reader is the index's read pool, for those domains' queries.
func (s *Store) Reader() *sql.DB { return s.db }

// ReserveMeta claims a connector key exactly once.
func (b *Batch) ReserveMeta(ctx context.Context, key, value string) (bool, error) {
	r, err := b.tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES (?,?) ON CONFLICT(key) DO NOTHING", b.s.metaKey(key), value)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

// ReleaseMeta removes a connector key.
func (b *Batch) ReleaseMeta(ctx context.Context, key string) error {
	_, err := b.tx.ExecContext(ctx, "DELETE FROM meta WHERE key=?", b.s.metaKey(key))
	return err
}

// SetMeta stores a connector-level key/value (e.g. sync statistics).
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	return s.Batch(ctx, func(b *Batch) error { return b.SetMeta(ctx, key, value) })
}

// Meta returns a value stored with SetMeta, or "" if unset.
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	return sqlindex.KV(ctx, s.db, "meta", s.metaKey(key))
}

// UpsertConversation creates or updates a conversation. The name is applied
// with the given rank; unread count and archived state are overwritten;
// LastMessageAt only moves forward.
func (s *Store) UpsertConversation(ctx context.Context, c Conversation, nameRank int) error {
	return s.Batch(ctx, func(b *Batch) error { return b.UpsertConversation(ctx, c, nameRank) })
}

func upsertConversation(ctx context.Context, tx *sql.Tx, c Conversation, nameRank int, setState bool) error {
	if c.Network == "" {
		c.Network = NetworkOf(c.ID)
	}
	// A direct partner is a handle to link, and a new one-to-one chat makes
	// them a contact (see TierContact).
	partner := c.Type == Direct && directIsHandle(c.ID)
	newChat := false
	if partner {
		if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM conversations WHERE id = ?)`, c.ID).Scan(&newChat); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversations (id, network, type, name, name_rank, unread_count, archived, net_unread, net_archived, last_message_at)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?6, ?7, ?8)
		ON CONFLICT (id) DO UPDATE SET
			last_message_at = MAX(last_message_at, excluded.last_message_at)`,
		c.ID, c.Network, string(c.Type), c.Name, nameRank, c.UnreadCount, sqlindex.B2I(c.Archived), sqlindex.MS(c.LastMessageAt)); err != nil {
		return err
	}
	if partner {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO people (id) VALUES (?)`, c.ID)
		if newChat {
			err = queueLink(ctx, tx, c.ID)
		} else {
			err = queueLinkIf(ctx, tx, res, err, c.ID)
		}
		if err != nil {
			return err
		}
	}
	// A direct conversation inherits a name already known for the person.
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET (name, name_rank) = (SELECT name, name_rank FROM people WHERE people.id = conversations.id)
		WHERE id = ? AND type = 'direct' AND name = '' AND EXISTS (SELECT 1 FROM people WHERE people.id = conversations.id AND people.name != '')`, c.ID); err != nil {
		return err
	}
	if setState {
		if err := writeState(ctx, tx, c.ID, `net_unread = ?, net_archived = ?`, c.UnreadCount, sqlindex.B2I(c.Archived)); err != nil {
			return err
		}
	}
	if c.Name != "" {
		return setConversationName(ctx, tx, c.ID, c.Name, nameRank)
	}
	return nil
}

func setConversationName(ctx context.Context, tx *sql.Tx, id, name string, rank int) error {
	_, err := tx.ExecContext(ctx, `UPDATE conversations SET name = ?, name_rank = ? WHERE id = ? AND (name_rank <= ? OR name = '')`, name, rank, id, rank)
	return err
}

// EnsureConversation creates a conversation if needed and applies its name
// with the given rank, leaving unread count and archived state untouched.
func (s *Store) EnsureConversation(ctx context.Context, c Conversation, nameRank int) error {
	return s.Batch(ctx, func(b *Batch) error { return b.EnsureConversation(ctx, c, nameRank) })
}

// SetConversationName renames a conversation if rank is at least the rank of
// the current name.
func (s *Store) SetConversationName(ctx context.Context, id, name string, rank int) error {
	if name == "" {
		return nil
	}
	return s.Batch(ctx, func(b *Batch) error { return b.SetConversationName(ctx, id, name, rank) })
}

// SetUnread sets a conversation's unread count.
func (s *Store) SetUnread(ctx context.Context, id string, n int) error {
	return s.Batch(ctx, func(b *Batch) error { return b.SetUnread(ctx, id, n) })
}

// UnreadCounts returns the unread count of every conversation of network
// as the network last reported it, by conversation ID.
func (s *Store) UnreadCounts(ctx context.Context, network string) (map[string]int, error) {
	out := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT id, net_unread FROM conversations WHERE network = ?`, network)
	return out, sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id string
		var n int
		if err := r.Scan(&id, &n); err != nil {
			return err
		}
		out[id] = n
		return nil
	})
}

// SetPersonName records a person's name with the given rank. For direct
// conversations with that person, the conversation name follows.
func (s *Store) SetPersonName(ctx context.Context, personID, name string, rank int) error {
	if name == "" {
		return nil
	}
	return s.Batch(ctx, func(b *Batch) error { return b.SetPersonName(ctx, personID, name, rank) })
}

// FillAddressNames gives every unnamed direct conversation and every
// unnamed message sender of a network a fallback name (RankAddress) from
// addressName, e.g. a phone number. addressName returns "" when it has none.
// It runs once per network (later calls return 0), in one write.
func (s *Store) FillAddressNames(ctx context.Context, network string, addressName func(id string) string) (int, error) {
	done := "address_names:" + network
	if v, err := s.Meta(ctx, done); err != nil || v != "" {
		return 0, err
	}
	ids, err := sqlindex.QueryStrings(ctx, s.db, `SELECT id FROM conversations WHERE network = ? AND type = 'direct' AND name = ''
		UNION SELECT DISTINCT m.sender_id FROM messages m JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN people p ON p.id = m.sender_id WHERE c.network = ? AND m.sender_name = '' AND COALESCE(p.name, '') = ''`, network, network)
	if err != nil {
		return 0, err
	}
	n := 0
	err = s.Batch(ctx, func(b *Batch) error {
		for _, id := range ids {
			if name := addressName(id); name != "" {
				if err := b.SetPersonName(ctx, id, name, RankAddress); err != nil {
					return err
				}
				n++
			}
		}
		return b.SetMeta(ctx, done, "1")
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// SetParticipants replaces a conversation's member list.
func (s *Store) SetParticipants(ctx context.Context, conversationID string, ps []Participant) error {
	return s.Batch(ctx, func(b *Batch) error { return b.SetParticipants(ctx, conversationID, ps) })
}

// Participants returns a conversation's members with their best-known names.
func (s *Store) Participants(ctx context.Context, conversationID string) ([]Participant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.person_id, COALESCE(pe.name, ''), p.is_admin FROM participants p
		LEFT JOIN people pe ON pe.id = p.person_id WHERE p.conversation_id = ? ORDER BY p.is_admin DESC, pe.name`, conversationID)
	return sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (Participant, error) {
		var p Participant
		var admin int
		err := r.Scan(&p.PersonID, &p.Name, &admin)
		p.IsAdmin = admin == 1
		return p, err
	})
}

// PutMessage inserts a message, or updates it if the stored copy differs.
// The conversation is created if needed (as convType) and its
// LastMessageAt advanced. It reports whether anything changed.
func (s *Store) PutMessage(ctx context.Context, m Message, convType ConversationType) (bool, error) {
	var changed bool
	err := s.Batch(ctx, func(b *Batch) error {
		var err error
		changed, err = b.PutMessage(ctx, m, convType)
		return err
	})
	return changed, err
}

// MediaRef returns what the connector stored to download a message's media
// (see Media.Ref), or nil.
func (s *Store) MediaRef(ctx context.Context, messageID string) ([]byte, error) {
	var ref []byte
	err := s.db.QueryRowContext(ctx, `SELECT ref FROM media_refs WHERE message_id = ?`, messageID).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return ref, err
}

// GetMessage returns one message by ID.
func (s *Store) GetMessage(ctx context.Context, id string) (Message, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+` WHERE m.id = ?`, id) // #nosec G202 -- constant fragments only
	m, _, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// OldestMessage returns a conversation's oldest indexed message, or
// ErrNotFound when it has none.
func (s *Store) OldestMessage(ctx context.Context, conversationID string) (Message, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+`
		WHERE m.conversation_id = ? ORDER BY m.ts, m.seq LIMIT 1`, conversationID) // #nosec G202 -- constant fragments only
	m, _, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// ConversationIDs returns the IDs of every conversation of network, most
// recently active first.
func (s *Store) ConversationIDs(ctx context.Context, network string) ([]string, error) {
	return sqlindex.QueryStrings(ctx, s.db, `SELECT id FROM conversations WHERE network = ? ORDER BY last_message_at DESC, id DESC`, network)
}

// talksIn reports whether members of a conversation of type t are
// contacts: one-to-one chats and email threads, not groups or channels.
func talksIn(t ConversationType) bool { return t == Direct || t == Email }

// EditMessage replaces a message's text and marks it edited.
func (s *Store) EditMessage(ctx context.Context, id, text string) error {
	return s.Batch(ctx, func(b *Batch) error { return b.EditMessage(ctx, id, text) })
}

// DeleteMessage marks a message deleted and erases its text and media
// metadata, honouring "delete for everyone".
func (s *Store) DeleteMessage(ctx context.Context, id string) error {
	return s.Batch(ctx, func(b *Batch) error { return b.DeleteMessage(ctx, id) })
}

// React sets one person's reaction to a message; see Batch.React.
func (s *Store) React(ctx context.Context, id string, r Reaction) error {
	return s.Batch(ctx, func(b *Batch) error { return b.React(ctx, id, r) })
}

// --- queries ---

const messageColumns = `m.id, m.conversation_id, m.sender_id, COALESCE(NULLIF(pe.name, ''), m.sender_name), m.from_me, m.ts, m.kind, m.text, m.reply_to,
	m.media_mime, m.media_file_name, m.media_size, m.media_duration, m.has_media, m.edited, m.deleted, ` + reactionsColumn + `, m.change_seq, m.seq`

// reactionsColumn reads the reactions of message m as JSON, with the
// best-known name of each sender but the user.
const reactionsColumn = `COALESCE((SELECT json_group_array(json_object('s', r.value->>'s', 'n', CASE WHEN r.value->>'me' THEN '' ELSE COALESCE(rp.name, '') END,
		'me', r.value->'me', 'e', r.value->>'e'))
	FROM json_each(NULLIF(m.reactions, '')) r LEFT JOIN people rp ON rp.id = r.value->>'s'), '')`

const messageFrom = `messages m LEFT JOIN people pe ON pe.id = m.sender_id`

type scanner = sqlindex.Scanner

func scanMessage(r scanner, extra ...any) (Message, int64, error) {
	var m Message
	var ts, seq int64
	var fromMe, hasMedia, edited, deleted int
	var md Media
	var reactions string
	dest := append([]any{&m.ID, &m.ConversationID, &m.SenderID, &m.SenderName, &fromMe, &ts, &m.Kind, &m.Text, &m.ReplyToID,
		&md.MIMEType, &md.FileName, &md.SizeBytes, &md.DurationSeconds, &hasMedia, &edited, &deleted, &reactions, &m.ChangeSeq, &seq}, extra...)
	if err := r.Scan(dest...); err != nil {
		return m, 0, err
	}
	var err error
	if m.Reactions, err = decodeReactions(reactions); err != nil {
		return m, 0, fmt.Errorf("reactions of %s: %w", m.ID, err)
	}
	m.FromMe, m.Edited, m.Deleted = fromMe == 1, edited == 1, deleted == 1
	m.Timestamp = sqlindex.FromMS(ts)
	if hasMedia == 1 {
		m.Media = &md
	}
	return m, seq, nil
}

// ConversationQuery filters ListConversations.
type ConversationQuery struct {
	// Networks limits the list to these networks; empty lists every
	// network in the store.
	Networks []string
	// IDs, when not nil, limits the list to these conversations (e.g. the
	// ones with a person).
	IDs   []string
	Limit int
}

// ListConversations returns conversations, most recently active first.
// (inbox_list_conversations has its own query, with reply state.)
func (s *Store) ListConversations(ctx context.Context, q ConversationQuery) ([]Conversation, error) {
	where, args := []string{"1 = 1"}, []any{}
	sqlindex.In(&where, &args, "network", q.Networks)
	if q.IDs != nil {
		if len(q.IDs) == 0 {
			return nil, nil
		}
		sqlindex.In(&where, &args, "id", q.IDs)
	}
	args = append(args, sqlindex.ClampLimit(q.Limit, 20, 100))
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT id, network, type, name, unread_count, archived, last_message_at FROM conversations
		WHERE `+strings.Join(where, " AND ")+` ORDER BY last_message_at DESC, id DESC LIMIT ?`, args...)
	return sqlindex.Collect(rows, err, scanConversation)
}

func scanConversation(r scanner) (Conversation, error) {
	var c Conversation
	var archived int
	var last int64
	err := r.Scan(&c.ID, &c.Network, &c.Type, &c.Name, &c.UnreadCount, &archived, &last)
	c.Archived, c.LastMessageAt = archived == 1, sqlindex.FromMS(last)
	return c, err
}

// GetConversation returns one conversation.
func (s *Store) GetConversation(ctx context.Context, id string) (Conversation, error) {
	c, err := scanConversation(s.db.QueryRowContext(ctx, `SELECT id, network, type, name, unread_count, archived, last_message_at FROM conversations WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// MessageQuery filters ListMessages.
type MessageQuery struct {
	ConversationID string
	Before, After  time.Time
	Limit          int
	Cursor         string
}

// ListMessages returns a conversation's messages, newest first.
func (s *Store) ListMessages(ctx context.Context, q MessageQuery) ([]Message, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := sqlindex.ClampLimit(q.Limit, 50, 200)
	where, args := []string{"m.conversation_id = ?"}, []any{q.ConversationID}
	sqlindex.TimeCond(&where, &args, "m.ts < ?", q.Before)
	sqlindex.TimeCond(&where, &args, "m.ts > ?", q.After)
	if q.Cursor != "" {
		where = append(where, "(m.ts < ? OR (m.ts = ? AND m.seq < ?))")
		args = append(args, cur.T, cur.T, cur.S)
	}
	args = append(args, limit+1)
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+`
		WHERE `+strings.Join(where, " AND ")+` ORDER BY m.ts DESC, m.seq DESC LIMIT ?`, args...)
	var out []Message
	var seqs []int64
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		m, seq, err := scanMessage(r)
		out, seqs = append(out, m), append(seqs, seq)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = sqlindex.Cursor{T: sqlindex.MS(out[limit-1].Timestamp), S: seqs[limit-1]}.Encode()
	}
	return out, next, nil
}

// SearchQuery filters Search.
type SearchQuery struct {
	MessageFilter
	// Query is free text. It may be empty when another filter (a person,
	// a conversation) narrows the search; results are then newest first.
	Query string
	// AnyWord matches messages with any of the query's words instead of all.
	AnyWord bool
	Limit   int
	Cursor  string
}

// SearchHit is a message matching a search, with a highlighted snippet.
type SearchHit struct {
	Message          Message
	ConversationName string
	Network          string
	Snippet          string
}

// SnippetMarkers wrap matched terms in search snippets.
const (
	SnippetOpen  = "**"
	SnippetClose = "**"
)

// ErrEmptySearch is returned when a search has neither words nor a filter
// that narrows it.
var ErrEmptySearch = errors.New("give query words, a contact or a conversation to search")

// Search runs a full-text search, best matches first, or, without query
// words, lists the matching messages newest first.
func (s *Store) Search(ctx context.Context, q SearchQuery) ([]SearchHit, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	fts := sqlindex.FTSPhrases(q.Query)
	if q.AnyWord {
		fts = strings.ReplaceAll(fts, `* "`, `* OR "`)
	}
	if fts == "" && q.With == nil && q.ConversationID == "" {
		return nil, "", ErrEmptySearch
	}
	limit := sqlindex.ClampLimit(q.Limit, 20, 200)
	where, args := []string{"m.deleted = 0"}, []any{}
	if fts != "" {
		where = append(where, "messages_fts MATCH ?")
		args = append(args, fts)
	}
	fw, fa, none := q.where()
	if none {
		return nil, "", nil
	}
	where, args = append(where, fw...), append(args, fa...)
	args = append(args, limit+1, cur.O)
	var query string
	if fts != "" {
		// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
		query = `SELECT ` + messageColumns + `, c.name, c.network,
				snippet(messages_fts, 0, '` + SnippetOpen + `', '` + SnippetClose + `', '…', 16)
			FROM messages_fts JOIN messages m ON m.seq = messages_fts.rowid
			JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN people pe ON pe.id = m.sender_id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY bm25(messages_fts), m.ts DESC LIMIT ? OFFSET ?`
	} else {
		// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
		query = `SELECT ` + messageColumns + `, c.name, c.network,
				CASE WHEN length(m.text) > 160 THEN substr(m.text, 1, 160) || '…' ELSE m.text END
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN people pe ON pe.id = m.sender_id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY m.ts DESC, m.seq DESC LIMIT ? OFFSET ?`
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("search: %w", err)
	}
	out, err := sqlindex.Collect(rows, nil, func(r sqlindex.Scanner) (SearchHit, error) {
		var h SearchHit
		m, _, err := scanMessage(r, &h.ConversationName, &h.Network, &h.Snippet)
		h.Message = m
		return h, err
	})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = sqlindex.Cursor{O: cur.O + limit}.Encode()
	}
	return out, next, nil
}

// UpdatesQuery selects changes for Updates.
type UpdatesQuery struct {
	// Conversations selects networks and accounts.
	Conversations ConversationFilter
	// Cursor from a previous call. When empty, Since selects the start point;
	// when both are empty, the result is empty and the cursor marks "now".
	Cursor string
	Since  time.Time
	Limit  int
}

// Updates returns messages inserted, edited, deleted or reacted to after
// the cursor, oldest change first, with the cursor to pass next time and
// whether more changes are already waiting.
func (s *Store) Updates(ctx context.Context, q UpdatesQuery) ([]Message, string, bool, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", false, err
	}
	limit := sqlindex.ClampLimit(q.Limit, 100, 500)
	// The page and its high-water mark must see the same committed changes.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(change_seq), 0) FROM messages`).Scan(&head); err != nil {
		return nil, "", false, err
	}
	// ts=0 denotes an unknown original message time.
	const sentSince = "(m.ts != 0 AND m.ts >= ?)"
	where, args := q.Conversations.where()
	if q.Cursor == "" {
		if q.Since.IsZero() {
			return nil, sqlindex.Cursor{S: head}.Encode(), false, nil
		}
		// Indexed timestamps are whole milliseconds. Round up so an item
		// strictly before a fractional-millisecond cutoff stays excluded.
		cur.T = q.Since.Add(time.Millisecond - time.Nanosecond).UnixMilli()
		cur.H = head
		// The first call can seek by conversation and send time; its read
		// snapshot has no changes beyond head.
		where = append(where, sentSince)
		args = append(args, cur.T)
	} else {
		where = append(where, "m.change_seq > ?")
		args = append(args, cur.S)
		if cur.H > 0 {
			// Later changes include edits to messages older than the cutoff.
			where = append(where, "(m.change_seq > ? OR "+sentSince+")")
			args = append(args, cur.H, cur.T)
		}
	}
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := tx.QueryContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+`
		JOIN conversations c ON c.id = m.conversation_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY m.change_seq LIMIT ?`, append(args, limit+1)...)
	out, err := sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (Message, error) {
		m, _, err := scanMessage(r)
		return m, err
	})
	if err != nil {
		return nil, "", false, err
	}
	if len(out) <= limit {
		// The scope is drained. Skip unrelated changes up to the snapshot
		// head, and resume ordinary live updates with a sequence-only cursor.
		return out, sqlindex.Cursor{S: max(cur.S, head)}.Encode(), false, nil
	}
	next := sqlindex.Cursor{S: out[limit-1].ChangeSeq}
	if next.S < cur.H {
		next.H, next.T = cur.H, cur.T
	}
	return out[:limit], next.Encode(), true, nil
}

// Stats summarises the index for one network.
type Stats struct {
	Conversations int
	Messages      int
	Oldest        time.Time
	Newest        time.Time
}

// Stats returns counts and the time range of indexed messages.
func (s *Store) Stats(ctx context.Context, network string) (Stats, error) {
	var st Stats
	var oldest, newest int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversations WHERE network = ?`, network).Scan(&st.Conversations); err != nil {
		return st, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(CASE WHEN m.ts > 0 THEN m.ts END), 0), COALESCE(MAX(m.ts), 0) FROM messages m
		JOIN conversations c ON c.id = m.conversation_id WHERE c.network = ?`, network).Scan(&st.Messages, &oldest, &newest)
	st.Oldest, st.Newest = sqlindex.FromMS(oldest), sqlindex.FromMS(newest)
	return st, err
}

// --- batched writes ---

// SetMeta stores a connector-level key/value (e.g. sync statistics).
func (b *Batch) SetMeta(ctx context.Context, key, value string) error {
	return sqlindex.SetKV(ctx, b.tx, "meta", b.s.metaKey(key), value)
}

// UpsertConversation creates or updates a conversation. The name is applied
// with the given rank; unread count and archived state are overwritten;
// LastMessageAt only moves forward.
func (b *Batch) UpsertConversation(ctx context.Context, c Conversation, nameRank int) error {
	return upsertConversation(ctx, b.tx, c, nameRank, true)
}

// EnsureConversation creates a conversation if needed and applies its name
// with the given rank, leaving unread count and archived state untouched.
func (b *Batch) EnsureConversation(ctx context.Context, c Conversation, nameRank int) error {
	return upsertConversation(ctx, b.tx, c, nameRank, false)
}

// AddUnread adds delta to a conversation's unread count.
func (b *Batch) AddUnread(ctx context.Context, id string, delta int) error {
	return writeState(ctx, b.tx, id, `net_unread = MAX(0, net_unread + ?)`, delta)
}

// Arrived keeps a conversation's unread count in step for a newly indexed
// live message: the user's own message means they read the conversation,
// anyone else's adds one.
func (b *Batch) Arrived(ctx context.Context, id string, fromMe bool) error {
	if fromMe {
		return b.SetUnread(ctx, id, 0)
	}
	return b.AddUnread(ctx, id, 1)
}

// SetConversationName renames a conversation if rank is at least the rank of
// the current name.
func (b *Batch) SetConversationName(ctx context.Context, id, name string, rank int) error {
	if name == "" {
		return nil
	}
	return setConversationName(ctx, b.tx, id, name, rank)
}

// SetUnread sets a conversation's unread count as the network reports it.
func (b *Batch) SetUnread(ctx context.Context, id string, n int) error {
	return writeState(ctx, b.tx, id, `net_unread = ?`, n)
}

// SetArchived sets whether the network has the conversation archived.
func (b *Batch) SetArchived(ctx context.Context, id string, archived bool) error {
	return writeState(ctx, b.tx, id, `net_archived = ?`, sqlindex.B2I(archived))
}

// A conversation's unread_count and archived are what the inbox shows:
// the network's own state (net_unread, net_archived, which sync writes),
// unless Middlebird keeps a change the network cannot make itself (see
// WriteConfig.Native): a read up to the message time held_read_at, which
// counts only what arrived after it and ends once the network reports
// nothing unread; an unread mark made at held_unread_at, which ends with
// the next message; and an archive made at held_archived_at, which ends
// when someone writes again. refreshState applies them after every change
// to either side.
const (
	shownUnread = `CASE WHEN held_unread_at > 0 THEN MAX(net_unread, 1)
		WHEN held_read_at > 0 THEN MIN(net_unread, (SELECT COUNT(*) FROM messages m
			WHERE m.conversation_id = conversations.id AND m.deleted = 0 AND m.from_me = 0 AND m.ts > conversations.held_read_at))
		ELSE net_unread END`
	shownArchived = `MAX(net_archived, held_archived_at > 0)`
)

// writeState writes columns of conversation id's state (set, an SQL SET
// list) and refreshes what the inbox shows.
func writeState(ctx context.Context, tx *sql.Tx, id, set string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET `+set+` WHERE id = ?`, append(args, id)...); err != nil { //nolint:gosec // set is a constant SET list of this package
		return err
	}
	return refreshState(ctx, tx, id)
}

// refreshState recomputes the unread count and archive state the inbox
// shows for conversation id, counting a state change when they moved.
func refreshState(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET held_read_at = 0 WHERE id = ? AND held_read_at > 0 AND net_unread = 0`, id); err != nil {
		return err
	}
	return stateExec(ctx, tx, `UPDATE conversations SET unread_count = `+shownUnread+`, archived = `+shownArchived+`
		WHERE id = ? AND (unread_count != `+shownUnread+` OR archived != `+shownArchived+`)`, id)
}

// endHeld ends what Middlebird kept for a conversation that a new message m
// arrived in (see shownUnread), and refreshes its state.
func endHeld(ctx context.Context, tx *sql.Tx, m Message) error {
	ts := sqlindex.MS(m.Timestamp)
	res, err := tx.ExecContext(ctx, `UPDATE conversations SET
			held_unread_at = CASE WHEN ?1 > held_unread_at THEN 0 ELSE held_unread_at END,
			held_archived_at = CASE WHEN ?2 = 0 AND ?1 > held_archived_at THEN 0 ELSE held_archived_at END
		WHERE id = ?3 AND (held_read_at > 0 OR held_unread_at > 0 OR held_archived_at > 0)`, ts, sqlindex.B2I(m.FromMe), m.ConversationID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return refreshState(ctx, tx, m.ConversationID)
}

// stateExec runs an update of conversation or contact state and, when it
// changed a row, counts a state change (see ChangeSeq).
func stateExec(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = sqlindex.NextSeq(ctx, tx, "state_seq")
	return err
}

// SetPersonName records a person's name with the given rank. For direct
// conversations with that person, the conversation name follows.
func (b *Batch) SetPersonName(ctx context.Context, personID, name string, rank int) error {
	if name == "" {
		return nil
	}
	tx := b.tx
	res, err := tx.ExecContext(ctx, `INSERT INTO people (id, name, name_rank) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, name_rank = excluded.name_rank
		WHERE (people.name_rank <= excluded.name_rank OR people.name = '') AND (people.name != excluded.name OR people.name_rank != excluded.name_rank)`,
		personID, name, rank)
	if err := queueLinkIf(ctx, tx, res, err, personID); err != nil {
		return err
	}
	// A direct conversation's ID equals the other person's ID.
	_, err = tx.ExecContext(ctx, `UPDATE conversations SET name = ?, name_rank = ? WHERE id = ? AND type = 'direct' AND (name_rank <= ? OR name = '')`, name, rank, personID, rank)
	return err
}

// SetParticipants replaces a conversation's member list.
func (b *Batch) SetParticipants(ctx context.Context, conversationID string, ps []Participant) error {
	tx := b.tx
	// Membership of a one-to-one chat or email thread decides who is a
	// contact (see TierContact), so who joined or left it is queued.
	var typ string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT type FROM conversations WHERE id = ?), '')`, conversationID).Scan(&typ); err != nil {
		return err
	}
	changed := map[string]bool{}
	if talksIn(ConversationType(typ)) {
		old, err := sqlindex.QueryStrings(ctx, tx, `SELECT person_id FROM participants WHERE conversation_id = ?`, conversationID)
		if err != nil {
			return err
		}
		for _, id := range old {
			changed[id] = true
		}
		for _, p := range ps {
			changed[p.PersonID] = !changed[p.PersonID]
		}
	}
	for id, c := range changed {
		if c {
			if err := queueLink(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM participants WHERE conversation_id = ?`, conversationID); err != nil {
		return err
	}
	for _, p := range ps {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO participants (conversation_id, person_id, is_admin) VALUES (?, ?, ?)`, conversationID, p.PersonID, sqlindex.B2I(p.IsAdmin)); err != nil {
			return err
		}
		// A new member is a handle to link.
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO people (id, name, name_rank) VALUES (?, ?, ?)`, p.PersonID, p.Name, RankPushName)
		if err := queueLinkIf(ctx, tx, res, err, p.PersonID); err != nil {
			return err
		}
	}
	return nil
}

// EditMessage replaces a message's text and marks it edited.
func (b *Batch) EditMessage(ctx context.Context, id, text string) error {
	seq, err := b.liveMessageChange(ctx, id)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, `UPDATE messages SET text = ?, edited = 1, change_seq = ? WHERE id = ?`, text, seq, id)
	return err
}

// DeleteMessage marks a message deleted and erases its text and media
// metadata, honouring "delete for everyone".
func (b *Batch) DeleteMessage(ctx context.Context, id string) error {
	seq, err := b.liveMessageChange(ctx, id)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, `UPDATE messages SET text = '', media_file_name = '', deleted = 1, change_seq = ? WHERE id = ?`, seq, id)
	return err
}

// React sets one person's reaction to a message, replacing the one they
// had; an empty Emoji takes it back. Networks that report reactions one
// at a time use it. It returns ErrNotFound when the message is not
// indexed (or deleted), as for edits.
func (b *Batch) React(ctx context.Context, id string, r Reaction) error {
	return b.changeReactions(ctx, id, func(rs []Reaction) []Reaction {
		rs = slices.DeleteFunc(rs, func(x Reaction) bool { return x.SenderID == r.SenderID })
		if r.Emoji != "" {
			rs = append(rs, r)
		}
		return rs
	})
}

// SetReactions replaces every reaction to a message, for networks that
// report a message's reactions as a whole. Errors as React.
func (b *Batch) SetReactions(ctx context.Context, id string, rs []Reaction) error {
	return b.changeReactions(ctx, id, func([]Reaction) []Reaction { return rs })
}

// changeReactions applies change to the reactions of message id, and
// counts it as a change of the message when they differ.
func (b *Batch) changeReactions(ctx context.Context, id string, change func([]Reaction) []Reaction) error {
	var cur string
	if err := b.tx.QueryRowContext(ctx, `SELECT reactions FROM messages WHERE id = ? AND deleted = 0`, id).Scan(&cur); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	rs, err := decodeReactions(cur)
	if err != nil {
		return fmt.Errorf("reactions of %s: %w", id, err)
	}
	next := encodeReactions(change(rs))
	if next == cur {
		return nil
	}
	seq, err := sqlindex.NextChangeSeq(ctx, b.tx)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, `UPDATE messages SET reactions = ?, change_seq = ? WHERE id = ?`, next, seq, id)
	return err
}

// storedReaction is a reaction as the reactions column holds it; the
// sender's name ("n") is only added when read.
type storedReaction struct {
	SenderID   string `json:"s"`
	SenderName string `json:"n,omitempty"`
	FromMe     bool   `json:"me,omitempty"`
	Emoji      string `json:"e"`
}

// encodeReactions is the canonical form of rs, one per sender, in sender
// order, so equal sets encode equally; none is the empty string.
func encodeReactions(rs []Reaction) string {
	by := map[string]storedReaction{}
	for _, r := range rs {
		if r.Emoji != "" {
			by[r.SenderID] = storedReaction{SenderID: r.SenderID, FromMe: r.FromMe, Emoji: r.Emoji}
		}
	}
	if len(by) == 0 {
		return ""
	}
	out := make([]storedReaction, 0, len(by))
	for _, k := range slices.Sorted(maps.Keys(by)) {
		out = append(out, by[k])
	}
	b, _ := json.Marshal(out) // #nosec G104 -- strings and bools always marshal
	return string(b)
}

func decodeReactions(s string) ([]Reaction, error) {
	if s == "" {
		return nil, nil
	}
	var in []storedReaction
	if err := json.Unmarshal([]byte(s), &in); err != nil || len(in) == 0 {
		return nil, err
	}
	out := make([]Reaction, 0, len(in))
	for _, r := range in {
		out = append(out, Reaction(r))
	}
	return out, nil
}

// liveMessageChange returns the change sequence for changing message id,
// or ErrNotFound when it does not exist or is deleted (without using up a
// sequence number, so a batch that goes on has no gap).
func (b *Batch) liveMessageChange(ctx context.Context, id string) (int64, error) {
	var live bool
	if err := b.tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE id = ? AND deleted = 0)`, id).Scan(&live); err != nil {
		return 0, err
	}
	if !live {
		return 0, ErrNotFound
	}
	return sqlindex.NextChangeSeq(ctx, b.tx)
}

// PutMessage inserts a message, or updates it if the stored copy differs.
// The conversation is created if needed (as convType) and its
// LastMessageAt advanced. It reports whether anything changed.
func (b *Batch) PutMessage(ctx context.Context, m Message, convType ConversationType) (bool, error) {
	tx := b.tx
	if err := upsertConversation(ctx, tx, Conversation{ID: m.ConversationID, Type: convType, LastMessageAt: m.Timestamp}, RankAddress, false); err != nil {
		return false, err
	}
	if m.SenderID != "" {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO people (id, name, name_rank) VALUES (?, ?, ?)`, m.SenderID, m.SenderName, RankPushName)
		if err := queueLinkIf(ctx, tx, res, err, m.SenderID); err != nil {
			return false, err
		}
	}
	if m.Media != nil && len(m.Media.Ref) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO media_refs (message_id, ref) VALUES (?, ?) ON CONFLICT (message_id) DO UPDATE SET ref = excluded.ref`, m.ID, m.Media.Ref); err != nil {
			return false, err
		}
	}
	var cur Message
	var edited, deleted int
	err := tx.QueryRowContext(ctx, `SELECT text, kind, reply_to, edited, deleted FROM messages WHERE id = ?`, m.ID).
		Scan(&cur.Text, &cur.Kind, &cur.ReplyToID, &edited, &deleted)
	media := m.Media
	if media == nil {
		media = &Media{}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// A new sender, or the user writing from a new handle, is a link input.
		var seen bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE sender_id = ? AND from_me = ?)`, m.SenderID, sqlindex.B2I(m.FromMe)).Scan(&seen); err != nil {
			return false, err
		}
		if !seen {
			if err := queueLink(ctx, tx, m.SenderID); err != nil {
				return false, err
			}
		}
		// The user's first message in a thread makes its members contacts.
		if m.FromMe && talksIn(convType) {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO link_queue (handle_id) SELECT person_id FROM participants WHERE conversation_id = ?
				AND NOT EXISTS (SELECT 1 FROM messages WHERE conversation_id = ? AND deleted = 0 AND from_me = 1)`, m.ConversationID, m.ConversationID); err != nil {
				return false, err
			}
		}
		seq, err := sqlindex.NextChangeSeq(ctx, tx)
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, sender_id, sender_name, from_me, ts, kind, text, reply_to,
			media_mime, media_file_name, media_size, media_duration, has_media, edited, deleted, change_seq)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ID, m.ConversationID, m.SenderID, m.SenderName, sqlindex.B2I(m.FromMe), sqlindex.MS(m.Timestamp), string(m.Kind), m.Text, m.ReplyToID,
			media.MIMEType, media.FileName, media.SizeBytes, media.DurationSeconds, sqlindex.B2I(m.Media != nil), sqlindex.B2I(m.Edited), sqlindex.B2I(m.Deleted), seq)
		if err == nil {
			err = endHeld(ctx, tx, m)
		}
		return err == nil, err
	case err != nil:
		return false, err
	}
	if deleted == 1 {
		// A deletion is final; a re-delivered original must not resurrect it.
		return false, nil
	}
	if cur.Text == m.Text && cur.Kind == m.Kind && cur.ReplyToID == m.ReplyToID && edited == sqlindex.B2I(m.Edited) && !m.Deleted {
		return false, nil
	}
	seq, err := sqlindex.NextChangeSeq(ctx, tx)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE messages SET text = ?, kind = ?, reply_to = ?, media_mime = ?, media_file_name = ?, media_size = ?,
		media_duration = ?, has_media = ?, edited = ?, deleted = ?, change_seq = ? WHERE id = ?`,
		m.Text, string(m.Kind), m.ReplyToID, media.MIMEType, media.FileName, media.SizeBytes, media.DurationSeconds, sqlindex.B2I(m.Media != nil),
		sqlindex.B2I(m.Edited), sqlindex.B2I(m.Deleted), seq, m.ID)
	return err == nil, err
}

// AdvanceMeta keeps a lexically ordered revision in the message transaction.
// It returns false for duplicate or superseded provider observations.
func (b *Batch) AdvanceMeta(ctx context.Context, key, revision string) (bool, error) {
	res, err := b.tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE excluded.value>meta.value", b.s.metaKey(key), revision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
