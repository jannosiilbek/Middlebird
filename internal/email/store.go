package email

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned when an account, thread or message does not exist.
var ErrNotFound = errors.New("not found")

// Store is email in the messaging index: an email connector writes its
// mail here once, and the inbox and email tools read the same rows. A
// thread is a conversation of type email, an email a message whose text
// is its subject and body, and an address a handle <network>:<address>
// with that email as identifier, so email joins search, the embedding
// spaces, the contact filter and contact linking like any chat. What only
// email has (headers, labels, attachment metadata, thread summaries, send-as
// identities, sync bookkeeping) is in the index's email_* tables (see
// messaging's emailSchema). Every write updates both in one transaction.
type Store struct {
	ix *messaging.Store
	db *sql.DB // ix's read pool
	// owned is set when Close closes ix.
	owned bool
}

// Open opens the email store of the connector whose data dir is
// connectorDir, for network: its view of the shared index when that
// exists (otherwise the connector's own messages.db, see
// messaging.OpenNetwork). The mail.db of earlier versions is moved in on
// the first open (see migrateMailDB).
func Open(ctx context.Context, connectorDir, network string) (*Store, error) {
	ix, err := messaging.OpenNetwork(ctx, connectorDir, network)
	if err != nil {
		return nil, err
	}
	s := &Store{ix: ix, db: ix.Reader(), owned: true}
	if err := s.migrateMailDB(ctx, connectorDir); err != nil {
		_ = ix.Close()
		return nil, fmt.Errorf("moving %s into the index: %w", legacyFile, err)
	}
	return s, nil
}

// OpenMemory opens a throwaway in-memory store, for tests.
func OpenMemory(ctx context.Context) (*Store, error) {
	ix, err := messaging.OpenMemory(ctx)
	if err != nil {
		return nil, err
	}
	return &Store{ix: ix, db: ix.Reader(), owned: true}, nil
}

// On is the email store over an index the caller already has open (the
// inbox's); Close leaves the index open.
func On(ix *messaging.Store) *Store { return &Store{ix: ix, db: ix.Reader()} }

// Index is the messaging index the store keeps its mail in.
func (s *Store) Index() *messaging.Store { return s.ix }

// Close releases the store.
func (s *Store) Close() error {
	if !s.owned {
		return nil
	}
	return s.ix.Close()
}

// SetMeta stores a key/value, e.g. a send's idempotency key.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	return s.ix.SetMeta(ctx, key, value)
}

// Meta returns a value stored with SetMeta, or "" if unset.
func (s *Store) Meta(ctx context.Context, key string) (string, error) { return s.ix.Meta(ctx, key) }

// write runs fn in one write transaction of the index.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.ix.Batch(ctx, func(b *messaging.Batch) error { return fn(b.Tx()) })
}

// exec runs one statement in a write transaction.
func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

// --- accounts and labels ---

// PutAccount records a mailbox.
func (s *Store) PutAccount(ctx context.Context, a Account) error {
	return s.exec(ctx, `INSERT INTO email_accounts (id, network, alias, address) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET address = CASE WHEN excluded.address != '' THEN excluded.address ELSE address END`,
		a.ID, a.Network, a.Alias, a.Address)
}

// Accounts returns the mailboxes of a network, by alias.
func (s *Store) Accounts(ctx context.Context, network string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, network, alias, address FROM email_accounts WHERE network = ? ORDER BY alias`, network)
	return sqlindex.Collect(rows, err, func(r scanner) (Account, error) {
		var a Account
		err := r.Scan(&a.ID, &a.Network, &a.Alias, &a.Address)
		return a, err
	})
}

// RemoveAccount removes a mailbox and everything indexed for it.
func (s *Store) RemoveAccount(ctx context.Context, accountID string) error {
	return s.ix.Batch(ctx, func(b *messaging.Batch) error {
		if err := deleteMail(ctx, b, accountID); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM email_sync_state WHERE account_id = ?`, `DELETE FROM email_labels WHERE account_id = ?`,
			`DELETE FROM email_identities WHERE account_id = ?`, `DELETE FROM email_accounts WHERE id = ?`,
		} {
			if _, err := b.Tx().ExecContext(ctx, q, accountID); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteMail deletes an account's mail: its threads as conversations with
// their messages, and its email rows.
func deleteMail(ctx context.Context, b *messaging.Batch, accountID string) error {
	if err := b.DeleteConversations(ctx, accountID+"/"); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM email_addresses WHERE message_id IN (SELECT id FROM email_messages WHERE account_id = ?)`,
		`DELETE FROM email_messages WHERE account_id = ?`, `DELETE FROM email_threads WHERE account_id = ?`,
		`DELETE FROM email_resync_seen WHERE account_id = ?`,
	} {
		if _, err := b.Tx().ExecContext(ctx, q, accountID); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceLabels replaces an account's label list.
func (s *Store) ReplaceLabels(ctx context.Context, accountID string, labels []Label) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM email_labels WHERE account_id = ?`, accountID); err != nil {
			return err
		}
		for _, l := range labels {
			if err := putLabel(ctx, tx, accountID, l); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutLabel adds or renames one label of an account.
func (s *Store) PutLabel(ctx context.Context, accountID string, l Label) error {
	return s.write(ctx, func(tx *sql.Tx) error { return putLabel(ctx, tx, accountID, l) })
}

func putLabel(ctx context.Context, tx *sql.Tx, accountID string, l Label) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO email_labels (id, account_id, native_id, name, type) VALUES (?, ?, ?, ?, ?)`,
		LabelID(accountID, l.NativeID), accountID, l.NativeID, l.Name, l.Type)
	return err
}

// ReplaceIdentities replaces the addresses an account can send as.
func (s *Store) ReplaceIdentities(ctx context.Context, accountID string, ids []Identity) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM email_identities WHERE account_id = ?`, accountID); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO email_identities (account_id, address, name, signature, is_default) VALUES (?, ?, ?, ?, ?)`,
				accountID, strings.ToLower(id.Address), id.Name, id.SignatureHTML, id.Default); err != nil {
				return err
			}
		}
		return nil
	})
}

// ownAddresses returns every address of account a: its own and its
// send-as aliases.
func (s *Store) ownAddresses(ctx context.Context, a Account) []string {
	out := []string{a.Address}
	ids, _ := s.Identities(ctx, a.ID)
	for _, id := range ids {
		out = append(out, id.Address)
	}
	return out
}

// own is the addresses of account a, lowercased (see ownAddresses): mail
// from them is the user's.
func (s *Store) own(ctx context.Context, a Account) map[string]bool {
	out := map[string]bool{}
	for _, addr := range s.ownAddresses(ctx, a) {
		out[strings.ToLower(addr)] = true
	}
	return out
}

// Identities returns the addresses an account can send as, the default
// first.
func (s *Store) Identities(ctx context.Context, accountID string) ([]Identity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT address, name, signature, is_default FROM email_identities WHERE account_id = ? ORDER BY is_default DESC, address`, accountID)
	return sqlindex.Collect(rows, err, func(r scanner) (Identity, error) {
		var id Identity
		err := r.Scan(&id.Address, &id.Name, &id.SignatureHTML, &id.Default)
		return id, err
	})
}

// LabelCount is a label with how many indexed messages carry it.
type LabelCount struct {
	Label
	Messages int
	Unread   int
}

// Labels returns an account's labels with local message counts; accountID ""
// means every account of network.
func (s *Store) Labels(ctx context.Context, network, accountID string) ([]LabelCount, error) {
	return s.labels(ctx, network, accountID, true)
}

// labels lists the labels of network (one account when accountID is set),
// with message counts when counts is set (zero otherwise).
func (s *Store) labels(ctx context.Context, network, accountID string, counts bool) ([]LabelCount, error) {
	where, args := "a.network = ?", []any{network}
	if accountID != "" {
		where += " AND l.account_id = ?"
		args = append(args, accountID)
	}
	with, cols, join := "", "0, 0", ""
	if counts {
		// Every label of every message of the accounts, counted in one pass.
		cwhere := strings.ReplaceAll(where, "l.account_id", "m.account_id")
		with = `WITH counts AS (SELECT m.account_id, j.value AS native_id, COUNT(*) AS n, SUM(m.unread = 1) AS unread
			FROM email_messages m JOIN email_accounts a ON a.id = m.account_id, json_each(m.labels) j
			WHERE m.deleted = 0 AND ` + cwhere + ` GROUP BY m.account_id, j.value) `
		cols, join = "COALESCE(c.n, 0), COALESCE(c.unread, 0)", " LEFT JOIN counts c ON c.account_id = l.account_id AND c.native_id = l.native_id"
		args = append(slices.Clone(args), args...)
	}
	// #nosec G202 -- constant fragments only
	rows, err := s.db.QueryContext(ctx, with+`SELECT l.id, l.account_id, l.native_id, l.name, l.type, `+cols+`
		FROM email_labels l JOIN email_accounts a ON a.id = l.account_id`+join+` WHERE `+where+` ORDER BY l.account_id, l.type = 'user', l.name`, args...)
	return sqlindex.Collect(rows, err, func(r scanner) (LabelCount, error) {
		var l LabelCount
		err := r.Scan(&l.ID, &l.AccountID, &l.NativeID, &l.Name, &l.Type, &l.Messages, &l.Unread)
		return l, err
	})
}

// LabelNames maps native label IDs to names for one account.
func (s *Store) LabelNames(ctx context.Context, accountID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT native_id, name FROM email_labels WHERE account_id = ?`, accountID)
	out := map[string]string{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, name string
		err := r.Scan(&id, &name)
		out[id] = name
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// --- messages ---

// KnownNativeIDs returns which of the given native message IDs of an account
// are already indexed.
func (s *Store) KnownNativeIDs(ctx context.Context, accountID string, nativeIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	for chunk := range slices.Chunk(nativeIDs, 400) {
		// #nosec G202 -- only placeholders are concatenated
		ids, err := sqlindex.QueryStrings(ctx, s.db, `SELECT native_id FROM email_messages WHERE account_id = ? AND native_id IN (`+sqlindex.Placeholders(len(chunk))+`)`,
			append([]any{accountID}, sqlindex.Args(chunk)...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out[id] = true
		}
	}
	return out, nil
}

// Batch is one write transaction for several message changes, e.g. a page
// of fetched mail. Its methods are the Store's message writes; they take
// effect together when the Batch's function returns nil, and each thread
// they touched (its summary and its conversation, participants and
// handles) is brought up to date once, at the end.
type Batch struct {
	b       *messaging.Batch
	tx      *sql.Tx
	threads map[string]bool // touched threads: true when their messages may have changed, false for labels only
	own     map[string]bool // the user's addresses (see ownAddresses)
}

// Batch runs fn in one write transaction, committing when fn returns nil.
func (s *Store) Batch(ctx context.Context, fn func(b *Batch) error) error {
	return s.ix.Batch(ctx, func(mb *messaging.Batch) error {
		b := &Batch{b: mb, tx: mb.Tx(), threads: map[string]bool{}}
		if err := fn(b); err != nil {
			return err
		}
		ids := make([]string, 0, len(b.threads))
		for id := range b.threads {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if err := b.refreshThread(ctx, id, b.threads[id]); err != nil {
				return err
			}
		}
		return nil
	})
}

// write runs one Batch method as its own transaction.
func write[T any](ctx context.Context, s *Store, fn func(b *Batch) (T, error)) (T, error) {
	var v T
	err := s.Batch(ctx, func(b *Batch) error {
		var err error
		v, err = fn(b)
		return err
	})
	return v, err
}

// PutMessage inserts a message, or updates its labels if it is already
// indexed (content of an email never changes). It reports whether anything
// changed. A deleted message is never resurrected.
func (s *Store) PutMessage(ctx context.Context, m Message) (bool, error) {
	return write(ctx, s, func(b *Batch) (bool, error) { return b.PutMessage(ctx, m) })
}

// PutMessages stores msgs (see PutMessage) in one batch.
func (s *Store) PutMessages(ctx context.Context, msgs []Message) error {
	return s.Batch(ctx, func(b *Batch) error {
		for _, m := range msgs {
			if _, err := b.PutMessage(ctx, m); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordArrival marks a message confirmed by mailbox history, including when a
// concurrent backfill indexed it first.
func (b *Batch) RecordArrival(ctx context.Context, id, owner string) error {
	return b.b.RecordArrival(ctx, id, owner)
}

// PutMessage is Store.PutMessage in the batch.
func (b *Batch) PutMessage(ctx context.Context, m Message) (bool, error) {
	labels := normLabels(m.Labels)
	var curLabels string
	var deleted int
	err := b.tx.QueryRowContext(ctx, `SELECT labels, deleted FROM email_messages WHERE id = ?`, m.ID).Scan(&curLabels, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := b.insert(ctx, m, labels); err != nil {
			return false, err
		}
		b.touch(m.ThreadID, true)
	case err != nil:
		return false, err
	case deleted == 1:
		return false, nil
	default:
		return b.setLabels(ctx, m.ID, m.ThreadID, curLabels, labels)
	}
	return true, nil
}

// touch marks a thread for refreshing at the end of the batch; members
// says whether its messages may have changed, not only their labels.
func (b *Batch) touch(threadID string, members bool) {
	b.threads[threadID] = members || b.threads[threadID]
}

// insert writes a new message: its email row and addresses, and its
// message in the thread's conversation.
func (b *Batch) insert(ctx context.Context, m Message, labels []string) error {
	unread, starred := LabelFlags(labels)
	if _, err := b.tx.ExecContext(ctx, `INSERT INTO email_messages (id, thread_id, account_id, native_id, from_name, from_email,
		to_json, cc_json, bcc_json, reply_to_json, subject, ts, snippet, body_from_html, labels, unread, starred,
		attachments, message_id_hdr, in_reply_to, refs, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.ThreadID, m.AccountID, m.NativeID, m.From.Name, m.From.Email,
		sqlindex.JSON(nonNil(m.To)), sqlindex.JSON(nonNil(m.Cc)), sqlindex.JSON(nonNil(m.Bcc)), sqlindex.JSON(nonNil(m.ReplyTo)),
		m.Subject, sqlindex.MS(m.Date), m.Snippet, sqlindex.B2I(m.BodyFromHTML), sqlindex.JSON(labels), sqlindex.B2I(unread), sqlindex.B2I(starred),
		sqlindex.JSON(nonNil(m.Attachments)), m.MessageIDHeader, m.InReplyTo, m.References, m.SizeBytes); err != nil {
		return err
	}
	if err := putAddresses(ctx, b.tx, m); err != nil {
		return err
	}
	return b.indexMessage(ctx, m)
}

// indexMessage writes an email as a message of its thread's conversation:
// sent by the handle of its From address, its text the subject and body.
// It is the user's when the mailbox put it in Sent or it is from one of
// the user's addresses (see ownAddresses).
func (b *Batch) indexMessage(ctx context.Context, m Message) error {
	own, err := b.ownAddresses(ctx)
	if err != nil {
		return err
	}
	from := strings.ToLower(strings.TrimSpace(m.From.Email))
	name := cmp.Or(strings.TrimSpace(m.From.Name), from)
	mine := slices.Contains(m.Labels, LabelSent) || own[messaging.NormalizeEmail(from)]
	_, err = b.b.PutMessage(ctx, messaging.Message{ID: m.ID, ConversationID: m.ThreadID, SenderID: messaging.EmailHandle(networkOf(m.ThreadID), from),
		SenderName: name, FromMe: mine, Timestamp: m.Date, Kind: messaging.KindText, Text: text(m.Subject, m.Body)}, messaging.Email)
	return err
}

// text is an email's message text: the subject, so search and the
// embedding spaces find it, then the body.
func text(subject, body string) string {
	if subject == "" {
		return body
	}
	return subjectPrefix + subject + "\n\n" + body
}

const subjectPrefix = "Subject: "

// body is the body in an email's message text.
func body(text, subject string) string {
	if subject == "" {
		return text
	}
	return strings.TrimPrefix(text, subjectPrefix+subject+"\n\n")
}

// ownAddresses are the user's addresses on every account: the mailboxes
// and their send-as aliases, normalised as the linker compares them
// (messaging.NormalizeEmail: a dotted Gmail variant is the same mailbox).
// Mail from them is the user's.
func (b *Batch) ownAddresses(ctx context.Context) (map[string]bool, error) {
	if b.own != nil {
		return b.own, nil
	}
	addrs, err := sqlindex.QueryStrings(ctx, b.tx, `SELECT lower(address) FROM email_accounts UNION SELECT address FROM email_identities`)
	if err != nil {
		return nil, err
	}
	b.own = map[string]bool{}
	for _, a := range addrs {
		b.own[messaging.NormalizeEmail(a)] = true
	}
	return b.own, nil
}

func networkOf(id string) string { n, _, _ := strings.Cut(id, ":"); return n }

// putAddresses records a message's addresses, lowercased, once per role.
func putAddresses(ctx context.Context, tx *sql.Tx, m Message) error {
	roles := []struct {
		role string
		as   []Address
	}{{"from", []Address{m.From}}, {"to", m.To}, {"cc", m.Cc}, {"bcc", m.Bcc}, {"reply_to", m.ReplyTo}}
	for _, r := range roles {
		for _, a := range r.as {
			addr := strings.ToLower(strings.TrimSpace(a.Email))
			if addr == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO email_addresses (message_id, role, address, name) VALUES (?, ?, ?, ?)`,
				m.ID, r.role, addr, a.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// ThreadAddresses returns every address on a thread's live messages with
// the name it was given, each address and name pair once.
func (s *Store) ThreadAddresses(ctx context.Context, threadID string) ([]Address, error) {
	return threadAddresses(ctx, s.db, threadID)
}

func threadAddresses(ctx context.Context, q sqlindex.Querier, threadID string) ([]Address, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT a.address, a.name FROM email_addresses a JOIN email_messages m ON m.id = a.message_id
		WHERE m.thread_id = ? AND m.deleted = 0`, threadID)
	return sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (Address, error) {
		var a Address
		err := r.Scan(&a.Email, &a.Name)
		return a, err
	})
}

// Addresses returns a message's addresses by role (from, to, cc, bcc,
// reply_to).
func (s *Store) Addresses(ctx context.Context, messageID string) (map[string][]Address, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT role, address, name FROM email_addresses WHERE message_id = ? ORDER BY rowid`, messageID)
	out := map[string][]Address{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var role string
		var a Address
		if err := r.Scan(&role, &a.Email, &a.Name); err != nil {
			return err
		}
		out[role] = append(out[role], a)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// setLabels gives message id of thread threadID, stored with the labels
// cur (as JSON), the labels next (normalized), when they differ, and
// reports whether it did.
func (b *Batch) setLabels(ctx context.Context, id, threadID, cur string, next []string) (bool, error) {
	if sqlindex.JSON(next) == cur {
		return false, nil
	}
	unread, starred := LabelFlags(next)
	if _, err := b.tx.ExecContext(ctx, `UPDATE email_messages SET labels = ?, unread = ?, starred = ? WHERE id = ?`,
		sqlindex.JSON(next), sqlindex.B2I(unread), sqlindex.B2I(starred), id); err != nil {
		return false, err
	}
	b.touch(threadID, false)
	return true, nil
}

// relabel gives an indexed message the labels next makes of its current
// ones, and reports whether that changed them. It reports ErrNotFound if
// the message is not indexed (or deleted).
func (b *Batch) relabel(ctx context.Context, id string, next func(cur []string) []string) (bool, error) {
	var cur, threadID string
	err := b.tx.QueryRowContext(ctx, `SELECT labels, thread_id FROM email_messages WHERE id = ? AND deleted = 0`, id).Scan(&cur, &threadID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	var labels []string
	_ = json.Unmarshal([]byte(cur), &labels)
	return b.setLabels(ctx, id, threadID, cur, normLabels(next(labels)))
}

// ModifyLabels adds and removes native label IDs on an indexed message. It
// reports ErrNotFound if the message is not indexed (or deleted).
func (s *Store) ModifyLabels(ctx context.Context, id string, add, remove []string) (bool, error) {
	return write(ctx, s, func(b *Batch) (bool, error) { return b.ModifyLabels(ctx, id, add, remove) })
}

// ModifyLabels is Store.ModifyLabels in the batch.
func (b *Batch) ModifyLabels(ctx context.Context, id string, add, remove []string) (bool, error) {
	return b.relabel(ctx, id, func(cur []string) []string {
		return slices.DeleteFunc(append(cur, add...), func(l string) bool { return slices.Contains(remove, l) })
	})
}

// SetLabels gives an indexed message the native label IDs labels, as its
// provider has them now, and reports whether that changed them. It reports
// ErrNotFound if the message is not indexed (or deleted).
func (b *Batch) SetLabels(ctx context.Context, id string, labels []string) (bool, error) {
	return b.relabel(ctx, id, func([]string) []string { return labels })
}

// DeleteMessage marks a message permanently deleted and erases its content.
// Deleting an unknown or already deleted message is not an error.
func (s *Store) DeleteMessage(ctx context.Context, id string) (bool, error) {
	return write(ctx, s, func(b *Batch) (bool, error) { return b.DeleteMessage(ctx, id) })
}

// DeleteMessage is Store.DeleteMessage in the batch.
func (b *Batch) DeleteMessage(ctx context.Context, id string) (bool, error) {
	var threadID string
	err := b.tx.QueryRowContext(ctx, `SELECT thread_id FROM email_messages WHERE id = ? AND deleted = 0`, id).Scan(&threadID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := b.tx.ExecContext(ctx, `UPDATE email_messages SET subject = '', snippet = '', from_name = '', from_email = '',
		to_json = '[]', cc_json = '[]', bcc_json = '[]', reply_to_json = '[]', attachments = '[]', labels = '[]', unread = 0, starred = 0,
		deleted = 1 WHERE id = ?`, id); err != nil {
		return false, err
	}
	if _, err := b.tx.ExecContext(ctx, `DELETE FROM email_addresses WHERE message_id = ?`, id); err != nil {
		return false, err
	}
	if err := b.b.DeleteMessage(ctx, id); err != nil && !errors.Is(err, messaging.ErrNotFound) {
		return false, err
	}
	b.touch(threadID, true)
	return true, nil
}

// refreshThread recomputes a thread's summary from its live messages (and
// deletes it when none are left), and brings its conversation up to date:
// name, unread count and archived state, and, when members is set,
// participants and their handles.
func (b *Batch) refreshThread(ctx context.Context, threadID string, members bool) error {
	t, err := summarize(ctx, b.tx, threadID)
	if err != nil {
		return err
	}
	if t.MessageCount == 0 {
		if _, err := b.tx.ExecContext(ctx, `DELETE FROM email_threads WHERE id = ?`, threadID); err != nil {
			return err
		}
	} else if _, err := b.tx.ExecContext(ctx, `INSERT INTO email_threads (id, account_id, native_id, subject, snippet, first_ts, last_ts, message_count, unread_count,
		starred, has_attachment, labels, participants) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET subject = excluded.subject, snippet = excluded.snippet, first_ts = excluded.first_ts, last_ts = excluded.last_ts,
		message_count = excluded.message_count, unread_count = excluded.unread_count, starred = excluded.starred,
		has_attachment = excluded.has_attachment, labels = excluded.labels, participants = excluded.participants`,
		threadID, t.AccountID, t.NativeID, t.Subject, t.Snippet, sqlindex.MS(t.FirstMessage), sqlindex.MS(t.LastMessageAt), t.MessageCount, t.UnreadCount,
		sqlindex.B2I(t.Starred), sqlindex.B2I(t.HasAttachment), sqlindex.JSON(nonNil(t.Labels)), sqlindex.JSON(nonNil(t.Participants))); err != nil {
		return err
	}
	return b.syncConversation(ctx, t, members)
}

// summarize computes a thread's summary from its live messages.
func summarize(ctx context.Context, tx *sql.Tx, threadID string) (Thread, error) {
	rows, err := tx.QueryContext(ctx, `SELECT account_id, from_name, from_email, subject, ts, snippet, labels, unread, starred, attachments
		FROM email_messages WHERE thread_id = ? AND deleted = 0 ORDER BY ts, rowid`, threadID)
	t := Thread{ID: threadID}
	labelSet := map[string]bool{}
	seen := map[string]bool{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var fromName, fromEmail, subject, snippet, labels, atts string
		var ts int64
		var unread, starred int
		if err := r.Scan(&t.AccountID, &fromName, &fromEmail, &subject, &ts, &snippet, &labels, &unread, &starred, &atts); err != nil {
			return err
		}
		if t.MessageCount == 0 {
			t.FirstMessage = sqlindex.FromMS(ts)
		}
		if t.Subject == "" {
			t.Subject = subject
		}
		t.MessageCount++
		t.LastMessageAt, t.Snippet = sqlindex.FromMS(ts), snippet
		t.UnreadCount += unread
		t.Starred = t.Starred || starred == 1
		t.HasAttachment = t.HasAttachment || hasRealAttachment(atts)
		var ls []string
		_ = json.Unmarshal([]byte(labels), &ls)
		for _, l := range ls {
			labelSet[l] = true
		}
		if key := strings.ToLower(fromEmail); key != "" && !seen[key] {
			seen[key] = true
			t.Participants = append(t.Participants, Address{Name: fromName, Email: fromEmail})
		}
		return nil
	})
	for l := range labelSet {
		t.Labels = append(t.Labels, l)
	}
	sort.Strings(t.Labels)
	_, t.NativeID, _ = strings.Cut(strings.TrimPrefix(threadID, t.AccountID), "/")
	return t, err
}

// syncConversation names a thread's conversation after its subject, sets
// its unread and archived state, and, when members is set, records every
// address on it as a participant and handle (with that email as
// identifier, for linking).
func (b *Batch) syncConversation(ctx context.Context, t Thread, members bool) error {
	network := networkOf(t.ID)
	if err := b.b.UpsertConversation(ctx, messaging.EmailConversation(network, t.ID, t.Subject, t.UnreadCount, t.Labels), messaging.RankChat); err != nil {
		return err
	}
	if !members {
		return nil
	}
	addrs, err := threadAddresses(ctx, b.tx, t.ID)
	if err != nil {
		return err
	}
	var ps []messaging.Participant
	seen := map[string]bool{}
	for _, a := range addrs {
		addr := strings.ToLower(strings.TrimSpace(a.Email))
		if addr == "" || seen[addr] {
			continue
		}
		seen[addr] = true
		h := messaging.EmailHandle(network, addr)
		ps = append(ps, messaging.Participant{PersonID: h, Name: a.Name})
		n, rank := a.Name, messaging.RankPushName
		if n == "" {
			n, rank = addr, messaging.RankAddress
		}
		if err := b.b.SetPersonName(ctx, h, n, rank); err != nil {
			return err
		}
	}
	return b.b.SetParticipants(ctx, t.ID, ps)
}

func hasRealAttachment(js string) bool {
	var as []Attachment
	_ = json.Unmarshal([]byte(js), &as)
	for _, a := range as {
		if !a.Inline {
			return true
		}
	}
	return false
}

func normLabels(ls []string) []string {
	out := slices.Clone(ls)
	sort.Strings(out)
	out = slices.Compact(out)
	if out == nil {
		out = []string{}
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// --- queries ---

// messageFrom joins an email's row to its message, which holds its text.
const (
	messageColumns = `e.id, e.thread_id, e.account_id, e.native_id, e.from_name, e.from_email, e.to_json, e.cc_json, e.bcc_json, e.reply_to_json,
	e.subject, e.ts, e.snippet, COALESCE(m.text, ''), e.body_from_html, e.labels, e.unread, e.starred, e.attachments, e.message_id_hdr, e.in_reply_to, e.refs,
	e.size_bytes, e.deleted`
	messageFrom = `email_messages e LEFT JOIN messages m ON m.id = e.id`
)

type scanner = sqlindex.Scanner

func scanMessage(r scanner) (Message, error) {
	var m Message
	var ts int64
	var fromHTML, unread, starred, deleted int
	var to, cc, bcc, replyTo, labels, atts, txt string
	if err := r.Scan(&m.ID, &m.ThreadID, &m.AccountID, &m.NativeID, &m.From.Name, &m.From.Email, &to, &cc, &bcc, &replyTo,
		&m.Subject, &ts, &m.Snippet, &txt, &fromHTML, &labels, &unread, &starred, &atts, &m.MessageIDHeader, &m.InReplyTo, &m.References,
		&m.SizeBytes, &deleted); err != nil {
		return m, err
	}
	m.Date, m.Body = sqlindex.FromMS(ts), body(txt, m.Subject)
	m.BodyFromHTML, m.Unread, m.Starred, m.Deleted = fromHTML == 1, unread == 1, starred == 1, deleted == 1
	_ = json.Unmarshal([]byte(to), &m.To)
	_ = json.Unmarshal([]byte(cc), &m.Cc)
	_ = json.Unmarshal([]byte(bcc), &m.Bcc)
	_ = json.Unmarshal([]byte(replyTo), &m.ReplyTo)
	_ = json.Unmarshal([]byte(labels), &m.Labels)
	_ = json.Unmarshal([]byte(atts), &m.Attachments)
	return m, nil
}

// GetMessage returns one message by ID.
func (s *Store) GetMessage(ctx context.Context, id string) (Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+` WHERE e.id = ?`, id)) // #nosec G202 -- constant fragments only
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// ThreadMessages returns a thread's live messages, oldest first.
func (s *Store) ThreadMessages(ctx context.Context, threadID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+` WHERE e.thread_id = ? AND e.deleted = 0 ORDER BY e.ts, e.rowid`, threadID) // #nosec G202
	return sqlindex.Collect(rows, err, scanMessage)
}

const threadColumns = `t.id, t.account_id, t.native_id, t.subject, t.snippet, t.first_ts, t.last_ts, t.message_count, t.unread_count, t.starred,
	t.has_attachment, t.labels, t.participants`

func scanThread(r scanner) (Thread, error) {
	var t Thread
	var first, last int64
	var starred, att int
	var labels, parts string
	if err := r.Scan(&t.ID, &t.AccountID, &t.NativeID, &t.Subject, &t.Snippet, &first, &last, &t.MessageCount, &t.UnreadCount, &starred,
		&att, &labels, &parts); err != nil {
		return t, err
	}
	t.FirstMessage, t.LastMessageAt = sqlindex.FromMS(first), sqlindex.FromMS(last)
	t.Starred, t.HasAttachment = starred == 1, att == 1
	_ = json.Unmarshal([]byte(labels), &t.Labels)
	_ = json.Unmarshal([]byte(parts), &t.Participants)
	return t, nil
}

// GetThread returns one thread summary.
func (s *Store) GetThread(ctx context.Context, id string) (Thread, error) {
	t, err := scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadColumns+` FROM email_threads t WHERE t.id = ?`, id)) // #nosec G202
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// ResolveLabel turns a label name or ID into native label IDs: one per
// account (accountID's, or every account's when empty) that has it. System
// labels resolve even before labels are synced.
func (s *Store) ResolveLabel(ctx context.Context, network, accountID, ref string) ([]string, error) {
	ls, err := s.labels(ctx, network, accountID, false)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, l := range ls {
		if strings.EqualFold(l.NativeID, ref) || strings.EqualFold(l.Name, ref) {
			ids = append(ids, l.NativeID)
		}
	}
	if len(ids) == 0 {
		if up := strings.ToUpper(ref); slices.Contains(SystemLabels, up) {
			return []string{up}, nil
		}
		return nil, fmt.Errorf("unknown label %q; use %s_list_labels to see the labels", ref, ToolPrefix)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// ThreadLabels returns the labels of the threads ids.
func (s *Store) ThreadLabels(ctx context.Context, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	for chunk := range slices.Chunk(ids, 400) {
		// #nosec G202 -- only placeholders are concatenated
		rows, err := s.db.QueryContext(ctx, `SELECT id, labels FROM email_threads WHERE id IN (`+sqlindex.Placeholders(len(chunk))+`)`, sqlindex.Args(chunk)...)
		err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var id, labels string
			if err := r.Scan(&id, &labels); err != nil {
				return err
			}
			var ls []string
			_ = json.Unmarshal([]byte(labels), &ls)
			out[id] = ls
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Stats summarises the index for one account.
type Stats struct {
	Threads  int
	Messages int
	Oldest   time.Time
	Newest   time.Time
}

// Stats returns counts and the time range of an account's indexed messages.
func (s *Store) Stats(ctx context.Context, accountID string) (Stats, error) {
	var st Stats
	var oldest, newest int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM email_threads WHERE account_id = ?`, accountID).Scan(&st.Threads); err != nil {
		return st, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(CASE WHEN ts > 0 THEN ts END), 0), COALESCE(MAX(ts), 0) FROM email_messages WHERE account_id = ? AND deleted = 0`,
		accountID).Scan(&st.Messages, &oldest, &newest)
	st.Oldest, st.Newest = sqlindex.FromMS(oldest), sqlindex.FromMS(newest)
	return st, err
}
