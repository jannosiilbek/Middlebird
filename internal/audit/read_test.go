package audit

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	// Long errors make entries span read chunks.
	for i := range 300 {
		run := ""
		if i%3 == 0 {
			run = "run_a"
		}
		if err := l.Log(Entry{Time: t0.Add(time.Duration(i) * time.Second), Client: "c", Method: "m", Tool: fmt.Sprint("t", i), Outcome: OutcomeOK, Run: run, Error: strings.Repeat("x", 400)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	var all []Entry
	cursor := ""
	for {
		es, next, err := Read(dir, Query{Run: "run_a", Limit: 7, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, es...)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(all) != 100 {
		t.Fatalf("read %d entries, want 100", len(all))
	}
	for i, e := range all {
		if want := fmt.Sprint("t", 297-3*i); e.Tool != want {
			t.Fatalf("entry %d = %s, want %s", i, e.Tool, want)
		}
	}
	if es, _, _ := Read(t.TempDir(), Query{}); len(es) != 0 {
		t.Fatal("missing log has entries")
	}
}

func TestReadStopsBeforeAfter(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, 10, 29, 8, 0, 0, 0, time.UTC)
	for i := range 200 {
		at := after.Add(time.Duration(i-100) * time.Minute)
		if err := l.Log(Entry{Time: at, Client: "c", Method: "m", Tool: fmt.Sprint("t", i), Outcome: OutcomeOK, Run: "run_a"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()
	es, next, err := Read(dir, Query{Run: "run_a", After: after, Limit: 500})
	if err != nil || next != "" || len(es) != 99 || es[0].Tool != "t199" || es[98].Tool != "t101" {
		t.Fatalf("read %d entries (next %q, err %v)", len(es), next, err)
	}
}
