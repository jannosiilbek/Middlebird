package gtasks

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	gt "google.golang.org/api/tasks/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

var now = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

// newFake is the tests' account: two lists, one task due.
func newFake() *Fake {
	f := NewFake("me@example.com")
	f.now = func() time.Time { return now }
	f.lists = []*gt.TaskList{{Id: "L1", Title: "My Tasks"}, {Id: "L2", Title: "Work"}}
	f.tasks = map[string][]*gt.Task{"L1": {{Id: "a", Title: "Pay rent", Due: "2026-10-20T00:00:00.000Z", Status: "needsAction", Updated: "2026-10-01T10:00:00.000Z"}}}
	return f
}

func newTest(t *testing.T, fake *Fake, scopes []string) (*Connector, *todo.Store) {
	t.Helper()
	ctx := context.Background()
	sec := secrets.NewMemory()
	_ = sec.Set(google.SecretClient, `{"client_id":"id","client_secret":"s"}`)
	_ = sec.Set(google.SecretTokenPfx+"work", `{"refresh_token":"r"}`)
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@work.example", LoginAt: now, Scopes: scopes}})
	_ = sec.Set(google.SecretAccounts, string(b))
	s, err := todo.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := New()
	c.log, c.secrets, c.store = slog.New(slog.DiscardHandler), sec, s
	c.now = func() time.Time { return now }
	c.poll, c.every = 20*time.Millisecond, 20*time.Millisecond
	c.newAPI = func(context.Context, google.Account, *http.Client, *connector.Pacer) (api, error) { return fake, nil }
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

func state(c *Connector) string {
	sts := c.Status(context.Background())
	if len(sts) == 0 {
		return ""
	}
	return sts[0].State
}

func TestSyncAndWrite(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	c, s := newTest(t, fake, nil)
	waitFor(t, "sync", func() bool { return state(c) == todo.AccountOK })
	ls, _ := s.Lists(ctx, "gtasks:work")
	if len(ls) != 2 || !ls[0].Default || ls[0].Title != "My Tasks" || ls[0].Open != 1 {
		t.Fatalf("lists = %+v", ls)
	}
	got, _ := s.GetTask(ctx, "gtasks:work/a")
	if got.Due.Date != "2026-10-20" || got.Due.HasTime() {
		t.Errorf("due = %+v", got.Due)
	}

	list, _ := s.GetList(ctx, "gtasks:work/lists/L1")
	created, err := c.Create(ctx, list, todo.Fields{Title: "Report", Due: todo.Due{Date: "2026-10-31"}})
	if err != nil || created.Due.Date != "2026-10-31" || created.ListID != list.ID {
		t.Fatalf("create = %+v %v", created, err)
	}
	sub, err := c.Create(ctx, list, todo.Fields{Title: "Draft", ParentID: created.ID})
	if err != nil || sub.ParentID != created.ID {
		t.Errorf("subtask = %+v %v", sub, err)
	}
	done, dest := true, "gtasks:work/lists/L2"
	moved, err := c.Update(ctx, created, todo.Changes{ListID: &dest, Completed: &done})
	if err != nil || moved.ListID != dest || !moved.Completed || moved.CompletedAt.IsZero() || moved.ID != created.ID {
		t.Errorf("move+complete = %+v %v", moved, err)
	}
	clear := todo.Due{}
	if u, err := c.Update(ctx, moved, todo.Changes{Due: &clear}); err != nil || !u.Due.IsZero() {
		t.Errorf("clear due = %+v %v", u, err)
	}

	// Deletions reach the index through the incremental sync.
	if err := c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deletion", func() bool { tk, _ := s.GetTask(ctx, "gtasks:work/a"); return tk.Deleted })
}

func TestScopeProblems(t *testing.T) {
	// A login from before Tasks was requested is reported without a call.
	c, _ := newTest(t, newFake(), []string{google.ScopeGmail})
	waitFor(t, "not granted", func() bool { return state(c) == todo.AccountAuthError })
	if d := c.Status(context.Background())[0].Detail; d == "" {
		t.Error("no detail")
	}

	fake := newFake()
	fake.Fault = func(op string) error {
		if op == "Lists" {
			return googlefake.Error(googlefake.ScopeMissing, "Tasks API")
		}
		return nil
	}
	c2, _ := newTest(t, fake, nil)
	waitFor(t, "scope error", func() bool { return state(c2) == todo.AccountAuthError })
}
