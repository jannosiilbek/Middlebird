package imessage

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/addressbook"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// --- IDs ---
//
// chat.chat_identifier is the other person's phone number or email for
// one-to-one chats and "chat<digits>" for groups. It is stable across
// services (the same person's iMessage and SMS chats share it, and macOS 26
// GUIDs changed from "iMessage;-;..." to "any;-;..." without changing it).
//
//	conversation  imessage:+12025550123     imessage:chat123456789
//	person        imessage:+12025550123     imessage:jane@example.com
//	message       imessage:+12025550123/<message guid>

func convID(chatIdent string) string { return ID + ":" + chatIdent }
func personID(handle string) string  { return ID + ":" + handle }

func chatIdentOf(conversationID string) string { return strings.TrimPrefix(conversationID, ID+":") }

const (
	batchSize = 2000
	// overlap re-reads the newest few rows on every pass, in case a message
	// row became visible before its chat link.
	overlap = 20
)

func (c *Connector) loadState(ctx context.Context) {
	get := func(k string) int64 {
		v, _ := c.msgs.Meta(ctx, k)
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.lastRowID = get(metaRowID)
	c.status.editMark = get(metaEditMark)
	c.status.initialDone = get(metaInitial) == 1
}

func (c *Connector) setProblem(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.status.problem, c.status.noAccess = "", false
		return
	}
	c.status.problem, c.status.noAccess = err.Error(), errors.Is(err, ErrNoAccess)
}

// watch opens chat.db (retrying until access is granted), then syncs
// whenever its WAL changes, with a periodic full pass as a safety net.
func (c *Connector) watch(ctx context.Context) {
	for c.chat() == nil {
		db, err := openChatDB(ctx, c.chatDBPath())
		if err == nil {
			c.mu.Lock()
			c.db = db
			c.mu.Unlock()
			c.setProblem(nil)
			c.log.Info("imessage: reading Messages database", "path", c.chatDBPath())
			break
		}
		if ctx.Err() != nil {
			return
		}
		c.setProblem(err)
		c.log.Warn("imessage: cannot open Messages database; retrying", "err", err)
		if !clock.Sleep(ctx, retryOpenEvery) {
			return
		}
	}

	var lastSig string
	var lastFull time.Time
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		sig := c.signature(ctx)
		if sig != lastSig || time.Since(lastFull) >= fullSyncEvery {
			if err := c.sync(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				c.log.Warn("imessage: sync failed", "err", err)
				if isAuthErr(err) {
					c.setProblem(ErrNoAccess)
				}
			} else {
				c.setProblem(nil)
				lastSig = sig
			}
			lastFull = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// signature changes whenever Messages.app writes to chat.db: every write
// lands in the WAL first, and a checkpoint touches the main file. File size
// and mtime alone can miss a write (the WAL is rewritten in place after a
// checkpoint, and mtime is coarse), so SQLite's data_version, which moves on
// every commit by another connection, is part of it.
func (c *Connector) signature(ctx context.Context) string {
	var b strings.Builder
	if db := c.chat(); db != nil {
		b.WriteString(db.DataVersion(ctx) + ";")
	}
	for _, p := range []string{c.chatDBPath(), c.chatDBPath() + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			b.WriteString(strconv.FormatInt(fi.Size(), 10) + "@" + strconv.FormatInt(fi.ModTime().UnixNano(), 10) + ";")
		}
	}
	return b.String()
}

// sync brings the index up to date with chat.db.
func (c *Connector) sync(ctx context.Context) error {
	db := c.chat()
	if db == nil {
		return nil
	}
	c.mu.Lock()
	needChats := time.Since(c.status.lastChatsAt) >= chatSyncEvery
	c.mu.Unlock()
	// Messages.app's unread counts, read once a pass.
	var unread map[string]int
	var unreadErr error
	unreadOnce := false
	unreadCounts := func() (map[string]int, error) {
		if !unreadOnce {
			unread, unreadErr = db.Unread(ctx)
			unreadOnce = unreadErr == nil
		}
		return unread, unreadErr
	}
	if needChats {
		if err := c.syncChats(ctx, db, unreadCounts); err != nil {
			return err
		}
	}
	newChats, err := c.ingestNew(ctx, db)
	if err != nil {
		return err
	}
	if newChats && !needChats {
		if err := c.syncChats(ctx, db, unreadCounts); err != nil {
			return err
		}
	}
	if err := c.ingestOldTapbacks(ctx, db); err != nil {
		return err
	}
	if err := c.ingestChanges(ctx, db); err != nil {
		return err
	}
	if err := c.syncUnread(ctx, unreadCounts); err != nil {
		return err
	}
	c.mu.Lock()
	c.status.lastSyncAt = time.Now().UTC()
	c.mu.Unlock()
	return nil
}

// ingestNew indexes messages added since the last pass. It reports whether
// a message belonged to a chat not yet seen by syncChats.
func (c *Connector) ingestNew(ctx context.Context, db *chatDB) (bool, error) {
	c.mu.Lock()
	last, initial := c.status.lastRowID, c.status.initialDone
	c.mu.Unlock()
	from := max(0, last-overlap)
	newChat := false
	for {
		rows, err := db.MessagesAfter(ctx, from, batchSize)
		if err != nil {
			return newChat, err
		}
		c.mu.Lock()
		for _, r := range rows {
			if !c.status.knownChats[r.ChatIdent] {
				newChat = true
			}
		}
		c.mu.Unlock()
		if len(rows) > 0 {
			msgs, err := c.toMessages(ctx, db, rows)
			if err != nil {
				return newChat, err
			}
			from = rows[len(rows)-1].RowID
			// The page and the watermark past it commit together.
			if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
				if err := writeRows(ctx, b, rows, msgs); err != nil {
					return err
				}
				if initial {
					for i, r := range rows {
						if r.RowID > last && r.Tapback == 0 {
							if err := b.RecordArrival(ctx, msgs[i].ID, ID); err != nil {
								return err
							}
						}
					}
				}
				if from > last {
					return b.SetMeta(ctx, metaRowID, strconv.FormatInt(from, 10))
				}
				return nil
			}); err != nil {
				return newChat, err
			}
		}
		if from > last {
			last = from
			c.mu.Lock()
			c.status.lastRowID = last
			c.mu.Unlock()
			if !initial {
				c.log.Info("imessage: indexing history", "up_to_rowid", last)
			}
		}
		if len(rows) < batchSize {
			break
		}
	}
	if !initial {
		// Rows filtered out (group events, sticker tapbacks) never advance from, so
		// jump the watermark to the newest row once history is read.
		if maxID, err := db.MaxRowID(ctx); err == nil && maxID > last {
			_ = c.msgs.SetMeta(ctx, metaRowID, strconv.FormatInt(maxID, 10))
			c.mu.Lock()
			c.status.lastRowID = maxID
			c.mu.Unlock()
		}
		if err := c.msgs.SetMeta(ctx, metaInitial, "1"); err != nil {
			return newChat, err
		}
		c.mu.Lock()
		c.status.initialDone = true
		c.mu.Unlock()
		c.log.Info("imessage: history indexed")
	}
	return newChat, nil
}

// ingestOldTapbacks indexes, once and in one write, the tapbacks below the
// watermark that were read before tapbacks were kept; ingestNew takes the
// newer ones.
func (c *Connector) ingestOldTapbacks(ctx context.Context, db *chatDB) error {
	if v, _ := c.msgs.Meta(ctx, metaTapbacks); v == "1" {
		return nil
	}
	c.mu.Lock()
	last := c.status.lastRowID
	c.mu.Unlock()
	rows, err := db.TapbacksUpTo(ctx, last)
	if err != nil {
		return err
	}
	msgs, err := c.toMessages(ctx, db, rows)
	if err != nil {
		return err
	}
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error { return writeRows(ctx, b, rows, msgs) }); err != nil {
		return err
	}
	return c.msgs.SetMeta(ctx, metaTapbacks, "1")
}

// toMessages converts chat.db rows, reading what they need from chat.db
// before the index write starts.
func (c *Connector) toMessages(ctx context.Context, db *chatDB, rows []msgRow) ([]messaging.Message, error) {
	msgs := make([]messaging.Message, len(rows))
	for i, r := range rows {
		var err error
		if msgs[i], err = c.toMessage(ctx, db, r); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

// writeRows indexes chat.db rows converted by toMessages: messages, or
// tapbacks on them.
func writeRows(ctx context.Context, b *messaging.Batch, rows []msgRow, msgs []messaging.Message) error {
	for i, r := range rows {
		m := msgs[i]
		if r.Tapback == 0 {
			if _, err := b.PutMessage(ctx, m, convType(r.ChatStyle)); err != nil {
				return err
			}
			continue
		}
		// The target is "p:<part>/<guid>" (a part of a message) or "bp:<guid>".
		target := r.TapbackOn[strings.LastIndexAny(r.TapbackOn, ":/")+1:]
		err := b.React(ctx, messaging.MessageID(m.ConversationID, target),
			messaging.Reaction{SenderID: m.SenderID, FromMe: m.FromMe, Emoji: tapbackEmoji(r.Tapback, r.TapbackEmoji)})
		if err := messaging.IgnoreNotFound(err); err != nil { // a tapback on a message not indexed is skipped
			return err
		}
	}
	return nil
}

// tapbackEmoji is the emoji of a tapback kind (associated_message_type),
// empty for one taken back.
func tapbackEmoji(kind int, emoji string) string {
	switch kind {
	case 2000:
		return "❤️"
	case 2001:
		return "👍"
	case 2002:
		return "👎"
	case 2003:
		return "😂"
	case 2004:
		return "‼️"
	case 2005:
		return "❓"
	case 2006:
		return emoji
	}
	return ""
}

// ingestChanges re-indexes messages edited or unsent since the last pass.
func (c *Connector) ingestChanges(ctx context.Context, db *chatDB) error {
	c.mu.Lock()
	mark := c.status.editMark
	c.mu.Unlock()
	rows, err := db.ChangedSince(ctx, mark)
	if err != nil {
		return err
	}
	msgs, err := c.toMessages(ctx, db, rows)
	if err != nil {
		return err
	}
	next := mark
	for _, r := range rows {
		next = max(next, r.DateEdited, r.DateRetracted)
	}
	if next == mark {
		return nil
	}
	// The edits and the mark past them commit together.
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		if err := writeRows(ctx, b, rows, msgs); err != nil {
			return err
		}
		return b.SetMeta(ctx, metaEditMark, strconv.FormatInt(next, 10))
	}); err != nil {
		return err
	}
	c.mu.Lock()
	c.status.editMark = next
	c.mu.Unlock()
	return nil
}

func convType(style int) messaging.ConversationType {
	if style == styleGroup {
		return messaging.Group
	}
	return messaging.Direct
}

// syncChats updates conversation names, types, archive state and group
// members from chat.db and the address book, in one write.
func (c *Connector) syncChats(ctx context.Context, db *chatDB, unreadCounts func() (map[string]int, error)) error {
	books, _ := addressbook.Accounts(ctx, c.home) // names only: what is readable
	ct := loadContacts(ctx, books)
	chats, err := db.Chats(ctx)
	if err != nil {
		return err
	}
	unread, err := unreadCounts()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, ch := range chats { // most recently used first
			if ch.Ident == "" || known[ch.Ident] {
				continue
			}
			known[ch.Ident] = true
			id := convID(ch.Ident)
			conv := messaging.Conversation{ID: id, Network: ID, Type: convType(ch.Style), Archived: ch.Archived, UnreadCount: unread[ch.Ident]}
			rank := messaging.RankAddress
			if conv.Type == messaging.Group {
				if ch.DisplayName != "" {
					conv.Name, rank = ch.DisplayName, messaging.RankChat
				} else {
					conv.Name = groupFallbackName(ch.Members, ct)
				}
			}
			if err := b.UpsertConversation(ctx, conv, rank); err != nil {
				return err
			}
			if conv.Type == messaging.Group {
				ps := make([]messaging.Participant, 0, len(ch.Members))
				for _, h := range ch.Members {
					ps = append(ps, messaging.Participant{PersonID: personID(h)})
				}
				if err := b.SetParticipants(ctx, id, ps); err != nil {
					return err
				}
			}
			for _, h := range append([]string{ch.Ident}, ch.Members...) {
				if conv.Type == messaging.Group && h == ch.Ident {
					continue
				}
				if err := namePerson(ctx, b, h, ct); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	c.mu.Lock()
	c.contacts = ct
	c.status.knownChats = known
	c.status.lastChatsAt = time.Now()
	c.status.contactsCount = ct.Len()
	c.mu.Unlock()
	return nil
}

// namePerson gives a person their address-book name, or their address as a
// fallback.
func namePerson(ctx context.Context, b *messaging.Batch, handle string, ct *contacts) error {
	if n := ct.Name(handle); n != "" {
		return b.SetPersonName(ctx, personID(handle), n, messaging.RankContact)
	}
	return b.SetPersonName(ctx, personID(handle), handle, messaging.RankAddress)
}

func groupFallbackName(members []string, ct *contacts) string {
	names := make([]string, 0, len(members))
	for _, h := range members {
		if n := ct.Name(h); n != "" {
			names = append(names, n)
		} else {
			names = append(names, h)
		}
	}
	return strings.Join(names, ", ")
}

// syncUnread copies Messages.app's unread counts, writing only the ones
// that differ from the index.
func (c *Connector) syncUnread(ctx context.Context, unreadCounts func() (map[string]int, error)) error {
	unread, err := unreadCounts()
	if err != nil {
		return err
	}
	stored, err := c.msgs.UnreadCounts(ctx, ID)
	if err != nil {
		return err
	}
	c.mu.Lock()
	var changed []string
	for k := range c.status.knownChats {
		if n, ok := stored[convID(k)]; ok && n != unread[k] {
			changed = append(changed, k)
		}
	}
	c.mu.Unlock()
	if len(changed) == 0 {
		return nil
	}
	return c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, k := range changed {
			if err := b.SetUnread(ctx, convID(k), unread[k]); err != nil {
				return err
			}
		}
		return nil
	})
}

// toMessage converts a chat.db row to the shared model.
func (c *Connector) toMessage(ctx context.Context, db *chatDB, r msgRow) (messaging.Message, error) {
	cid := convID(r.ChatIdent)
	m := messaging.Message{
		ID:             messaging.MessageID(cid, r.GUID),
		ConversationID: cid,
		FromMe:         r.FromMe,
		Timestamp:      appleTime(r.Date),
		Kind:           messaging.KindText,
		Text:           messageText(r),
		Edited:         r.DateEdited > 0,
		Deleted:        r.DateRetracted > 0,
	}
	switch {
	case r.FromMe:
		m.SenderID = selfID
	case r.Handle != "":
		m.SenderID = personID(r.Handle)
	default:
		m.SenderID = cid
	}
	if r.ThreadGUID != "" {
		m.ReplyToID = messaging.MessageID(cid, r.ThreadGUID)
	}
	if r.HasAttachment {
		a, err := db.Attachment(ctx, r.RowID)
		if err != nil {
			return m, err
		}
		if a != nil && !strings.HasSuffix(a.Name, ".pluginPayloadAttachment") { // link previews are not attachments
			m.Kind = attachmentKind(a, r.Audio)
			m.Media = &messaging.Media{MIMEType: a.MIMEType, FileName: a.Name, SizeBytes: a.Size}
		}
	}
	if m.Text == "" && m.Media == nil && !m.Deleted {
		m.Kind = messaging.KindOther
	}
	if m.Deleted {
		m.Text, m.Media = "", nil
	}
	return m, nil
}

// messageText returns a message's text: message.text when set, else the
// string inside attributedBody. Attachment placeholders (U+FFFC) are removed.
func messageText(r msgRow) string {
	t := r.Text
	if t == "" && len(r.Body) > 0 {
		t = decodeAttributedBody(r.Body)
	}
	return strings.TrimSpace(strings.ReplaceAll(t, "￼", ""))
}

func attachmentKind(a *attachmentRow, audioMessage bool) messaging.Kind {
	switch {
	case a.Sticker:
		return messaging.KindSticker
	case audioMessage:
		return messaging.KindVoice
	case strings.HasPrefix(a.MIMEType, "image/"):
		return messaging.KindImage
	case strings.HasPrefix(a.MIMEType, "video/"):
		return messaging.KindVideo
	case strings.HasPrefix(a.MIMEType, "audio/"):
		return messaging.KindAudio
	case a.MIMEType == "text/vcard" || a.MIMEType == "text/x-vcard":
		return messaging.KindContact
	default:
		return messaging.KindDocument
	}
}
