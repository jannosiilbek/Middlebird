package sqlindex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Remove deletes the SQLite file at path with its -wal and -shm files;
// missing files are not an error.
func Remove(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// OpenReadOnly opens the existing SQLite file at path for reading while
// another connection or process writes it: read-only mode, query_only, and
// waiting up to 5 s for locks. It does not check that the file exists;
// sql.Open is lazy, so a missing file fails at the first query.
func OpenReadOnly(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
}

// CollectAll is Collect with an empty, non-nil slice for no rows, for
// tool outputs whose arrays must not be null.
func CollectAll[T any](rows *sql.Rows, err error, scan func(r Scanner) (T, error)) ([]T, error) {
	out, err := Collect(rows, err, scan)
	if err == nil && out == nil {
		out = []T{}
	}
	return out, err
}

// GetJSON unmarshals the JSON value of key in a key-value table (see KV)
// into v; an unset key leaves v unchanged.
func GetJSON(ctx context.Context, q RowQuerier, table, key string, v any) error {
	s, err := KV(ctx, q, table, key)
	if err != nil || s == "" {
		return err
	}
	return json.Unmarshal([]byte(s), v)
}

// SetJSON stores v as JSON under key in a key-value table (see KV).
func SetJSON(ctx context.Context, x Execer, table, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return SetKV(ctx, x, table, key, string(b))
}

// StateDB is the base of a connector's state file (telegram.db,
// messenger.db, linkedin.db): KVSchema's kv table, a backfill table (see
// BackfillCounts) and, for some, a message_index table (native_id
// PRIMARY KEY, conversation_id) mapping message IDs to their
// conversation.
type StateDB struct{ *sql.DB }

// OpenState opens (creating if needed) the connector state database at
// path with schema; name labels the error, e.g. "telegram".
func OpenState(ctx context.Context, path, schema, name string) (StateDB, error) {
	db, err := Open(ctx, path, schema)
	if err != nil {
		return StateDB{}, fmt.Errorf("init %s state: %w", name, err)
	}
	return StateDB{DB: db}, nil
}

// KV returns the value of key in the kv table, or "" if unset.
func (s StateDB) KV(ctx context.Context, key string) (string, error) {
	return KV(ctx, s.DB, "kv", key)
}

// SetKV sets key to value in the kv table.
func (s StateDB) SetKV(ctx context.Context, key, value string) error {
	return SetKV(ctx, s.DB, "kv", key, value)
}

// GetJSON unmarshals key's value in the kv table into v (see GetJSON).
func (s StateDB) GetJSON(ctx context.Context, key string, v any) error {
	return GetJSON(ctx, s.DB, "kv", key, v)
}

// SetJSON stores v as JSON under key in the kv table.
func (s StateDB) SetJSON(ctx context.Context, key string, v any) error {
	return SetJSON(ctx, s.DB, "kv", key, v)
}

// BackfillCounts reports how many conversations have had recent history
// fetched and how many have their full history (see BackfillCounts).
func (s StateDB) BackfillCounts(ctx context.Context) (fetched, complete int, err error) {
	return BackfillCounts(ctx, s.DB)
}

// IndexMessage records that message nativeID (an integer or string ID)
// belongs to conversation convID, replacing an earlier mapping.
func (s StateDB) IndexMessage(ctx context.Context, nativeID any, convID string) error {
	_, err := s.ExecContext(ctx, `INSERT OR REPLACE INTO message_index (native_id, conversation_id) VALUES (?, ?)`, nativeID, convID)
	return err
}

// IndexMessageKeep is IndexMessage that keeps an existing mapping.
func (s StateDB) IndexMessageKeep(ctx context.Context, nativeID any, convID string) error {
	_, err := s.ExecContext(ctx, `INSERT OR IGNORE INTO message_index (native_id, conversation_id) VALUES (?, ?)`, nativeID, convID)
	return err
}

// ConversationOf returns the conversation recorded for message nativeID,
// and false if there is none.
func (s StateDB) ConversationOf(ctx context.Context, nativeID any) (string, bool, error) {
	var conv string
	err := s.QueryRowContext(ctx, `SELECT conversation_id FROM message_index WHERE native_id = ?`, nativeID).Scan(&conv)
	ok, err := Found(err)
	return conv, ok, err
}
