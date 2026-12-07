package messaging

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ListInbox: conversations on every network with their reply state, so a
// list can be filtered by unread messages and by whether someone is waiting
// for the user's reply (the newest message is not the user's; in a group,
// someone addressed the user since their last message there).

// InboxQuery filters ListInbox. Zero values filter nothing.
type InboxQuery struct {
	Conversations ConversationFilter
	// IDs, when not nil, limits the list to these conversations.
	IDs          []string
	NameContains string
	// Unread and AwaitingReply filter by state; with both, a conversation
	// matching either qualifies.
	Unread        bool
	AwaitingReply bool
	// Archived, when set, keeps only archived (true) or unarchived (false)
	// conversations.
	Archived *bool
	// After and Before bound the time of the newest message.
	After, Before time.Time
	// Filter, if set, drops candidates the caller does not want (e.g. email
	// outside the primary inbox). It sees each batch in order and returns
	// the ones to keep.
	Filter func(ctx context.Context, batch []InboxConversation) ([]InboxConversation, error)
	Limit  int
	Cursor string
}

// InboxConversation is a conversation with its reply state.
type InboxConversation struct {
	Conversation
	// Last is the newest message; LastFromMe is true when the user sent it
	// from any of their accounts (the person marked as the user).
	Last       *Message
	LastFromMe bool
	// AwaitingReply: the newest message is someone else's and the
	// conversation can be replied to (not a channel); in a group, someone
	// addressed the user since their last message there (see addressed).
	AwaitingReply bool
	// MyLastAt is the user's newest message, zero if they never wrote.
	MyLastAt time.Time
	// Unanswered counts messages from others since MyLastAt; WaitingSince
	// is the oldest of them (in a group, the first that addressed the
	// user). Set for conversations ListInbox returns.
	Unanswered   int
	WaitingSince time.Time
	// Counterpart is the handle of the other side, never one of the user's:
	// the sender of the newest message from someone else, whoever wrote
	// last, so a conversation keeps its contact when the user replies; in
	// a direct chat nobody else wrote in, the partner (see partner); in a
	// group waiting for the user, who addressed them last.
	Counterpart string

	addressedAt time.Time // a waiting group's first message to the user
}

// HandlePerson is the person behind a handle.
type HandlePerson struct {
	ID, Name, HandleID, Organization string
}

// myLastTS is the time of the user's newest message in conversation c, 0
// if none: sent from_me, or from a handle linked to the user, and no
// draft (see notDraft). Each part seeks one index from the newest message
// down (messages_reply_state, messages_by_sender_conversation).
const myLastTS = `MAX(COALESCE((SELECT m.ts FROM messages m INDEXED BY messages_reply_state WHERE m.conversation_id = c.id AND m.deleted = 0 AND m.from_me = 1
		AND ` + notDraft + ` ORDER BY m.ts DESC LIMIT 1), 0),
	COALESCE((SELECT MAX(m.ts) FROM messages m INDEXED BY messages_by_sender_conversation WHERE m.sender_id IN (` + meHandles + `) AND m.conversation_id = c.id AND m.deleted = 0
		AND ` + notDraft + `), 0))`

// notDraft is the condition that message m of conversation c is no email
// draft: a draft is the user's, but it has not gone out, so it answers
// nothing and is nobody's newest message yet.
const notDraft = `(c.type != 'email' OR NOT EXISTS (SELECT 1 FROM email_messages d, json_each(d.labels) l WHERE d.id = m.id AND l.value = 'DRAFT'))`

// meHandles selects the handles linked to the user's own person, a list
// the linker keeps (see writeLinks).
const meHandles = `SELECT handle_id FROM me_handles`

// fromOthers is the condition that message m is someone else's and still
// there: not deleted, and neither sent by the user (from_me) nor from one
// of their handles.
const fromOthers = `m.deleted = 0 AND m.from_me = 0 AND m.sender_id NOT IN (` + meHandles + `)`

// ListInbox lists conversations with their reply state, most recently
// active first.
func (s *Store) ListInbox(ctx context.Context, q InboxQuery) ([]InboxConversation, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	if q.IDs != nil && len(q.IDs) == 0 {
		return nil, "", nil
	}
	limit := sqlindex.ClampLimit(q.Limit, 20, 100)
	where, args := q.Conversations.where()
	where = append(where, "1 = 1")
	sqlindex.In(&where, &args, "c.id", q.IDs)
	if q.NameContains != "" {
		where, args = append(where, "c.name LIKE ? ESCAPE '\\'"), append(args, "%"+sqlindex.LikeEscape(q.NameContains)+"%")
	}
	if q.Archived != nil {
		where, args = append(where, "c.archived = ?"), append(args, sqlindex.B2I(*q.Archived))
	}
	sqlindex.TimeCond(&where, &args, "c.last_message_at > ?", q.After)
	sqlindex.TimeCond(&where, &args, "c.last_message_at < ?", q.Before)
	if q.Unread && !q.AwaitingReply {
		where = append(where, "c.unread_count > 0")
	}
	if q.AwaitingReply && !q.Unread {
		where = append(where, "c.type != 'channel'")
	}
	const batch = 200
	var out []InboxConversation
	for len(out) <= limit {
		w, a := where, args
		if cur.K != "" {
			w = append(w, "(c.last_message_at < ? OR (c.last_message_at = ? AND c.id < ?))")
			a = append(a, cur.T, cur.T, cur.K)
		}
		cands, err := s.inboxBatch(ctx, w, append(a, batch))
		if err != nil {
			return nil, "", err
		}
		if len(cands) == 0 {
			break
		}
		// Only awaiting_reply filters on the reply state; otherwise it is
		// worked out for the page alone, below.
		if q.AwaitingReply {
			if err := s.replyState(ctx, cands); err != nil {
				return nil, "", err
			}
		}
		last := cands[len(cands)-1]
		cur = sqlindex.Cursor{T: sqlindex.MS(last.LastMessageAt), K: last.ID}
		keep := cands[:0]
		for _, p := range cands {
			if q.Matches(p) {
				keep = append(keep, p)
			}
		}
		if q.Filter != nil && len(keep) > 0 {
			if keep, err = q.Filter(ctx, keep); err != nil {
				return nil, "", err
			}
		}
		out = append(out, keep...)
		if len(cands) < batch {
			break
		}
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = sqlindex.Cursor{T: sqlindex.MS(l.LastMessageAt), K: l.ID}.Encode()
	}
	if !q.AwaitingReply {
		if err := s.replyState(ctx, out); err != nil {
			return nil, "", err
		}
	}
	for i := range out {
		if err := s.fillUnanswered(ctx, &out[i]); err != nil {
			return nil, "", err
		}
	}
	return out, next, nil
}

// Matches reports whether a conversation passes the state filters.
func (q InboxQuery) Matches(p InboxConversation) bool {
	if !q.Unread && !q.AwaitingReply {
		return true
	}
	return (q.Unread && p.UnreadCount > 0) || (q.AwaitingReply && p.AwaitingReply)
}

// inboxBatch loads candidate conversations with their newest message (no
// draft) and the user's newest message time.
func (s *Store) inboxBatch(ctx context.Context, where []string, args []any) ([]InboxConversation, error) {
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `WITH cand AS (
			SELECT c.id, c.network, c.type, c.name, c.unread_count, c.archived, c.last_message_at,
				(SELECT m.seq FROM messages m WHERE m.conversation_id = c.id AND m.deleted = 0 AND `+notDraft+` ORDER BY m.ts DESC, m.seq DESC LIMIT 1) AS last_seq,
				`+myLastTS+` AS my_ts,
				(SELECT m.sender_id FROM messages m INDEXED BY messages_reply_state WHERE m.conversation_id = c.id AND `+fromOthers+`
					AND m.sender_id != '' ORDER BY m.ts DESC LIMIT 1) AS other
			FROM conversations c WHERE `+strings.Join(where, " AND ")+`
			ORDER BY c.last_message_at DESC, c.id DESC LIMIT ?)
		SELECT cand.id, cand.network, cand.type, cand.name, cand.unread_count, cand.archived, cand.last_message_at, COALESCE(cand.my_ts, 0), COALESCE(cand.other, ''),
			m.seq IS NOT NULL, COALESCE(m.sender_id IN (`+meHandles+`), 0),
			COALESCE(m.id, ''), COALESCE(m.conversation_id, ''), COALESCE(m.sender_id, ''), COALESCE(NULLIF(pe.name, ''), m.sender_name, ''),
			COALESCE(m.from_me, 0), COALESCE(m.ts, 0), COALESCE(m.kind, ''), COALESCE(m.text, ''), COALESCE(m.reply_to, ''),
			COALESCE(m.media_mime, ''), COALESCE(m.media_file_name, ''), COALESCE(m.media_size, 0), COALESCE(m.media_duration, 0),
			COALESCE(m.has_media, 0), COALESCE(m.edited, 0), COALESCE(m.deleted, 0), `+reactionsColumn+`, COALESCE(m.change_seq, 0), COALESCE(m.seq, 0)
		FROM cand LEFT JOIN messages m ON m.seq = cand.last_seq LEFT JOIN people pe ON pe.id = m.sender_id
		ORDER BY cand.last_message_at DESC, cand.id DESC`, args...)
	out, err := sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (InboxConversation, error) {
		var p InboxConversation
		var archived, hasLast, senderIsMe int
		var lastAt, myTS int64
		m, _, err := scanMessage(scanFunc(func(dest ...any) error {
			return r.Scan(append([]any{&p.ID, &p.Network, &p.Type, &p.Name, &p.UnreadCount, &archived, &lastAt, &myTS, &p.Counterpart, &hasLast, &senderIsMe}, dest...)...)
		}))
		if err != nil {
			return p, err
		}
		p.Archived, p.LastMessageAt, p.MyLastAt = archived == 1, sqlindex.FromMS(lastAt), sqlindex.FromMS(myTS)
		if hasLast == 1 {
			p.Last = &m
			p.LastFromMe = m.FromMe || senderIsMe == 1
			p.AwaitingReply = !p.LastFromMe && p.Type != Channel
		}
		return p, nil
	})
	return out, err
}

// replyState completes whom each conversation would answer (Counterpart)
// and whether it awaits the user's reply: an unanswerable sender awaits
// none, and a group only when it addressed the user (see addressed).
func (s *Store) replyState(ctx context.Context, ps []InboxConversation) error {
	var names []string
	var err error
	for i := range ps {
		p := &ps[i]
		if p.Counterpart == "" && p.Type == Direct {
			if p.Counterpart, err = s.partner(ctx, p.ID); err != nil {
				return err
			}
		}
		// A sender that cannot be answered awaits no reply.
		p.AwaitingReply = p.AwaitingReply && ReadsReplies(p.Counterpart)
		if p.Type == Group && p.AwaitingReply {
			if names == nil {
				if names, err = s.myNames(ctx); err != nil {
					return err
				}
			}
			if err := s.addressed(ctx, p, names); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddressedWindow is how far back a message addressing the user in a group
// counts.
const AddressedWindow = 30 * 24 * time.Hour

// addressed decides whether a group waits for the user: since their last
// message there (within AddressedWindow), someone replied to one of their
// messages or named them (see myNames). A group buzzing among others does
// not wait for them.
func (s *Store) addressed(ctx context.Context, p *InboxConversation, names []string) error {
	from := max(sqlindex.MS(p.MyLastAt), sqlindex.MS(clock.Now().Add(-AddressedWindow)))
	cond, args := addressing(names)
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT m.sender_id, m.ts FROM messages m INDEXED BY messages_by_conversation
		WHERE m.conversation_id = ? AND m.ts > ? AND `+fromOthers+` AND `+cond+`
		ORDER BY m.ts`, append([]any{p.ID, from}, args...)...)
	p.AwaitingReply = false
	return sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var sender string
		var ts int64
		if err := r.Scan(&sender, &ts); err != nil {
			return err
		}
		if !p.AwaitingReply {
			p.AwaitingReply, p.addressedAt = true, sqlindex.FromMS(ts)
		}
		p.Counterpart = sender
		return nil
	})
}

// addressing is the condition that message m addresses the user, with its
// arguments: it replies to one of their messages, or names them (names,
// see myNames).
func addressing(names []string) (string, []any) {
	cond := []string{`EXISTS (SELECT 1 FROM messages x WHERE x.id = m.reply_to AND x.conversation_id = m.conversation_id
		AND (x.from_me = 1 OR x.sender_id IN (` + meHandles + `)))`}
	args := []any{}
	for _, n := range names {
		cond, args = append(cond, `m.text LIKE ? ESCAPE '\'`), append(args, "%"+sqlindex.LikeEscape(n)+"%")
	}
	return "(" + strings.Join(cond, " OR ") + ")", args
}

// myNames are how others name the user in a group: the first name of the
// user's person and an @ before each of their usernames.
func (s *Store) myNames(ctx context.Context) ([]string, error) {
	persons, err := sqlindex.QueryStrings(ctx, s.db, `SELECT name FROM persons WHERE is_me = 1`)
	if err != nil {
		return nil, err
	}
	users, err := sqlindex.QueryStrings(ctx, s.db, `SELECT value FROM identifiers WHERE kind = '`+IdentUsername+`' AND handle_id IN (`+meHandles+`)`)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, n := range persons {
		if f := strings.Fields(n); len(f) > 0 && len([]rune(f[0])) >= 3 {
			names = append(names, f[0])
		}
	}
	for _, u := range users {
		names = append(names, "@"+strings.TrimPrefix(u, "@"))
	}
	return names, nil
}

// partner is the other side of a direct chat nobody else wrote in: the
// chat's ID where that is the partner's handle, else the member who is not
// the user; "" for the user's chat with themselves.
func (s *Store) partner(ctx context.Context, convID string) (string, error) {
	q := `SELECT ?1 WHERE ?1 NOT IN (` + meHandles + `)`
	if !directIsHandle(convID) {
		q = `SELECT person_id FROM participants WHERE conversation_id = ?1 AND person_id NOT IN (` + meHandles + `) ORDER BY person_id LIMIT 1`
	}
	var h string
	if err := s.db.QueryRowContext(ctx, q, convID).Scan(&h); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return h, nil
}

type scanFunc func(dest ...any) error

func (f scanFunc) Scan(dest ...any) error { return f(dest...) }

// fillUnanswered counts the messages from others since the user's last
// one: a range of messages_reply_state, read from the index alone.
func (s *Store) fillUnanswered(ctx context.Context, p *InboxConversation) error {
	var n int
	var first int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(m.ts), 0) FROM messages m INDEXED BY messages_reply_state
		WHERE m.conversation_id = ? AND m.ts > ? AND `+fromOthers, // #nosec G202 -- constant fragment
		p.ID, sqlindex.MS(p.MyLastAt)).Scan(&n, &first)
	p.Unanswered, p.WaitingSince = n, sqlindex.FromMS(first)
	if !p.addressedAt.IsZero() {
		p.WaitingSince = p.addressedAt
	}
	return err
}

// PersonOfHandle returns the person a handle is linked to, falling back to
// the handle's own name when it is not linked.
func (s *Store) PersonOfHandle(ctx context.Context, handle string) (HandlePerson, error) {
	out := HandlePerson{HandleID: handle}
	var err error
	if out.ID, err = personOfHandle(ctx, s.db, handle); err != nil {
		return out, err
	}
	if out.ID != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT name FROM persons WHERE id = ?`, out.ID).Scan(&out.Name); err != nil {
			return out, err
		}
		if out.Organization, err = s.organization(ctx, out.ID); err != nil {
			return out, err
		}
	}
	if out.Name == "" {
		err = s.db.QueryRowContext(ctx, `SELECT name FROM people WHERE id = ?`, handle).Scan(&out.Name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}
	return out, nil
}
