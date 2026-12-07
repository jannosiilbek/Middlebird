package sqlindex

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRemoveAndReadOnly(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "x.db")
	db, err := Open(ctx, p, KVSchema)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetKV(ctx, db, "kv", "a", "1"); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(p)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := KV(ctx, ro, "kv", "a"); err != nil || v != "1" {
		t.Fatalf("read-only KV = %q, %v", v, err)
	}
	if err := SetKV(ctx, ro, "kv", "a", "2"); err == nil {
		t.Error("write through the read-only handle succeeded")
	}
	_ = ro.Close()
	_ = db.Close()
	if err := Remove(p); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(p + s); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", p+s)
		}
	}
	if err := Remove(p); err != nil {
		t.Errorf("Remove of a missing file: %v", err)
	}
}

func TestStateDB(t *testing.T) {
	ctx := context.Background()
	db, err := OpenMemory(ctx, KVSchema+`
CREATE TABLE backfill (conversation_id TEXT PRIMARY KEY, complete INTEGER NOT NULL DEFAULT 0, fetched INTEGER NOT NULL DEFAULT 0);
CREATE TABLE message_index (native_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	s := StateDB{db}
	defer func() { _ = s.Close() }()
	type syncState struct{ N int }
	var v syncState
	if err := s.GetJSON(ctx, "sync", &v); err != nil || v.N != 0 {
		t.Fatalf("GetJSON unset = %+v, %v", v, err)
	}
	if err := s.SetJSON(ctx, "sync", syncState{N: 3}); err != nil {
		t.Fatal(err)
	}
	if err := s.GetJSON(ctx, "sync", &v); err != nil || v.N != 3 {
		t.Fatalf("GetJSON = %+v, %v", v, err)
	}
	if raw, _ := s.KV(ctx, "sync"); raw != `{"N":3}` {
		t.Errorf("stored %q", raw)
	}
	if _, ok, err := s.ConversationOf(ctx, "m"); ok || err != nil {
		t.Fatalf("ConversationOf missing = %v, %v", ok, err)
	}
	_ = s.IndexMessage(ctx, "m", "c1")
	_ = s.IndexMessageKeep(ctx, "m", "c2")
	if c, ok, _ := s.ConversationOf(ctx, "m"); !ok || c != "c1" {
		t.Errorf("after Keep: %q", c)
	}
	_ = s.IndexMessage(ctx, "m", "c3")
	if c, _, _ := s.ConversationOf(ctx, "m"); c != "c3" {
		t.Errorf("after IndexMessage: %q", c)
	}
	if _, err := s.ExecContext(ctx, `INSERT INTO backfill VALUES ('a', 1, 5), ('b', 0, 2), ('c', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if f, c, err := s.BackfillCounts(ctx); f != 2 || c != 1 || err != nil {
		t.Errorf("BackfillCounts = %d, %d, %v", f, c, err)
	}
}

func TestWriteTxAndCollectAll(t *testing.T) {
	ctx := context.Background()
	d, err := OpenMemory(ctx, KVSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	var mu sync.Mutex
	if err := WriteTx(ctx, d, &mu, func(tx *sql.Tx) error { return SetKV(ctx, tx, "kv", "a", "1") }); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	if err := WriteTx(ctx, d, &mu, func(tx *sql.Tx) error { _ = SetKV(ctx, tx, "kv", "b", "1"); return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	rows, err := d.QueryContext(ctx, `SELECT key FROM kv WHERE key = 'b'`)
	got, err := CollectAll(rows, err, func(r Scanner) (string, error) {
		var s string
		return s, r.Scan(&s)
	})
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("CollectAll = %#v, %v (rolled-back write must be gone)", got, err)
	}
}

func TestShared(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "i.db")
	migs := []string{`CREATE TABLE t (v INTEGER)`}
	a, err := OpenShared(ctx, p, migs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenShared(ctx, p, migs)
	if err != nil {
		t.Fatal(err)
	}
	if a.Write != b.Write || a.Mu != b.Mu {
		t.Fatal("two opens of one path do not share the handle")
	}
	var wg sync.WaitGroup
	for i := range 10 {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Go(func() {
			if err := s.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO t VALUES (?)`, i)
				return err
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var n int
	if err := b.Read.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 10 {
		t.Fatalf("rows = %d, %v", n, err)
	}
	if _, err := a.Read.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err == nil {
		t.Error("write through the read pool succeeded")
	}
	_ = a.Close()
	if err := b.Read.PingContext(ctx); err != nil {
		t.Fatalf("handle closed while still in use: %v", err)
	}
	_ = b.Close()
	// Reopening applies new steps; a newer file is refused.
	c, err := OpenShared(ctx, p, append(migs, `CREATE TABLE u (v INTEGER)`))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := KV(ctx, c.Read, "meta", "schema_version"); v != "2" {
		t.Errorf("schema_version = %q", v)
	}
	// The step was applied to a copy-first file: the copy has the rows and
	// not the new table; creating the file took no copy.
	snap, err := Open(ctx, p+".pre-v2", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil || n != 10 {
		t.Errorf("snapshot rows = %d, %v", n, err)
	}
	if _, err := snap.ExecContext(ctx, `SELECT * FROM u`); err == nil {
		t.Error("snapshot has the new step's table")
	}
	_ = snap.Close()
	if _, err := os.Stat(p + ".pre-v1"); err == nil {
		t.Error("a new file was snapshotted")
	}
	_ = c.Close()
	if _, err := OpenShared(ctx, p, migs); err == nil {
		t.Error("a database newer than the migrations was opened")
	}
	m, err := OpenSharedMemory(ctx, migs)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
}
