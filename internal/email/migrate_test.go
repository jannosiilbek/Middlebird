package email

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// legacySchema is mail.db as earlier versions wrote it.
const legacySchema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS accounts (
	id      TEXT PRIMARY KEY,
	network TEXT NOT NULL,
	alias   TEXT NOT NULL,
	address TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS labels (
	id         TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	name       TEXT NOT NULL,
	type       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS labels_by_account ON labels (account_id);
-- Addresses an account can send as (Gmail send-as aliases), with their
-- signatures.
CREATE TABLE IF NOT EXISTS identities (
	account_id TEXT NOT NULL,
	address    TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	signature  TEXT NOT NULL DEFAULT '',
	is_default INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, address)
);
CREATE TABLE IF NOT EXISTS threads (
	id              TEXT PRIMARY KEY,
	account_id      TEXT NOT NULL,
	native_id       TEXT NOT NULL,
	subject         TEXT NOT NULL DEFAULT '',
	snippet         TEXT NOT NULL DEFAULT '',
	first_ts        INTEGER NOT NULL DEFAULT 0,
	last_ts         INTEGER NOT NULL DEFAULT 0,
	message_count   INTEGER NOT NULL DEFAULT 0,
	unread_count    INTEGER NOT NULL DEFAULT 0,
	starred         INTEGER NOT NULL DEFAULT 0,
	has_attachment  INTEGER NOT NULL DEFAULT 0,
	labels          TEXT NOT NULL DEFAULT '[]',
	participants    TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS threads_recent ON threads (last_ts DESC, id DESC);
CREATE INDEX IF NOT EXISTS threads_by_account ON threads (account_id, last_ts DESC);
CREATE TABLE IF NOT EXISTS messages (
	seq             INTEGER PRIMARY KEY AUTOINCREMENT,
	id              TEXT NOT NULL UNIQUE,
	thread_id       TEXT NOT NULL,
	account_id      TEXT NOT NULL,
	native_id       TEXT NOT NULL,
	from_name       TEXT NOT NULL DEFAULT '',
	from_email      TEXT NOT NULL DEFAULT '',
	from_text       TEXT NOT NULL DEFAULT '',
	to_json         TEXT NOT NULL DEFAULT '[]',
	cc_json         TEXT NOT NULL DEFAULT '[]',
	bcc_json        TEXT NOT NULL DEFAULT '[]',
	reply_to_json   TEXT NOT NULL DEFAULT '[]',
	recipients_text TEXT NOT NULL DEFAULT '',
	subject         TEXT NOT NULL DEFAULT '',
	ts              INTEGER NOT NULL,
	snippet         TEXT NOT NULL DEFAULT '',
	body            TEXT NOT NULL DEFAULT '',
	body_from_html  INTEGER NOT NULL DEFAULT 0,
	labels          TEXT NOT NULL DEFAULT '[]',
	unread          INTEGER NOT NULL DEFAULT 0,
	starred         INTEGER NOT NULL DEFAULT 0,
	attachments     TEXT NOT NULL DEFAULT '[]',
	message_id_hdr  TEXT NOT NULL DEFAULT '',
	in_reply_to     TEXT NOT NULL DEFAULT '',
	refs            TEXT NOT NULL DEFAULT '',
	size_bytes      INTEGER NOT NULL DEFAULT 0,
	deleted         INTEGER NOT NULL DEFAULT 0,
	change_seq      INTEGER NOT NULL,
	change_kind     TEXT NOT NULL DEFAULT 'new'
);
CREATE INDEX IF NOT EXISTS messages_by_thread ON messages (thread_id, ts, seq);
CREATE INDEX IF NOT EXISTS messages_by_account ON messages (account_id, ts);
CREATE INDEX IF NOT EXISTS messages_by_change ON messages (change_seq);
-- Every From/To/Cc/Bcc/Reply-To address of a message, lowercased, one row
-- each, for filtering and for linking people across sources.
CREATE TABLE IF NOT EXISTS message_addresses (
	message_id TEXT NOT NULL,
	role       TEXT NOT NULL, -- from, to, cc, bcc, reply_to
	address    TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (message_id, role, address)
);
CREATE INDEX IF NOT EXISTS message_addresses_by_address ON message_addresses (address);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5 (
	subject, from_text, recipients_text, body,
	content='messages', content_rowid='seq', tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts (rowid, subject, from_text, recipients_text, body)
	VALUES (new.seq, new.subject, new.from_text, new.recipients_text, new.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts (messages_fts, rowid, subject, from_text, recipients_text, body)
	VALUES ('delete', old.seq, old.subject, old.from_text, old.recipients_text, old.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF subject, from_text, recipients_text, body ON messages BEGIN
	INSERT INTO messages_fts (messages_fts, rowid, subject, from_text, recipients_text, body)
	VALUES ('delete', old.seq, old.subject, old.from_text, old.recipients_text, old.body);
	INSERT INTO messages_fts (rowid, subject, from_text, recipients_text, body)
	VALUES (new.seq, new.subject, new.from_text, new.recipients_text, new.body);
END;


CREATE TABLE IF NOT EXISTS sync_state (
	account_id    TEXT PRIMARY KEY,
	window_since  INTEGER NOT NULL DEFAULT 0,  -- ms; 0 = all mail
	run_since     INTEGER NOT NULL DEFAULT -1, -- window of the current backfill run; -1 = none
	page_token    TEXT NOT NULL DEFAULT '',
	resync        INTEGER NOT NULL DEFAULT 0,
	fetched       INTEGER NOT NULL DEFAULT 0,
	covered_since INTEGER NOT NULL DEFAULT -1, -- oldest date fully indexed; -1 = nothing yet, 0 = all
	change_cursor TEXT NOT NULL DEFAULT '',
	state         TEXT NOT NULL DEFAULT '',
	detail        TEXT NOT NULL DEFAULT '',
	last_checked  INTEGER NOT NULL DEFAULT 0
);
-- Native IDs listed during a resync, to find messages deleted meanwhile.
CREATE TABLE IF NOT EXISTS resync_seen (
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	PRIMARY KEY (account_id, native_id)
);
`

// TestMoveMailDBIn covers the move of an earlier version's mail.db into the
// index: what the inbox had copied (clipped) and what it had not yet.
func TestMoveMailDBIn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	long := strings.Repeat("word ", 5000) // longer than the copy kept
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, legacyFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{legacySchema,
		`INSERT INTO accounts VALUES ('gmail:work', 'gmail', 'work', 'me@work.example')`,
		`INSERT INTO labels VALUES ('gmail:work/Label_1', 'gmail:work', 'Label_1', 'Clients', 'user')`,
		`INSERT INTO sync_state (account_id, window_since, covered_since, change_cursor) VALUES ('gmail:work', 5, 5, '777')`,
		`INSERT INTO meta VALUES ('send:abc', 'gmail:work/t1/m1')`,
		`INSERT INTO messages (id, thread_id, account_id, native_id, from_name, from_email, subject, ts, body, labels, unread, change_seq)
			VALUES ('gmail:work/t1/m1', 'gmail:work/t1', 'gmail:work', 'm1', 'Ann', 'ann@acme.example', 'Offer', 1000, '` + long + `', '["INBOX","UNREAD"]', 1, 1)`,
		`INSERT INTO messages (id, thread_id, account_id, native_id, from_name, from_email, subject, ts, body, labels, change_seq)
			VALUES ('gmail:work/t2/m2', 'gmail:work/t2', 'gmail:work', 'm2', 'Bob', 'bob@beta.example', 'Lunch', 2000, 'Friday?', '["INBOX"]', 2)`,
		`INSERT INTO message_addresses VALUES ('gmail:work/t1/m1', 'from', 'ann@acme.example', 'Ann'), ('gmail:work/t2/m2', 'from', 'bob@beta.example', 'Bob')`,
		`INSERT INTO threads (id, account_id, native_id, subject, last_ts, message_count, unread_count, labels) VALUES
			('gmail:work/t1', 'gmail:work', 't1', 'Offer', 1000, 1, 1, '["INBOX","UNREAD"]'), ('gmail:work/t2', 'gmail:work', 't2', 'Lunch', 2000, 1, 0, '["INBOX"]')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	// The inbox had copied m1, clipped, and not m2.
	ix, err := messaging.Open(ctx, filepath.Join(dir, messaging.LegacyFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.PutMessage(ctx, messaging.Message{ID: "gmail:work/t1/m1", ConversationID: "gmail:work/t1", SenderID: "gmail:ann@acme.example",
		Timestamp: sqlindex.FromMS(1000), Kind: messaging.KindText, Text: "Subject: Offer\n\n" + long[:20000]}, messaging.Email); err != nil {
		t.Fatal(err)
	}
	if err := ix.SetMeta(ctx, mirrorKey, "1"); err != nil {
		t.Fatal(err)
	}
	_ = ix.Close()

	s, err := Open(ctx, dir, "gmail")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := os.Stat(filepath.Join(dir, legacyFile)); !os.IsNotExist(err) {
		t.Errorf("mail.db still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, legacyFile+".migrated")); err != nil {
		t.Errorf("no backup: %v", err)
	}
	if m, err := s.GetMessage(ctx, "gmail:work/t1/m1"); err != nil || m.Body != long || !m.Unread {
		t.Errorf("m1 = %d chars, %+v", len(m.Body), err)
	}
	conv, err := s.Index().GetConversation(ctx, "gmail:work/t2")
	if err != nil || conv.Name != "Lunch" || conv.Type != messaging.Email {
		t.Errorf("t2 conversation = %+v, %v", conv, err)
	}
	if m, err := s.Index().GetMessage(ctx, "gmail:work/t2/m2"); err != nil || m.Text != "Subject: Lunch\n\nFriday?" {
		t.Errorf("m2 = %+v, %v", m, err)
	}
	if st, ok, err := s.Sync(ctx, "gmail:work"); !ok || err != nil || st.ChangeCursor != "777" || st.CoveredSince != 5 {
		t.Errorf("sync state = %+v %v %v", st, ok, err)
	}
	if v, _ := s.Meta(ctx, "send:abc"); v != "gmail:work/t1/m1" {
		t.Errorf("send key = %q", v)
	}
	if ids, err := s.ResolveLabel(ctx, "gmail", "", "Clients"); err != nil || len(ids) != 1 {
		t.Errorf("label = %v, %v", ids, err)
	}
	if v, _ := s.Index().Meta(ctx, mirrorKey); v != "" {
		t.Errorf("mirror watermark kept: %q", v)
	}
	// Opening again finds nothing to move.
	_ = s.Close()
	if s, err = Open(ctx, dir, "gmail"); err != nil {
		t.Fatal(err)
	}
}
