package sqlindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Shared is a store's use of a SQLite file that several stores in this
// process open at once (connectors sharing a domain index): the file is
// opened once, with a single write connection (SQLite has one writer
// anyway) behind one mutex and a small read pool, so reads don't wait for
// writes. The file closes when the last Shared on it is closed.
type Shared struct {
	// Read is the read pool; writes through it fail.
	Read *sql.DB
	// Write is the single write connection; use it through Tx.
	Write *sql.DB
	// Mu serialises Write's transactions within the process.
	Mu *sync.Mutex
	// Committed is a coalescing wake-up for domain consumers sharing this file.
	Committed chan struct{}

	close func() error
}

// OpenShared opens (creating if needed, owner-only) the SQLite file at
// path, sharing it with every other Shared on that path in this process.
// The first opener brings the file to the latest of migrations (see
// Migrate); later openers get the file as it is.
func OpenShared(ctx context.Context, path string, migrations []string) (*Shared, error) {
	h, err := openHandle(ctx, path, migrations)
	if err != nil {
		return nil, err
	}
	return &Shared{Read: h.rdb, Write: h.wdb, Mu: &h.mu, Committed: h.committed, close: h.close}, nil
}

// OpenSharedMemory opens a throwaway in-memory database with migrations
// applied, for tests: Read and Write are the same single connection.
func OpenSharedMemory(ctx context.Context, migrations []string) (*Shared, error) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := Migrate(ctx, db, migrations); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Shared{Read: db, Write: db, Mu: &sync.Mutex{}, Committed: make(chan struct{}, 1), close: db.Close}, nil
}

// Tx runs fn in a write transaction (see WriteTx).
func (s *Shared) Tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return WriteTx(ctx, s.Write, s.Mu, fn)
}

// Close releases this use of the file; call it once.
func (s *Shared) Close() error { return s.close() }

// cachePragma gives each connection a 32 MB page cache (SQLite's default
// is 2 MB), so the indexes reads seek stay in memory.
const cachePragma = "_pragma=cache_size(-32768)"

// handle is one open database file, shared by every Shared on that path.
type handle struct {
	path      string
	wdb, rdb  *sql.DB
	mu        sync.Mutex
	refs      int
	committed chan struct{}
}

var (
	handlesMu sync.Mutex
	handles   = map[string]*handle{}
)

func openHandle(ctx context.Context, path string, migrations []string) (*handle, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	handlesMu.Lock()
	defer handlesMu.Unlock()
	if h := handles[abs]; h != nil {
		h.refs++
		return h, nil
	}
	if err := Create(abs); err != nil {
		return nil, err
	}
	wdb, err := sql.Open("sqlite", FileDSN(abs, 5*time.Second, "_txlock=immediate", cachePragma))
	if err != nil {
		return nil, err
	}
	wdb.SetMaxOpenConns(1)
	if err := Migrate(ctx, wdb, migrations); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("init schema of %s: %w", abs, err)
	}
	// Planner statistics for what has none or changed a lot, sampled so
	// it stays quick on a big file (SQLite's advice for long-lived
	// connections); close refreshes them.
	if _, err := wdb.ExecContext(ctx, `PRAGMA analysis_limit = 1000; PRAGMA optimize = 0x10002`); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("optimize %s: %w", abs, err)
	}
	rdb, err := sql.Open("sqlite", FileDSN(abs, 5*time.Second, "_pragma=query_only(1)", cachePragma))
	if err != nil {
		_ = wdb.Close()
		return nil, err
	}
	rdb.SetMaxOpenConns(4)
	h := &handle{path: abs, wdb: wdb, rdb: rdb, refs: 1, committed: make(chan struct{}, 1)}
	handles[abs] = h
	return h, nil
}

func (h *handle) close() error {
	handlesMu.Lock()
	defer handlesMu.Unlock()
	h.refs--
	if h.refs > 0 {
		return nil
	}
	delete(handles, h.path)
	_, err := h.wdb.ExecContext(context.Background(), `PRAGMA optimize`)
	return errors.Join(err, h.rdb.Close(), h.wdb.Close())
}

// Migrate brings db to the latest schema version: migrations are applied
// in order, each in its own transaction, and step i (from 0) brings a
// database to version i+1, recorded as schema_version in MetaSchema's meta
// table. Never edit a released step; append a new one. A database newer
// than len(migrations) is refused. Before applying steps to a file that
// already has a schema, it snapshots the file to <file>.pre-v<N> (see
// snapshot).
func Migrate(ctx context.Context, db *sql.DB, migrations []string) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return err
	}
	var cur int
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		if cur, err = strconv.Atoi(v); err != nil {
			return fmt.Errorf("bad schema_version %q", v)
		}
	}
	if cur > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this Middlebird build (%d); upgrade Middlebird", cur, len(migrations))
	}
	if cur > 0 && cur < len(migrations) {
		if err := snapshot(ctx, db, len(migrations)); err != nil {
			return fmt.Errorf("back up before schema step %d: %w", cur+1, err)
		}
	}
	for i := cur; i < len(migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("schema step %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('schema_version', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, strconv.Itoa(i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// snapshot writes a consistent copy of db's file to <file>.pre-v<version>,
// the way back if a schema step goes wrong: stop Middlebird and put the copy in
// place of the file (removing its -wal and -shm). An existing snapshot for
// that version is kept; in-memory databases have none.
func snapshot(ctx context.Context, db *sql.DB, version int) error {
	var seq int
	var name, file string
	if err := db.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &file); err != nil || file == "" {
		return err
	}
	to := fmt.Sprintf("%s.pre-v%d", file, version)
	if _, err := os.Stat(to); err == nil {
		return nil
	}
	_, err := db.ExecContext(ctx, `VACUUM INTO ?`, to)
	return err
}
