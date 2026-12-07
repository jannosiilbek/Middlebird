package sqlindex

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestCursorRoundTrip(t *testing.T) {
	for _, c := range []Cursor{{}, {O: 20}, {S: 7}, {T: 1700000000000, K: "whatsapp:x"}, {S: 3, T: 5}} {
		got, err := DecodeCursor(c.Encode())
		if err != nil || got != c {
			t.Errorf("round trip %+v = %+v, %v", c, got, err)
		}
	}
	// Cursors handed out before the fields moved here still decode.
	if got, err := DecodeCursor("eyJ0IjoxLCJrIjoiYSJ9"); err != nil || got != (Cursor{T: 1, K: "a"}) {
		t.Errorf("old cursor = %+v, %v", got, err)
	}
	for _, bad := range []string{"!!", "bm90IGpzb24", Cursor{O: -1}.Encode()} {
		if _, err := DecodeCursor(bad); !errors.Is(err, ErrBadCursor) {
			t.Errorf("DecodeCursor(%q) err = %v", bad, err)
		}
	}
}

func TestLikeEscapeAndSourcePrefix(t *testing.T) {
	if got := LikeEscape(`a\b%c_d`); got != `a\\b\%c\_d` {
		t.Errorf("LikeEscape = %q", got)
	}
	var where []string
	var args []any
	SourcePrefix(&where, &args, "id", []string{`g\cal`})
	if len(where) != 1 || args[0] != `g\\cal:%` {
		t.Errorf("SourcePrefix = %v %v", where, args)
	}
}

func TestFTS(t *testing.T) {
	if got := FTSPhrases(`hello "wor"ld  x-y`); got != `"hello"* """wor""ld"* "x-y"*` {
		t.Errorf("FTSPhrases = %s", got)
	}
	if got := FTSPhrases("  "); got != "" {
		t.Errorf("FTSPhrases(blank) = %q", got)
	}
}

func TestClampLimit(t *testing.T) {
	for _, c := range [][4]int{{0, 20, 100, 20}, {-1, 20, 100, 20}, {5, 20, 100, 5}, {500, 20, 100, 100}} {
		if got := ClampLimit(c[0], c[1], c[2]); got != c[3] {
			t.Errorf("ClampLimit(%d, %d, %d) = %d", c[0], c[1], c[2], got)
		}
	}
}

func TestWriteTxAndCollect(t *testing.T) {
	ctx := context.Background()
	db, err := OpenMemory(ctx, MetaSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var mu sync.Mutex
	boom := errors.New("boom")
	err = WriteTx(ctx, db, &mu, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('a', '1')`); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WriteTx err = %v", err)
	}
	if err := WriteTx(ctx, db, &mu, func(tx *sql.Tx) error {
		for _, k := range []string{"b", "c"} {
			if _, err := NextChangeSeq(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, 'x')`, k); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	keys, err := QueryStrings(ctx, db, `SELECT key FROM meta ORDER BY key`)
	if err != nil || len(keys) != 3 || keys[0] != "b" || keys[2] != "change_seq" {
		t.Fatalf("keys = %v, %v (rolled back insert must be gone)", keys, err)
	}
	none, err := QueryStrings(ctx, db, `SELECT key FROM meta WHERE key = 'zzz'`)
	if err != nil || none != nil {
		t.Errorf("no rows = %#v, %v", none, err)
	}
	if _, err := QueryStrings(ctx, db, `SELECT nope FROM meta`); err == nil {
		t.Error("bad query: no error")
	}
}

func TestKV(t *testing.T) {
	ctx := context.Background()
	db, err := OpenMemory(ctx, KVSchema+`CREATE TABLE backfill (conversation_id TEXT PRIMARY KEY, complete INTEGER NOT NULL DEFAULT 0, fetched INTEGER NOT NULL DEFAULT 0);
		INSERT INTO backfill VALUES ('a', 0, 3), ('b', 1, 0), ('c', 0, 0);`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if v, err := KV(ctx, db, "kv", "x"); err != nil || v != "" {
		t.Fatalf("unset = %q, %v", v, err)
	}
	for _, v := range []string{"1", "2"} {
		if err := SetKV(ctx, db, "kv", "x", v); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := KV(ctx, db, "kv", "x"); err != nil || v != "2" {
		t.Fatalf("set = %q, %v", v, err)
	}
	if f, c, err := BackfillCounts(ctx, db); err != nil || f != 2 || c != 1 {
		t.Fatalf("BackfillCounts = %d, %d, %v", f, c, err)
	}
}

func TestFeedNeverSplitsASeq(t *testing.T) {
	ctx := context.Background()
	db, err := OpenMemory(ctx, `CREATE TABLE items (id TEXT, account_id TEXT, change_seq INTEGER, updated_ts INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Seqs 1, 2, 2, 2, 3: one write gave three rows seq 2.
	for i, seq := range []int{1, 2, 2, 2, 3} {
		if _, err := db.ExecContext(ctx, `INSERT INTO items VALUES (?, 'a', ?, 0)`, string(rune('a'+i)), seq); err != nil {
			t.Fatal(err)
		}
	}
	type item struct {
		id  string
		seq int64
	}
	f := Feed[item]{Table: "items", Alias: "i", Cols: "i.id, i.change_seq",
		Scan: func(s Scanner) (it item, err error) { err = s.Scan(&it.id, &it.seq); return },
		Seq:  func(it item) int64 { return it.seq }}
	for _, limit := range []int{1, 2, 3} {
		var got []string
		cursor := Cursor{}.Encode()
		for range 10 {
			items, next, more, err := f.Updates(ctx, db, UpdatesQuery{Cursor: cursor, Limit: limit})
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range items {
				got = append(got, it.id)
			}
			cursor = next
			if !more {
				break
			}
		}
		if strings.Join(got, "") != "abcde" {
			t.Errorf("limit %d: got %v, want every row once", limit, got)
		}
	}
}
