package todo

import (
	"context"
	"testing"
	"time"
)

var (
	tallinn, _ = time.LoadLocation("Europe/Tallinn")
	now        = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.now, s.Loc = func() time.Time { return now }, tallinn
	t.Cleanup(func() { _ = s.Close() })
	return s
}

const acct = "gtasks:work"

func task(native, title string) Task {
	return Task{ID: TaskID(acct, native), AccountID: acct, ListID: ListID(acct, "L1"), NativeID: native, Title: title}
}

func ids(ts []Task) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.NativeID
	}
	return out
}

func TestParseIDAndDue(t *testing.T) {
	for id, want := range map[string]ParsedID{
		"gtasks:work":          {Source: "gtasks", Alias: "work"},
		"gtasks:work/abc":      {Source: "gtasks", Alias: "work", Task: "abc"},
		"gtasks:work/lists/L1": {Source: "gtasks", Alias: "work", List: "L1"},
	} {
		if p, err := ParseID(id); err != nil || p != want {
			t.Errorf("%s = %+v %v", id, p, err)
		}
	}
	for _, bad := range []string{"work", "gtasks:", "gtasks:work/a/b"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	d, err := ParseDue("2026-10-31T09:00", tallinn)
	if err != nil || d.Date != "2026-10-31" || !d.At.Equal(time.Date(2026, 10, 31, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("local time = %+v %v", d, err)
	}
	if d, _ := ParseDue("2026-10-31", tallinn); d.HasTime() || d.String() != "2026-10-31" {
		t.Errorf("date = %+v", d)
	}
	if _, err := ParseDue("tomorrow", tallinn); err == nil {
		t.Error("tomorrow accepted")
	}
	if (Due{Date: "2026-10-25"}).Overdue(now, tallinn) || !(Due{Date: "2026-10-24"}).Overdue(now, tallinn) {
		t.Error("date-only tasks are overdue only after their day")
	}
}

func TestStoreChangesAndQueries(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.PutAccount(ctx, Account{ID: acct, Source: "gtasks", Alias: "work", Name: "me@x.example"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLists(ctx, acct, []List{{ID: ListID(acct, "L1"), NativeID: "L1", Title: "My Tasks", Default: true}, {ID: ListID(acct, "L2"), NativeID: "L2", Title: "Shopping"}}); err != nil {
		t.Fatal(err)
	}
	a, b, c := task("a", "Pay rent"), task("b", "Buy milk and bread"), task("c", "Call Ann")
	a.Due = Due{Date: "2026-10-20"}
	b.ListID = ListID(acct, "L2")
	c.Due = Due{Date: "2026-10-30"}
	if err := s.ReplaceTasks(ctx, acct, []Task{a, b, c}); err != nil {
		t.Fatal(err)
	}
	_, cur, _, _ := s.Updates(ctx, UpdatesQuery{})

	got, _, err := s.Tasks(ctx, TaskQuery{})
	if err != nil || len(got) != 3 || got[0].NativeID != "a" || got[2].NativeID != "b" {
		t.Errorf("due order = %v %v", ids(got), err)
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{Overdue: true}); len(got) != 1 || got[0].NativeID != "a" {
		t.Errorf("overdue = %v", ids(got))
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{Text: "bre"}); len(got) != 1 || got[0].NativeID != "b" {
		t.Errorf("search = %v", ids(got))
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{DueBefore: time.Date(2026, 10, 26, 0, 0, 0, 0, tallinn)}); len(got) != 1 {
		t.Errorf("due before = %v", ids(got))
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{Sources: []string{"reminders"}}); len(got) != 0 {
		t.Errorf("other source = %v", ids(got))
	}
	ls, _ := s.Lists(ctx, acct)
	if len(ls) != 2 || ls[0].Title != "My Tasks" || ls[0].Open != 2 || ls[0].Overdue != 1 {
		t.Errorf("lists = %+v", ls)
	}

	// An unchanged task keeps its sequence; completing one is reported.
	if _, err := s.PutTask(ctx, c); err != nil {
		t.Fatal(err)
	}
	a.Completed, a.CompletedAt = true, now
	if _, err := s.PutTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	// A full snapshot without b deletes it.
	if err := s.ReplaceTasks(ctx, acct, []Task{a, c}); err != nil {
		t.Fatal(err)
	}
	ups, _, more, err := s.Updates(ctx, UpdatesQuery{Cursor: cur})
	if err != nil || more || len(ups) != 2 || ups[0].ChangeKind != ChangeCompleted || ups[1].ChangeKind != ChangeDeleted || ups[1].NativeID != "b" {
		t.Errorf("updates = %+v %v", ups, err)
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{Status: StatusAll}); len(got) != 2 {
		t.Errorf("after delete = %v", ids(got))
	}
	// Removing a list deletes its tasks.
	if err := s.ReplaceLists(ctx, acct, []List{{ID: ListID(acct, "L2"), NativeID: "L2", Title: "Shopping"}}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Tasks(ctx, TaskQuery{Status: StatusAll}); len(got) != 0 {
		t.Errorf("after list removal = %v", ids(got))
	}
}
