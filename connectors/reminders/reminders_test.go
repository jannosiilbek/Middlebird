package reminders

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/ekit"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

// fakeKit is an in-memory EventKit.
type fakeKit struct {
	mu     sync.Mutex
	status string
	snap   snapshot
	saved  []saveRequest
}

func (k *fakeKit) Status() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.status, nil
}

func (k *fakeKit) Authorize() (string, error) { return k.Status() }

func (k *fakeKit) Snapshot() (snapshot, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.snap
	s.Sources = append([]ekit.Source(nil), s.Sources...)
	s.Reminders = append([]reminder(nil), s.Reminders...)
	return s, nil
}

func (k *fakeKit) Save(req saveRequest) (reminder, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.saved = append(k.saved, req)
	r := reminder{ID: req.ID}
	if r.ID == "" {
		r.ID = "new"
	}
	if req.List != nil {
		r.List = *req.List
	}
	if req.Title != nil {
		r.Title = *req.Title
	}
	if req.Due != nil {
		r.DueDate, r.DueAt = req.Due.Date, req.Due.At
	}
	return r, nil
}

func (k *fakeKit) Delete(string) error { return nil }

func newTest(t *testing.T, k *fakeKit) (*Connector, *todo.Store) {
	t.Helper()
	ctx := context.Background()
	s, err := todo.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := New()
	c.log, c.kit, c.store = slog.New(slog.DiscardHandler), k, s
	c.startLoop()
	t.Cleanup(func() { _ = c.Stop(ctx) })
	return c, s
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSyncAndSave(t *testing.T) {
	ctx := context.Background()
	k := &fakeKit{status: ekit.StatusFull, snap: snapshot{
		Sources: []ekit.Source{{ID: "S1", Title: "iCloud", Type: "caldav"}, {ID: "S2", Title: "On My Mac", Type: "local"}, {ID: "S3", Title: "Calendars only", Type: "caldav"}},
		Lists:   []ekList{{ID: "C1", Title: "Reminders", Source: "S1", Default: true, Writable: true}, {ID: "C2", Title: "Old", Source: "S2", Writable: true}},
		Reminders: []reminder{
			{ID: "r1", List: "C1", Title: "Dentist", DueDate: "2026-10-27", DueAt: "2026-10-27T07:30:00Z", Priority: 1, UpdatedAt: "2026-10-20T10:00:00Z"},
			{ID: "r2", List: "C2", Title: "Old thing", Completed: true},
		},
	}}
	c, s := newTest(t, k)
	waitFor(t, "sync", func() bool { return c.Status(ctx)[0].State == todo.AccountOK })
	sts := c.Status(ctx)
	if len(sts) != 2 || sts[0].Account.ID != "reminders:icloud" || sts[1].Account.ID != "reminders:local" {
		t.Fatalf("accounts = %+v", sts)
	}
	r1, err := s.GetTask(ctx, "reminders:icloud/r1")
	if err != nil || !r1.Due.HasTime() || r1.Due.Date != "2026-10-27" || r1.Priority != 1 {
		t.Errorf("r1 = %+v %v", r1, err)
	}

	list, _ := s.GetList(ctx, "reminders:icloud/lists/C1")
	due, _ := todo.ParseDue("2026-11-01T09:00:00+02:00", time.UTC)
	got, err := c.Create(ctx, list, todo.Fields{Title: "Call Ann", Due: due})
	if err != nil || got.ID != "reminders:icloud/new" || !got.Due.At.Equal(time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("create = %+v %v", got, err)
	}
	dest := "reminders:icloud/lists/C1"
	if _, err := c.Update(ctx, r1, todo.Changes{ListID: &dest}); err != nil {
		t.Fatal(err)
	}
	if last := k.saved[len(k.saved)-1]; last.ID != "r1" || last.List == nil || *last.List != "C1" || last.Title != nil {
		t.Errorf("update request = %+v", last)
	}

	// A change notification re-reads Reminders.
	k.mu.Lock()
	k.snap.Reminders = k.snap.Reminders[1:]
	k.mu.Unlock()
	notifyChanged()
	waitFor(t, "deletion", func() bool { tk, _ := s.GetTask(ctx, "reminders:icloud/r1"); return tk.Deleted })

	// An account that is gone from the Mac leaves the index; its tasks are
	// reported deleted.
	k.mu.Lock()
	k.snap.Sources, k.snap.Lists, k.snap.Reminders = k.snap.Sources[:1], k.snap.Lists[:1], nil
	k.mu.Unlock()
	notifyChanged()
	waitFor(t, "removed account", func() bool {
		accts, _ := s.Accounts(ctx)
		return len(accts) == 1 && accts[0].ID == "reminders:icloud"
	})
	if tk, err := s.GetTask(ctx, "reminders:local/r2"); err != nil || !tk.Deleted {
		t.Errorf("r2 = %+v %v", tk, err)
	}
}

func TestDenied(t *testing.T) {
	c, _ := newTest(t, &fakeKit{status: "denied"})
	waitFor(t, "denied", func() bool { return c.Status(context.Background())[0].State == todo.AccountAuthError })
	if _, err := c.Create(context.Background(), todo.List{}, todo.Fields{Title: "x"}); err == nil {
		t.Error("created without access")
	}
}
