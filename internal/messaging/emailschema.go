package messaging

// emailSchema is what the index keeps of email beyond its conversations
// and messages (schema step 9). internal/email reads and writes it; it is
// here because the index has one schema history. An email's conversation
// is its thread (type email) and its message row holds the text that
// search and the embedding spaces read: the subject and the whole plain
// text body.
const emailSchema = `
CREATE TABLE IF NOT EXISTS email_accounts (
	id      TEXT PRIMARY KEY,
	network TEXT NOT NULL,
	alias   TEXT NOT NULL,
	address TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS email_labels (
	id         TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	name       TEXT NOT NULL,
	type       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS email_labels_by_account ON email_labels (account_id);
-- Addresses an account can send as (Gmail send-as aliases), with their
-- signatures.
CREATE TABLE IF NOT EXISTS email_identities (
	account_id TEXT NOT NULL,
	address    TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	signature  TEXT NOT NULL DEFAULT '',
	is_default INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, address)
);
-- A thread's summary, recomputed from its live messages on every change.
CREATE TABLE IF NOT EXISTS email_threads (
	id             TEXT PRIMARY KEY,
	account_id     TEXT NOT NULL,
	native_id      TEXT NOT NULL,
	subject        TEXT NOT NULL DEFAULT '',
	snippet        TEXT NOT NULL DEFAULT '',
	first_ts       INTEGER NOT NULL DEFAULT 0,
	last_ts        INTEGER NOT NULL DEFAULT 0,
	message_count  INTEGER NOT NULL DEFAULT 0,
	unread_count   INTEGER NOT NULL DEFAULT 0,
	starred        INTEGER NOT NULL DEFAULT 0,
	has_attachment INTEGER NOT NULL DEFAULT 0,
	labels         TEXT NOT NULL DEFAULT '[]',
	participants   TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS email_threads_by_account ON email_threads (account_id, last_ts DESC);
-- An email's headers, labels and attachment metadata; its text is in
-- messages (same id).
CREATE TABLE IF NOT EXISTS email_messages (
	id             TEXT PRIMARY KEY,
	thread_id      TEXT NOT NULL,
	account_id     TEXT NOT NULL,
	native_id      TEXT NOT NULL,
	from_name      TEXT NOT NULL DEFAULT '',
	from_email     TEXT NOT NULL DEFAULT '',
	to_json        TEXT NOT NULL DEFAULT '[]',
	cc_json        TEXT NOT NULL DEFAULT '[]',
	bcc_json       TEXT NOT NULL DEFAULT '[]',
	reply_to_json  TEXT NOT NULL DEFAULT '[]',
	subject        TEXT NOT NULL DEFAULT '',
	ts             INTEGER NOT NULL,
	snippet        TEXT NOT NULL DEFAULT '',
	body_from_html INTEGER NOT NULL DEFAULT 0,
	labels         TEXT NOT NULL DEFAULT '[]',
	unread         INTEGER NOT NULL DEFAULT 0,
	starred        INTEGER NOT NULL DEFAULT 0,
	attachments    TEXT NOT NULL DEFAULT '[]',
	message_id_hdr TEXT NOT NULL DEFAULT '',
	in_reply_to    TEXT NOT NULL DEFAULT '',
	refs           TEXT NOT NULL DEFAULT '',
	size_bytes     INTEGER NOT NULL DEFAULT 0,
	deleted        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS email_messages_by_thread ON email_messages (thread_id, ts);
CREATE INDEX IF NOT EXISTS email_messages_by_account ON email_messages (account_id, native_id);
CREATE INDEX IF NOT EXISTS email_messages_by_date ON email_messages (account_id, ts);
-- Every From/To/Cc/Bcc/Reply-To address of a message, lowercased.
CREATE TABLE IF NOT EXISTS email_addresses (
	message_id TEXT NOT NULL,
	role       TEXT NOT NULL, -- from, to, cc, bcc, reply_to
	address    TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (message_id, role, address)
);
-- Per-account sync bookkeeping: the sync window, the resumable backfill
-- run, the provider's change cursor (Gmail's history ID) and the last
-- reported status, which CLI commands read without the daemon.
CREATE TABLE IF NOT EXISTS email_sync_state (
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
CREATE TABLE IF NOT EXISTS email_resync_seen (
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	PRIMARY KEY (account_id, native_id)
) WITHOUT ROWID;
`
