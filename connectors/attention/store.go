package attention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned for an attention, review or filter that does not
// exist.
var ErrNotFound = errors.New("not found")

// IndexFile is the attention database's file name, next to the shared
// index.
const IndexFile = "attention.db"

const schema = sqlindex.MetaSchema + `
CREATE TABLE IF NOT EXISTS attentions (
	id          TEXT PRIMARY KEY,
	kind        TEXT NOT NULL,
	title       TEXT NOT NULL,
	summary     TEXT NOT NULL DEFAULT '',
	why         TEXT NOT NULL DEFAULT '',
	urgency     INTEGER NOT NULL DEFAULT 1,
	due         TEXT NOT NULL DEFAULT '',
	due_ts      INTEGER NOT NULL DEFAULT 0,
	last_in_ts  INTEGER NOT NULL DEFAULT 0,
	status      TEXT NOT NULL,
	moved_ts    INTEGER NOT NULL DEFAULT 0,
	done_reason TEXT NOT NULL DEFAULT '',
	note        TEXT NOT NULL DEFAULT '',
	until_ts    INTEGER NOT NULL DEFAULT 0,
	task_id     TEXT NOT NULL DEFAULT '',
	created_by  TEXT NOT NULL,
	run_id      TEXT NOT NULL DEFAULT '',
	created_ts  INTEGER NOT NULL,
	updated_ts  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS attentions_by_status ON attentions (status, updated_ts);
CREATE TABLE IF NOT EXISTS attention_messages (
	attention_id    TEXT NOT NULL,
	message_id      TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	sender_id       TEXT NOT NULL,
	ts              INTEGER NOT NULL,
	from_me         INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (attention_id, message_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS attention_messages_by_message ON attention_messages (message_id);
CREATE INDEX IF NOT EXISTS attention_messages_by_conversation ON attention_messages (conversation_id);
CREATE TABLE IF NOT EXISTS attention_horizons (
	attention_id    TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	ts              INTEGER NOT NULL,
	PRIMARY KEY (attention_id, conversation_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS reviews (
	message_id      TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	ts              INTEGER NOT NULL,
	from_me         INTEGER NOT NULL DEFAULT 0,
	status          TEXT NOT NULL,
	reason          TEXT NOT NULL DEFAULT '',
	filter_id       TEXT NOT NULL DEFAULT '',
	forced          INTEGER NOT NULL DEFAULT 0,
	holder          TEXT NOT NULL DEFAULT '',
	claimed_ts      INTEGER NOT NULL DEFAULT 0,
	run_id          TEXT NOT NULL DEFAULT '',
	seen_ts         INTEGER NOT NULL,
	decided_ts      INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS reviews_by_status ON reviews (status, conversation_id, seen_ts);
CREATE INDEX IF NOT EXISTS reviews_by_conversation ON reviews (conversation_id, ts);
CREATE INDEX IF NOT EXISTS reviews_by_decided ON reviews (decided_ts);
CREATE TABLE IF NOT EXISTS batches (
	run_id          TEXT NOT NULL,
	message_id      TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	ts              INTEGER NOT NULL,
	claimed_ts      INTEGER NOT NULL,
	PRIMARY KEY (run_id, message_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS filters (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL,
	action     TEXT NOT NULL,
	conditions TEXT NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	position   INTEGER NOT NULL,
	created_ts INTEGER NOT NULL,
	updated_ts INTEGER NOT NULL
);
`

// defaults are the filters Middlebird shipped first, in order: noise Gmail
// sorts out itself, channels, group talk that is not for the user, and
// what the user archived; migration 2 merges them to four. Automated senders in Primary stay reviewed: bills and security
// notices come from them.
const defaults = `
INSERT INTO filters (id, title, action, conditions, enabled, position, created_ts, updated_ts) VALUES
	('f_defa000001', 'Spam and trash', 'skip', '[{"field":"labels","op":"is","values":["SPAM","TRASH"]}]', 1, 0, 0, 0),
	('f_defa000002', 'Promotions, social and forums', 'skip',
		'[{"field":"labels","op":"is","values":["CATEGORY_PROMOTIONS","CATEGORY_SOCIAL","CATEGORY_FORUMS"]}]', 1, 1, 0, 0),
	('f_defa000003', 'Updates', 'skip', '[{"field":"labels","op":"is","values":["CATEGORY_UPDATES"]}]', 1, 2, 0, 0),
	('f_defa000004', 'Channels', 'skip', '[{"field":"type","op":"is","values":["channel"]}]', 1, 3, 0, 0),
	('f_defa000005', 'Group messages not for me', 'skip',
		'[{"field":"type","op":"is","values":["group"]},{"field":"addressed","op":"is","values":["false"]}]', 1, 4, 0, 0),
	('f_defa000006', 'Archived conversations', 'skip', '[{"field":"archived","op":"is","values":["true"]}]', 1, 5, 0, 0);
`

// migrations are applied in order; step i brings a database to version
// i+1. Never edit a released step; append a new one.
var migrations = []string{
	// 1: attentions with their messages and the horizons of the agent's
	// closes, the review of each incoming message, the batch each agent
	// run decides, and the filter with its defaults.
	schema + defaults,
	// 2: fewer shipped rules. Spam and trash join the other labels Gmail
	// sorts out, and channels join group talk not for the user; a pair is
	// merged only while the user has edited neither rule of it.
	merge("f_defa000002", "f_defa000001", "Spam, promotions, social and forums",
		`[{"field":"labels","op":"is","values":["SPAM","TRASH","CATEGORY_PROMOTIONS","CATEGORY_SOCIAL","CATEGORY_FORUMS"]}]`) +
		merge("f_defa000004", "f_defa000005", "Group and channel talk not for me",
			`[{"field":"type","op":"is","values":["group","channel"]},{"field":"addressed","op":"is","values":["false"]}]`) +
		`UPDATE filters SET position = (SELECT COUNT(*) FROM filters f WHERE f.position < filters.position);`,
}

// merge is the SQL that turns the shipped filter keep into title with
// conditions and deletes the shipped filter drop, while the user has
// edited neither (updated_ts 0).
func merge(keep, drop, title, conditions string) string {
	untouched := func(id string) string {
		return `EXISTS (SELECT 1 FROM filters WHERE id = '` + id + `' AND updated_ts = 0)`
	}
	return `
UPDATE filters SET title = '` + title + `', conditions = '` + conditions + `'
	WHERE id = '` + keep + `' AND updated_ts = 0 AND ` + untouched(drop) + `;
DELETE FROM filters WHERE id = '` + drop + `' AND updated_ts = 0 AND EXISTS (SELECT 1 FROM filters WHERE id = '` + keep + `' AND title = '` + title + `');
`
}

// Store is the attention database: attentions, reviews and the filter.
type Store struct {
	db *sql.DB // reads; sh.Read
	sh *sqlindex.Shared
}

// Open opens (creating if needed) the store at path.
func Open(ctx context.Context, path string) (*Store, error) {
	return wrap(sqlindex.OpenShared(ctx, path, migrations))
}

// OpenFor opens the attention database from a connector's data dir.
func OpenFor(ctx context.Context, connectorDir string) (*Store, error) {
	return Open(ctx, sqlindex.IndexPath(sqlindex.DataDirOf(connectorDir), IndexFile))
}

func wrap(sh *sqlindex.Shared, err error) (*Store, error) {
	if err != nil {
		return nil, err
	}
	return &Store{db: sh.Read, sh: sh}, nil
}

// Close releases the store.
func (s *Store) Close() error { return s.sh.Close() }

// ChangeSeq grows with every change to attentions, reviews or filters.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) { return sqlindex.ChangeSeq(ctx, s.db) }

// txn is a write transaction of the store.
type txn struct {
	*sql.Tx
	bumped bool
}

// bump moves the change sequence on (see ChangeSeq), once per
// transaction: only one that changes something does, so clients that
// follow the store refetch only then.
func (t *txn) bump(ctx context.Context) error {
	if t.bumped {
		return nil
	}
	_, err := sqlindex.NextChangeSeq(ctx, t.Tx)
	t.bumped = err == nil
	return err
}

// changed bumps the change sequence when res changed rows.
func (t *txn) changed(ctx context.Context, res sql.Result) error {
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return t.bump(ctx)
}

// write runs fn in a write transaction.
func (s *Store) write(ctx context.Context, fn func(t *txn) error) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return fn(&txn{Tx: tx}) })
}

// Meta keys of the intake (see intake.go).
const (
	keySeq  = "intake:seq"  // the index seq the intake has read up to
	keyPass = "intake:pass" // when the last pass ran (ms)
	keyGaps = "intake:gaps" // outages, as JSON [[from, to], ...] (ms)
)

// meta reads a meta key as JSON into v; false when it is unset.
func meta(ctx context.Context, q sqlindex.RowQuerier, key string, v any) (bool, error) {
	raw, err := sqlindex.KV(ctx, q, "meta", key)
	if err != nil || raw == "" {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

// setMeta stores v as JSON under a meta key.
func setMeta(ctx context.Context, x sqlindex.Execer, key string, v any) error {
	return sqlindex.SetKV(ctx, x, "meta", key, sqlindex.JSON(v))
}

func now() int64 { return sqlindex.MS(clock.Now()) }
