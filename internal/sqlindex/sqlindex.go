// Package sqlindex holds what every Middlebird domain index (the messaging
// index, email, todo, calendar) and connector state file shares: opening a
// SQLite file that several connectors write at once, serialised write
// transactions, times as milliseconds, a change sequence for get_updates
// feeds, row scanning, opaque paging cursors, LIKE patterns and FTS5
// queries from plain words.
package sqlindex

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "modernc.org/sqlite" // pure-Go SQLite driver ("sqlite")

	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// ErrBadCursor is returned for a cursor that was not produced by a store.
var ErrBadCursor = errors.New("invalid cursor")

// Found turns the error of a single-row Scan into whether the row was
// there: no row is (false, nil), not an error.
func Found(err error) (bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// IndexDir is the directory of the domain indexes under the data dir.
const IndexDir = "index"

// IndexPath is the domain index file of the Middlebird data dir dataDir.
func IndexPath(dataDir, file string) string { return filepath.Join(dataDir, IndexDir, file) }

// DataDirOf returns Middlebird's data dir from a connector's data dir
// (<data dir>/connectors/<id>).
func DataDirOf(connectorDir string) string {
	return filepath.Dir(filepath.Dir(filepath.Clean(connectorDir)))
}

// Open opens (creating if needed) the SQLite file at path with owner-only
// permissions and applies schema. Several connectors open the file at once:
// immediate transactions take the write lock up front, so they wait
// (busy_timeout) instead of failing on upgrade.
func Open(ctx context.Context, path, schema string) (*sql.DB, error) {
	if err := Create(path); err != nil {
		return nil, err
	}
	return OpenDSN(ctx, FileDSN(path, 10*time.Second, "_txlock=immediate"), schema)
}

// Create creates the file at path, and its directory, with owner-only
// permissions if it does not exist yet.
func Create(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- path is under the data dir
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return f.Close()
}

// FileDSN is the DSN of the SQLite file at path in WAL mode with
// synchronous NORMAL, waiting up to busy for another connection's lock,
// with extra query parameters (e.g. "_txlock=immediate"). fullfsync makes
// SQLite's syncs (in WAL mode with NORMAL: the checkpoints) use F_FULLFSYNC
// on macOS, where a plain fsync leaves the data in the drive's cache and a
// crash or power loss mid-checkpoint can corrupt the file; elsewhere it is
// a no-op.
func FileDSN(path string, busy time.Duration, extra ...string) string {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(%d)&_pragma=synchronous(NORMAL)&_pragma=fullfsync(1)&_pragma=checkpoint_fullfsync(1)", path, busy.Milliseconds())
	for _, e := range extra {
		dsn += "&" + e
	}
	return dsn
}

// OpenMemory opens a throwaway in-memory database, for tests.
func OpenMemory(ctx context.Context, schema string) (*sql.DB, error) {
	return OpenDSN(ctx, "file::memory:", schema)
}

// OpenDSN opens a database by DSN and applies schema.
func OpenDSN(ctx context.Context, dsn, schema string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return db, nil
}

// MS is t in Unix milliseconds, 0 for the zero time.
func MS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// FromMS is MS reversed, in UTC.
func FromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

// NewID is a new row ID: prefix followed by n random bytes in hex.
func NewID(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// B2I is a bool as 0 or 1.
func B2I(b bool) int {
	if b {
		return 1
	}
	return 0
}

// JSON is v as JSON text, for a TEXT column; values that cannot be
// marshalled are stored as "".
func JSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// MetaSchema is the key-value table NextChangeSeq needs.
const MetaSchema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// KVSchema is the key-value table of a connector's state file.
const KVSchema = `
CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// Execer runs statements: a *sql.DB or a *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// RowQuerier runs single-row queries: a *sql.DB or a *sql.Tx.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// KV returns the value of key in a key-value table (key, value), such as
// MetaSchema's meta or KVSchema's kv, or "" if unset.
func KV(ctx context.Context, q RowQuerier, table, key string) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM `+table+` WHERE key = ?`, key).Scan(&v) // #nosec G202 -- table is a constant
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetKV sets key to value in a key-value table (see KV).
func SetKV(ctx context.Context, x Execer, table, key, value string) error {
	_, err := x.ExecContext(ctx, `INSERT INTO `+table+` (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value) // #nosec G202 -- table is a constant
	return err
}

// BackfillCounts reads a connector's backfill table (one row per
// conversation with fetched and complete columns): how many conversations
// have had recent history fetched and how many have their full history.
func BackfillCounts(ctx context.Context, q RowQuerier) (fetched, complete int, err error) {
	err = q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(complete), 0) FROM backfill WHERE fetched > 0 OR complete = 1`).Scan(&fetched, &complete)
	return fetched, complete, err
}

// NextChangeSeq returns the next value of the store's change sequence.
func NextChangeSeq(ctx context.Context, tx *sql.Tx) (int64, error) {
	return NextSeq(ctx, tx, "change_seq")
}

// NextSeq increments the counter key in the meta table and returns its new
// value.
func NextSeq(ctx context.Context, tx *sql.Tx, key string) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx, `INSERT INTO meta (key, value) VALUES (?, '1')
		ON CONFLICT (key) DO UPDATE SET value = CAST(value AS INTEGER) + 1 RETURNING CAST(value AS INTEGER)`, key).Scan(&n)
	return n, err
}

// ChangeSeq returns the store's change sequence (see NextChangeSeq): it
// grows with every change, so a reader can tell whether anything changed.
func ChangeSeq(ctx context.Context, q RowQuerier) (int64, error) {
	v, err := KV(ctx, q, "meta", "change_seq")
	if err != nil || v == "" {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// Querier runs queries: a *sql.DB or a *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Scanner is a row: *sql.Row or *sql.Rows.
type Scanner interface{ Scan(dest ...any) error }

// WriteTx runs fn in a transaction on db while holding mu, committing when
// fn returns nil and rolling back otherwise. mu serialises the writes of
// the callers sharing it (one store, or every Shared on a file); writers
// on other handles or in other processes are serialised by SQLite's write
// lock, which immediate transactions (see Open) take at the start, so
// change sequences still commit in increasing order.
func WriteTx(ctx context.Context, db *sql.DB, mu *sync.Mutex, fn func(tx *sql.Tx) error) error {
	mu.Lock()
	defer mu.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Each calls fn for every row of a query's result (rows, err as the query
// returned them) and closes the rows. It returns the query's, fn's or the
// iteration's error.
func Each(rows *sql.Rows, err error, fn func(r *sql.Rows) error) error {
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Collect scans every row of a query's result (rows, err as the query
// returned them) with scan. It returns nil for no rows.
func Collect[T any](rows *sql.Rows, err error, scan func(r Scanner) (T, error)) ([]T, error) {
	var out []T
	err = Each(rows, err, func(r *sql.Rows) error {
		v, err := scan(r)
		if err == nil {
			out = append(out, v)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PrefixCols qualifies every column of the comma-separated list cols with
// prefix (e.g. "t.").
func PrefixCols(prefix, cols string) string {
	cs := strings.Split(cols, ",")
	for i, c := range cs {
		cs[i] = prefix + strings.TrimSpace(c)
	}
	return strings.Join(cs, ", ")
}

// QueryStrings returns the first column of every row.
func QueryStrings(ctx context.Context, q Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	return Collect(rows, err, func(r Scanner) (string, error) {
		var v string
		err := r.Scan(&v)
		return v, err
	})
}

// Reorder numbers the rows of an ordered list 0..n-1 by position, then
// created_ts: the rows of table (a constant) that where selects (a
// constant condition, with args). With id, that row moves to index to
// (clamped), shifting the others; "" only closes the gaps, as after a
// delete. The rows need id, position and created_ts columns.
func Reorder(ctx context.Context, tx *sql.Tx, table, where string, args []any, id string, to int) error {
	q, qargs := `SELECT id FROM `+table+` WHERE `+where, args // #nosec G202 -- constant table and condition
	if id != "" {
		q, qargs = q+` AND id != ?`, append(slices.Clone(args), id)
	}
	ids, err := QueryStrings(ctx, tx, q+` ORDER BY position, created_ts`, qargs...)
	if err != nil {
		return err
	}
	if id != "" {
		ids = slices.Insert(ids, max(0, min(to, len(ids))), id)
	}
	for i, x := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET position = ? WHERE id = ? AND position != ?`, i, x, i); err != nil { // #nosec G202 -- constant table
			return err
		}
	}
	return nil
}

// ClampLimit is a caller's page size n: def when n is not positive, at
// most maxN.
func ClampLimit(n, def, maxN int) int {
	if n <= 0 {
		return def
	}
	return min(n, maxN)
}

// Cursor is a page position: an offset into a relevance-ordered listing
// (O), the last item of a time-ordered listing (T and K), or a change
// sequence (S). The JSON names are part of every cursor ever handed out.
type Cursor struct {
	T int64  `json:"t,omitempty"` // last item time, or inclusive since cutoff when H is set (Unix ms)
	K string `json:"k,omitempty"` // tie-breaker key of the last item
	S int64  `json:"s,omitempty"` // sequence of the last item
	O int    `json:"o,omitempty"` // offset
	H int64  `json:"h,omitempty"` // inbox change sequence at the start of a since backfill
}

// Encode renders the cursor for a caller.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads a cursor; "" is the start.
func DecodeCursor(s string) (Cursor, error) {
	var c Cursor
	if s == "" {
		return c, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &c) != nil || c.O < 0 || c.S < 0 || c.H < 0 {
		return c, ErrBadCursor
	}
	return c, nil
}

// Args is vals as query arguments.
func Args[T any](vals []T) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}

// Placeholders is n comma-separated question marks.
func Placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// In appends "col IN (...)" for vals to where and args; nothing for none.
func In(where *[]string, args *[]any, col string, vals []string) {
	if len(vals) == 0 {
		return
	}
	*where = append(*where, col+` IN (`+Placeholders(len(vals))+`)`)
	for _, v := range vals {
		*args = append(*args, v)
	}
}

// TimeCond appends cond (with one ? for t, in MS) to where and args; nothing
// for the zero time.
func TimeCond(where *[]string, args *[]any, cond string, t time.Time) {
	if t.IsZero() {
		return
	}
	*where = append(*where, cond)
	*args = append(*args, MS(t))
}

// SourcePrefix appends a condition that col (an account ID or anything
// starting with one) belongs to one of sources.
func SourcePrefix(where *[]string, args *[]any, col string, sources []string) {
	if len(sources) == 0 {
		return
	}
	var ors []string
	for _, src := range sources {
		ors = append(ors, col+" LIKE ? ESCAPE '\\'")
		*args = append(*args, LikeEscape(src)+":%")
	}
	*where = append(*where, "("+strings.Join(ors, " OR ")+")")
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// LikeEscape escapes s for a LIKE pattern with ESCAPE '\'.
func LikeEscape(s string) string {
	return likeEscaper.Replace(s)
}

// FTSPhrases turns whitespace-separated words into an FTS5 query where each
// word, punctuation included, is a quoted prefix term that must match, so
// FTS syntax characters are taken literally.
func FTSPhrases(text string) string {
	var terms []string
	for _, w := range strings.Fields(text) {
		terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
	}
	return strings.Join(terms, " ")
}

// FTSQuery turns words into an FTS5 query where each word is a quoted
// prefix term that must match.
func FTSQuery(text string) string {
	var terms []string
	for _, w := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '\''
	}) {
		w = strings.Trim(w, "-'")
		if w != "" {
			terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
		}
	}
	return strings.Join(terms, " ")
}

// AccountsSchema is the accounts table of a unified domain index (todo,
// calendar): one row per sources.Account.
const AccountsSchema = `
CREATE TABLE IF NOT EXISTS accounts (
	id     TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	alias  TEXT NOT NULL,
	name   TEXT NOT NULL DEFAULT ''
);
`

// PutAccount records an account in AccountsSchema's table.
func PutAccount(ctx context.Context, tx *sql.Tx, a sources.Account) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO accounts (id, source, alias, name) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name`, a.ID, a.Source, a.Alias, a.Name)
	return err
}

// Accounts returns every account in AccountsSchema's table, by ID.
func Accounts(ctx context.Context, q Querier) ([]sources.Account, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, source, alias, name FROM accounts ORDER BY id`)
	return Collect(rows, err, func(r Scanner) (sources.Account, error) {
		var a sources.Account
		err := r.Scan(&a.ID, &a.Source, &a.Alias, &a.Name)
		return a, err
	})
}

// UpdatesQuery selects changes from a Feed.
type UpdatesQuery struct {
	// Cursor from a previous call. When empty, Since selects the start
	// point; when both are empty, the result is empty and the cursor marks
	// "now".
	Cursor string
	Since  time.Time
	// Sources and AccountIDs narrow the changes; empty means all.
	Sources    []string
	AccountIDs []string
	Limit      int
}

// Feed is the change feed of a unified domain index's item table, whose
// rows carry account_id, change_seq and updated_ts columns.
type Feed[T any] struct {
	Table, Alias string                   // e.g. "tasks", "t"
	Cols         string                   // the columns Scan reads, qualified with Alias
	Scan         func(Scanner) (T, error) // reads one row
	Seq          func(T) int64            // an item's change sequence
}

// Updates returns the items changed after the cursor, oldest change first,
// with the cursor for next time and whether more are waiting.
func (f Feed[T]) Updates(ctx context.Context, db *sql.DB, q UpdatesQuery) ([]T, string, bool, error) {
	cur, err := DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", false, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	maxSeq := func() (int64, error) {
		var n int64
		err := db.QueryRowContext(ctx, `SELECT coalesce(max(change_seq), 0) FROM `+f.Table).Scan(&n) // #nosec G202 -- the table is a constant
		return n, err
	}
	if q.Cursor == "" && q.Since.IsZero() {
		n, err := maxSeq()
		if err != nil {
			return nil, "", false, err
		}
		return []T{}, Cursor{S: n}.Encode(), false, nil
	}
	a := f.Alias + "."
	where := []string{a + "change_seq > ?"}
	args := []any{cur.S}
	if q.Cursor == "" {
		where = []string{a + "updated_ts >= ?"}
		args = []any{MS(q.Since)}
	}
	In(&where, &args, a+"account_id", q.AccountIDs)
	SourcePrefix(&where, &args, a+"account_id", q.Sources)
	query := `SELECT ` + f.Cols + ` FROM ` + f.Table + ` ` + f.Alias + ` WHERE ` + strings.Join(where, " AND ") // #nosec G202 -- constant fragments
	rows, err := db.QueryContext(ctx, query+` ORDER BY `+a+`change_seq LIMIT ?`, append(args, limit+1)...)
	items, err := CollectAll(rows, err, f.Scan)
	if err != nil {
		return nil, "", false, err
	}
	more := len(items) > limit
	if more {
		// One write can give many rows the same change_seq, and the cursor
		// is a change_seq, so a page must never end inside such a group:
		// drop the cut group, or, when it fills the whole page, return all
		// of it.
		cut := f.Seq(items[limit])
		n := limit
		for n > 0 && f.Seq(items[n-1]) == cut {
			n--
		}
		if n > 0 {
			items = items[:n]
		} else {
			rows, err := db.QueryContext(ctx, query+` AND `+a+`change_seq = ?`, append(args, cut)...)
			if items, err = CollectAll(rows, err, f.Scan); err != nil {
				return nil, "", false, err
			}
		}
	}
	next := cur.S
	if len(items) > 0 {
		next = f.Seq(items[len(items)-1])
	} else if q.Cursor == "" {
		if next, err = maxSeq(); err != nil {
			return nil, "", false, err
		}
	}
	return items, Cursor{S: next}.Encode(), more, nil
}
