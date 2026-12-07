package email

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Before email lived in the index, an email connector kept its own store,
// mail.db in its data dir, which the inbox copied into the index (its
// watermark mirrorKey). migrateMailDB moves it in once: accounts, labels,
// identities, sync state and threads as they are, every email's row and
// addresses, and its message, written through indexMessage, so what the
// copy had not reached yet (or had clipped) arrives too and nothing it
// already has changes. It goes in batches and resumes after an
// interruption (progress in migratedKey); then mail.db is renamed to
// mail.db.migrated, kept as a backup.

const (
	legacyFile  = "mail.db"
	migratedKey = "email:migrated_seq"
	// mirrorKey and mirrorStateKey are the copy's index meta keys.
	mirrorKey      = "mirror:gmail:seq"
	mirrorStateKey = "mirror:gmail:state"
	// migrateBatch is how many emails one write moves.
	migrateBatch = 1000
)

func (s *Store) migrateMailDB(ctx context.Context, connectorDir string) error {
	path := filepath.Join(connectorDir, legacyFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	old, err := sqlindex.OpenReadOnly(path)
	if err != nil {
		return err
	}
	err = s.moveIn(ctx, old)
	if cerr := old.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(path+suffix, path+".migrated"+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// moveIn copies old (a mail.db) into the index, resuming after the last
// email a previous run moved.
func (s *Store) moveIn(ctx context.Context, old *sql.DB) error {
	done, err := s.Meta(ctx, migratedKey)
	if err != nil {
		return err
	}
	from, _ := strconv.ParseInt(done, 10, 64)
	if done == "" {
		if err := s.moveTables(ctx, old); err != nil {
			return err
		}
	}
	// What the copy reached; emails changed after it need their threads
	// brought up to date.
	var mirrored int64
	if v, err := sqlindex.KV(ctx, s.db, "meta", mirrorKey); err == nil && v != "" {
		mirrored, _ = strconv.ParseInt(v, 10, 64)
	}
	for {
		n, last, err := s.moveMessages(ctx, old, from, mirrored)
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
		from = last
	}
	// The copy's bookkeeping is no longer used.
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN (?, ?)`, mirrorKey, mirrorStateKey)
		return err
	})
}

// moveTables copies everything but the emails, in one write.
func (s *Store) moveTables(ctx context.Context, old *sql.DB) error {
	type copyStep struct {
		from, to string // SELECT list from mail.db, INSERT into the index
		n        int    // columns
	}
	steps := []copyStep{
		{`SELECT id, network, alias, address FROM accounts`, `INSERT OR REPLACE INTO email_accounts (id, network, alias, address)`, 4},
		{`SELECT id, account_id, native_id, name, type FROM labels`, `INSERT OR REPLACE INTO email_labels (id, account_id, native_id, name, type)`, 5},
		{`SELECT account_id, address, name, signature, is_default FROM identities`, `INSERT OR REPLACE INTO email_identities (account_id, address, name, signature, is_default)`, 5},
		{`SELECT account_id, window_since, run_since, page_token, resync, fetched, covered_since, change_cursor, state, detail, last_checked FROM sync_state`,
			`INSERT OR REPLACE INTO email_sync_state (account_id, window_since, run_since, page_token, resync, fetched, covered_since, change_cursor, state, detail, last_checked)`, 11},
		{`SELECT account_id, native_id FROM resync_seen`, `INSERT OR IGNORE INTO email_resync_seen (account_id, native_id)`, 2},
		{`SELECT ` + threadColumnsOld + ` FROM threads`, `INSERT OR REPLACE INTO email_threads (` + threadColumnsOld + `)`, 13},
	}
	return s.ix.Batch(ctx, func(b *messaging.Batch) error {
		tx := b.Tx()
		for _, st := range steps {
			if err := copyRows(ctx, old, tx, st.from, nil, st.to+` VALUES (`+sqlindex.Placeholders(st.n)+`)`, st.n); err != nil {
				return err
			}
		}
		// The store's own keys (send idempotency) move with it.
		rows, err := old.QueryContext(ctx, `SELECT key, value FROM meta`)
		if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var k, v string
			if err := r.Scan(&k, &v); err != nil {
				return err
			}
			return b.SetMeta(ctx, k, v)
		}); err != nil {
			return err
		}
		return b.SetMeta(ctx, migratedKey, "0")
	})
}

const threadColumnsOld = `id, account_id, native_id, subject, snippet, first_ts, last_ts, message_count, unread_count, starred, has_attachment, labels, participants`

// copyRows inserts every row of query (n columns) from src with insert.
func copyRows(ctx context.Context, src *sql.DB, tx *sql.Tx, query string, args []any, insert string, n int) error {
	rows, err := src.QueryContext(ctx, query, args...)
	return sqlindex.Each(rows, err, func(r *sql.Rows) error {
		vals := make([]any, n)
		ptrs := make([]any, n)
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := r.Scan(ptrs...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, insert, vals...)
		return err
	})
}

// moveMessages moves up to migrateBatch emails after seq (mail.db's
// sequence) in one write and returns how many and the last seq.
func (s *Store) moveMessages(ctx context.Context, old *sql.DB, after, mirrored int64) (int, int64, error) {
	rows, err := old.QueryContext(ctx, `SELECT seq, change_seq, id, thread_id, account_id, native_id, from_name, from_email, to_json, cc_json, bcc_json, reply_to_json,
		subject, ts, snippet, body, body_from_html, labels, unread, starred, attachments, message_id_hdr, in_reply_to, refs, size_bytes, deleted
		FROM messages WHERE seq > ? ORDER BY seq LIMIT ?`, after, migrateBatch)
	type oldMessage struct {
		seq, change int64
		cols        []any // the email_messages columns, body excluded
		m           Message
	}
	var ms []oldMessage
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var o oldMessage
		var ts int64
		var deleted int
		var bodyFromHTML, unread, starred, size any
		var to, cc, bcc, replyTo, labels, atts any
		m := &o.m
		if err := r.Scan(&o.seq, &o.change, &m.ID, &m.ThreadID, &m.AccountID, &m.NativeID, &m.From.Name, &m.From.Email, &to, &cc, &bcc, &replyTo,
			&m.Subject, &ts, &m.Snippet, &m.Body, &bodyFromHTML, &labels, &unread, &starred, &atts, &m.MessageIDHeader, &m.InReplyTo, &m.References, &size, &deleted); err != nil {
			return err
		}
		m.Date, m.Deleted = sqlindex.FromMS(ts), deleted == 1
		o.cols = []any{m.ID, m.ThreadID, m.AccountID, m.NativeID, m.From.Name, m.From.Email, to, cc, bcc, replyTo, m.Subject, ts, m.Snippet,
			bodyFromHTML, labels, unread, starred, atts, m.MessageIDHeader, m.InReplyTo, m.References, size, deleted}
		ms = append(ms, o)
		return nil
	})
	if err != nil || len(ms) == 0 {
		return 0, after, err
	}
	last := ms[len(ms)-1].seq
	err = s.Batch(ctx, func(b *Batch) error {
		for _, o := range ms {
			if _, err := b.tx.ExecContext(ctx, `INSERT OR IGNORE INTO email_messages (id, thread_id, account_id, native_id, from_name, from_email,
				to_json, cc_json, bcc_json, reply_to_json, subject, ts, snippet, body_from_html, labels, unread, starred,
				attachments, message_id_hdr, in_reply_to, refs, size_bytes, deleted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, o.cols...); err != nil {
				return err
			}
			if err := copyRows(ctx, old, b.tx, `SELECT message_id, role, address, name FROM message_addresses WHERE message_id = ?`, []any{o.m.ID},
				`INSERT OR IGNORE INTO email_addresses (message_id, role, address, name) VALUES (?, ?, ?, ?)`, 4); err != nil {
				return err
			}
			if o.m.Deleted {
				if err := b.b.DeleteMessage(ctx, o.m.ID); err != nil && !errors.Is(err, messaging.ErrNotFound) {
					return err
				}
			} else if err := b.indexMessage(ctx, o.m); err != nil {
				return err
			}
			if o.change > mirrored {
				b.touch(o.m.ThreadID, true) // the copy had not seen this change
			}
		}
		return b.b.SetMeta(ctx, migratedKey, strconv.FormatInt(last, 10))
	})
	return len(ms), last, err
}
