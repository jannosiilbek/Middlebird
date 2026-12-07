package messaging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Messages as they come in, for code that reads each one once (the
// attention connector): what arrived after a cursor, how far the index
// got, what the user left unanswered and the facts a filter decides on.

// Arrival is a message as the index received it.
type Arrival struct {
	// Seq is the message's place in the order the index received messages,
	// whatever their time; Arrivals pages on it.
	Seq            int64
	ID             string
	ConversationID string
	Time           time.Time
	// FromMe: the user sent it, from any of their handles (see fromMe).
	FromMe bool
}

// fromMe is the condition that message m is the user's own: sent from_me,
// or from a handle linked to the user.
const fromMe = `(m.from_me = 1 OR m.sender_id IN (` + meHandles + `))`

// Arrivals returns the messages the index received after seq after, in
// that order, but deleted ones and drafts, reading at most limit messages
// (default 500), and the seq to pass next time: that of the last message
// read, so a page of only deleted messages still moves on, or after when
// nothing arrived. An edit keeps a message's seq, so no message arrives
// twice.
func (s *Store) Arrivals(ctx context.Context, after int64, limit int) ([]Arrival, int64, error) {
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT m.seq, m.id, m.conversation_id, m.ts, m.deleted = 0 AND `+notDraft+`, `+fromMe+`
		FROM messages m LEFT JOIN conversations c ON c.id = m.conversation_id WHERE m.seq > ? ORDER BY m.seq LIMIT ?`, after, sqlindex.ClampLimit(limit, 500, 5000))
	next := after
	var out []Arrival
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var a Arrival
		var ts int64
		var keep bool
		if err := r.Scan(&a.Seq, &a.ID, &a.ConversationID, &ts, &keep, &a.FromMe); err != nil {
			return err
		}
		if next = a.Seq; keep {
			a.Time = sqlindex.FromMS(ts)
			out = append(out, a)
		}
		return nil
	})
	return out, next, err
}

// LastSeq is the seq of the newest message the index received (see
// Arrival.Seq), 0 while it holds none.
func (s *Store) LastSeq(ctx context.Context) (int64, error) { return lastSeq(ctx, s.db) }

func lastSeq(ctx context.Context, q sqlindex.RowQuerier) (int64, error) {
	var last int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM messages`).Scan(&last)
	return last, err
}

// Unanswered returns what waits for the user's answer, as arrivals: in
// each conversation active since since, the newest per messages from
// others after both since and the user's last message there (see
// myLastTS), oldest first, drafts left out like in Arrivals. It also
// returns the newest seq in the index, read in the same snapshot, so
// Arrivals from there picks up exactly what comes after.
func (s *Store) Unanswered(ctx context.Context, since time.Time, per int) ([]Arrival, int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	last, err := lastSeq(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	from := sqlindex.MS(since)
	// The conversations first (CROSS JOIN keeps that order), each read from
	// its last answer on.
	// #nosec G202 -- only constant SQL fragments are concatenated; all values are bound parameters.
	rows, err := tx.QueryContext(ctx, `WITH waiting AS MATERIALIZED (
			SELECT c.id, c.type, MAX(?, `+myLastTS+`) AS after FROM conversations c WHERE c.last_message_at > ?),
		ranked AS (
			SELECT m.seq, m.id, m.conversation_id, m.ts, ROW_NUMBER() OVER (PARTITION BY m.conversation_id ORDER BY m.ts DESC, m.seq DESC) AS n
			FROM waiting c CROSS JOIN messages m INDEXED BY messages_reply_state ON m.conversation_id = c.id AND m.ts > c.after
			WHERE `+fromOthers+` AND `+notDraft+`)
		SELECT seq, id, conversation_id, ts FROM ranked WHERE n <= ? ORDER BY ts, seq`, from, from, per)
	out, err := sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (Arrival, error) {
		var a Arrival
		var ts int64
		err := r.Scan(&a.Seq, &a.ID, &a.ConversationID, &ts)
		a.Time = sqlindex.FromMS(ts)
		return a, err
	})
	return out, last, err
}

// TierNone is the tier of a sender linked to no person (see
// MessageFacts); no person has it.
const TierNone = "none"

// MessageFacts is a message with what a filter decides on (the attention
// connector's): where it is, who sent it and whether they read replies,
// and for email its subject and labels. Its FromMe is also true for a
// message from one of the user's handles.
type MessageFacts struct {
	Message
	// Network is the conversation's network; Account is the account it is
	// in: the network for a chat, the mailbox (<network>:<alias>) for email.
	Network, Account string
	Type             ConversationType
	// Archived: the conversation is archived (email: out of the inbox).
	Archived bool
	// Domain is the domain of the sender's email address, "" for a sender
	// with none.
	Domain string
	// Contact is the sender's person, "" when their handle is linked to
	// none; Tier is that person's tier, TierNone then.
	Contact, Tier string
	// Automated: the sender reads no replies (see ReadsReplies).
	Automated bool
	// Addressed: the message is aimed at the user. In a group or channel
	// it replies to them or names them (see addressing); an email does
	// that or lists one of their addresses in To, so mail they are only
	// copied on is not; a direct chat always is.
	Addressed bool
	// Subject, Labels (native label IDs: INBOX, SPAM, CATEGORY_UPDATES,
	// Label_12) and Recipients (its To, Cc and Bcc addresses, lowercased)
	// are an email's; empty for chats.
	Subject    string
	Labels     []string
	Recipients []string
}

// Draft reports whether the message is an email draft: the user's, but
// it has not gone out (see notDraft).
func (f MessageFacts) Draft() bool { return f.Type == Email && slices.Contains(f.Labels, LabelDraft) }

// toMe is the condition that email m lists one of the user's addresses
// in To.
const toMe = `EXISTS (SELECT 1 FROM email_addresses a WHERE c.type = 'email' AND a.message_id = m.id AND a.role = 'to'
		AND c.network || ':' || a.address IN (` + meHandles + `))`

// MessageFacts reads the facts of the messages ids as they are now, by
// message ID; an ID the index does not have is left out.
func (s *Store) MessageFacts(ctx context.Context, ids []string) (map[string]MessageFacts, error) {
	names, err := s.myNames(ctx)
	if err != nil {
		return nil, err
	}
	addressed, args := addressing(names)
	out := map[string]MessageFacts{}
	for chunk := range slices.Chunk(ids, 400) {
		// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
		rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+`, c.network, c.type, c.archived, m.sender_id IN (`+meHandles+`),
				CASE WHEN c.type = 'direct' THEN 1 ELSE `+addressed+` OR `+toMe+` END, COALESCE(e.subject, ''), COALESCE(e.labels, '[]'),
				(SELECT json_group_array(a.address) FROM email_addresses a WHERE a.message_id = m.id AND a.role IN ('to', 'cc', 'bcc'))
			FROM `+messageFrom+` JOIN conversations c ON c.id = m.conversation_id LEFT JOIN email_messages e ON e.id = m.id
			WHERE m.id IN (`+sqlindex.Placeholders(len(chunk))+`)`, append(slices.Clone(args), sqlindex.Args(chunk)...)...)
		err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var f MessageFacts
			var archived, mine, addr int
			var labels, recipients string
			m, _, err := scanMessage(r, &f.Network, &f.Type, &archived, &mine, &addr, &f.Subject, &labels, &recipients)
			if err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(labels), &f.Labels); err != nil {
				return fmt.Errorf("labels of %s: %w", m.ID, err)
			}
			if err := json.Unmarshal([]byte(recipients), &f.Recipients); err != nil {
				return fmt.Errorf("recipients of %s: %w", m.ID, err)
			}
			f.Message, f.Archived, f.Addressed = m, archived == 1, addr == 1
			f.FromMe = f.FromMe || mine == 1
			f.Account, f.Automated = f.Network, !ReadsReplies(f.SenderID)
			if acct, _, ok := strings.Cut(f.ConversationID, "/"); ok && f.Type == Email {
				f.Account = acct
			}
			if kind, v := derivedIdentifiers(f.SenderID); kind == IdentEmail {
				_, f.Domain, _ = strings.Cut(v, "@")
			}
			out[f.ID] = f
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// The senders' persons, once each, after the rows are read: a test
	// store has a single connection.
	type person struct{ id, tier string }
	persons := map[string]person{}
	for id, f := range out {
		p, ok := persons[f.SenderID]
		if !ok {
			if p.id, p.tier, err = s.personTier(ctx, f.SenderID); err != nil {
				return nil, err
			}
			persons[f.SenderID] = p
		}
		f.Contact, f.Tier = p.id, p.tier
		out[id] = f
	}
	return out, nil
}

// personTier is the person a handle is linked to and the person's tier,
// or "" and TierNone when it is linked to none.
func (s *Store) personTier(ctx context.Context, handle string) (string, string, error) {
	id, err := personOfHandle(ctx, s.db, handle)
	if err != nil || id == "" {
		return "", TierNone, err
	}
	var tier string
	err = s.db.QueryRowContext(ctx, `SELECT tier FROM persons WHERE id = ?`, id).Scan(&tier)
	if errors.Is(err, sql.ErrNoRows) {
		return "", TierNone, nil
	}
	return id, tier, err
}
