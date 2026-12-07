package messenger

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

// state is Messenger-specific persistent state in messenger.db: what kind of
// thread each conversation is (encrypted or not), the mapping from old
// Facebook thread keys to encrypted ones, group membership, per-conversation
// backfill progress, and which conversation each message belongs to (edits
// arrive without it).
type state struct{ sqlindex.StateDB }

const stateSchema = sqlindex.KVSchema + `
CREATE TABLE IF NOT EXISTS threads (
	conversation_id TEXT PRIMARY KEY,
	thread_type INTEGER NOT NULL DEFAULT 0,
	e2ee INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS hybrid_threads (
	fb_key INTEGER PRIMARY KEY,
	jid_key INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS members (
	conversation_id TEXT NOT NULL,
	person_id TEXT NOT NULL,
	is_admin INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (conversation_id, person_id)
);
CREATE TABLE IF NOT EXISTS backfill (
	conversation_id TEXT PRIMARY KEY,
	oldest_ts INTEGER NOT NULL DEFAULT 0,
	oldest_id TEXT NOT NULL DEFAULT '',
	complete INTEGER NOT NULL DEFAULT 0,
	fetched INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS open_backfill (
	conversation_id TEXT PRIMARY KEY,
	oldest_ts INTEGER NOT NULL DEFAULT 0,
	oldest_id TEXT NOT NULL DEFAULT '',
	complete INTEGER NOT NULL DEFAULT 0,
	fetched INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS message_index (
	native_id TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL
);
`

func openState(ctx context.Context, path string) (*state, error) {
	db, err := sqlindex.OpenState(ctx, path, stateSchema, "messenger")
	if err != nil {
		return nil, err
	}
	return &state{db}, nil
}

// threadInfo is what Middlebird knows about a conversation's thread.
type threadInfo struct {
	Type int64 // table.ThreadType
	E2EE bool
}

func (s *state) setThread(ctx context.Context, convID string, t threadInfo) error {
	_, err := s.ExecContext(ctx, `INSERT INTO threads (conversation_id, thread_type, e2ee) VALUES (?, ?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET thread_type = excluded.thread_type, e2ee = excluded.e2ee`, convID, t.Type, sqlindex.B2I(t.E2EE))
	return err
}

// markE2EE records that a conversation is end-to-end encrypted without
// overwriting a known thread type.
func (s *state) markE2EE(ctx context.Context, convID string, threadType int64) error {
	_, err := s.ExecContext(ctx, `INSERT INTO threads (conversation_id, thread_type, e2ee) VALUES (?, ?, 1)
		ON CONFLICT (conversation_id) DO UPDATE SET e2ee = 1, thread_type = CASE WHEN thread_type = 0 THEN excluded.thread_type ELSE thread_type END`, convID, threadType)
	return err
}

func (s *state) thread(ctx context.Context, convID string) (threadInfo, bool, error) {
	var t threadInfo
	var e2ee int
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT thread_type, e2ee FROM threads WHERE conversation_id = ?`, convID).Scan(&t.Type, &e2ee))
	t.E2EE = e2ee == 1
	return t, ok, err
}

func (s *state) setHybrid(ctx context.Context, fbKey, jidKey int64) error {
	_, err := s.ExecContext(ctx, `INSERT OR REPLACE INTO hybrid_threads (fb_key, jid_key) VALUES (?, ?)`, fbKey, jidKey)
	return err
}

// mapKey returns the encrypted thread key a Facebook thread key was moved
// to, or the key itself.
func (s *state) mapKey(ctx context.Context, fbKey int64) int64 {
	var jid int64
	if err := s.QueryRowContext(ctx, `SELECT jid_key FROM hybrid_threads WHERE fb_key = ?`, fbKey).Scan(&jid); err == nil && jid != 0 {
		return jid
	}
	return fbKey
}

// openKey returns the unencrypted thread an encrypted chat was before
// Messenger encrypted it, or 0: for a one-to-one chat the thread with the
// same key (the partner's ID), for a group the thread mapped to it.
func (s *state) openKey(ctx context.Context, jidKey int64, t threadInfo) (int64, error) {
	if table.ThreadType(t.Type) != table.ENCRYPTED_OVER_WA_GROUP {
		return jidKey, nil
	}
	var fb int64
	err := s.QueryRowContext(ctx, `SELECT fb_key FROM hybrid_threads WHERE jid_key = ? AND fb_key != jid_key ORDER BY fb_key LIMIT 1`, jidKey).Scan(&fb)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return fb, err
}

func (s *state) addMember(ctx context.Context, convID, personID string, admin bool) error {
	_, err := s.ExecContext(ctx, `INSERT INTO members (conversation_id, person_id, is_admin) VALUES (?, ?, ?)
		ON CONFLICT DO UPDATE SET is_admin = excluded.is_admin`, convID, personID, sqlindex.B2I(admin))
	return err
}

func (s *state) removeMember(ctx context.Context, convID, personID string) error {
	_, err := s.ExecContext(ctx, `DELETE FROM members WHERE conversation_id = ? AND person_id = ?`, convID, personID)
	return err
}

type member struct {
	PersonID string
	Admin    bool
}

func (s *state) members(ctx context.Context, convID string) ([]member, error) {
	rows, err := s.QueryContext(ctx, `SELECT person_id, is_admin FROM members WHERE conversation_id = ? ORDER BY person_id`, convID)
	return sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (member, error) {
		var m member
		var admin int
		err := r.Scan(&m.PersonID, &admin)
		m.Admin = admin == 1
		return m, err
	})
}

// backfillState is how far back a conversation's history has been fetched.
// For unencrypted threads OldestID is the oldest fetched message ID; for
// encrypted ones OldestTS is the archive cursor. The unencrypted thread an
// encrypted chat was before keeps its progress in open_backfill, under the
// encrypted chat's conversation ID.
type backfillState struct {
	OldestTS int64
	OldestID string
	Complete bool
	Fetched  int
}

// Progress tables: backfill for each conversation's own thread,
// open_backfill for the thread an encrypted chat was before.
const (
	ownThread  = "backfill"
	openThread = "open_backfill"
)

func (s *state) backfill(ctx context.Context, convID string) (backfillState, error) {
	return s.progress(ctx, ownThread, convID)
}

func (s *state) setBackfill(ctx context.Context, convID string, b backfillState) error {
	return s.setProgress(ctx, ownThread, convID, b)
}

func (s *state) progress(ctx context.Context, table, convID string) (backfillState, error) {
	var b backfillState
	var complete int
	err := s.QueryRowContext(ctx, `SELECT oldest_ts, oldest_id, complete, fetched FROM `+table+` WHERE conversation_id = ?`, convID). // #nosec G202 -- table is a constant
																		Scan(&b.OldestTS, &b.OldestID, &complete, &b.Fetched)
	if ok, err := sqlindex.Found(err); !ok {
		return b, err
	}
	b.Complete = complete == 1
	return b, nil
}

func (s *state) setProgress(ctx context.Context, table, convID string, b backfillState) error {
	_, err := s.ExecContext(ctx, `INSERT INTO `+table+` (conversation_id, oldest_ts, oldest_id, complete, fetched) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET oldest_ts = excluded.oldest_ts, oldest_id = excluded.oldest_id,
			complete = excluded.complete, fetched = excluded.fetched`, convID, b.OldestTS, b.OldestID, sqlindex.B2I(b.Complete), b.Fetched) // #nosec G202 -- table is a constant
	return err
}
