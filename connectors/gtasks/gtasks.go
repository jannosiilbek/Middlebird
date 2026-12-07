// Package gtasks connects Middlebird to Google Tasks for every Google account
// logged in to Middlebird (the same logins as Gmail, see package google). It
// keeps each account's task lists and tasks in the shared task index,
// polling about every minute for what changed, and is a todo.Source, so the
// todo_* tools create, change, complete and delete tasks through it. It has
// no tools of its own.
package gtasks

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	gt "google.golang.org/api/tasks/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "gtasks"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the todo tools read Google Tasks.
	ScopeRead = "gtasks:read"
	// ScopeWrite lets the todo tools change Google Tasks.
	ScopeWrite = "gtasks:write"

	// accountPoll is how often the connector looks for new or removed logins.
	accountPoll = 15 * time.Second
	// syncEvery is how often each account is checked for changes.
	syncEvery = time.Minute
	// fullEvery is how often an account is read in full, to catch anything
	// an incremental sync missed (e.g. lists moved between).
	fullEvery = 30 * time.Minute
)

// Connector implements connector.Connector and todo.Source.
type Connector struct {
	connector.SourceOnly

	log     *slog.Logger
	secrets secrets.Store
	store   *todo.Store

	// newAPI builds an account's API client; tests replace it.
	newAPI func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (api, error)
	now    func() time.Time
	poll   time.Duration
	every  time.Duration
	pool   *google.Pool[*acctState]
}

// acctState is one account's API client and sync bookkeeping.
type acctState struct {
	api api
	inc google.Incremental
}

// New returns the Google Tasks connector. It does nothing until Start.
func New() *Connector {
	return &Connector{log: slog.Default(), newAPI: newTasksAPI, now: clock.Now, poll: accountPoll, every: syncEvery}
}

// UseFakes makes each account's Google Tasks the fake that fakes returns for
// its alias instead of Google's API (Middlebird's simulator). It returns c.
func (c *Connector) UseFakes(fakes func(alias string) *Fake) *Connector {
	c.newAPI = google.Fake(func(alias string) api { return fakes(alias) })
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Google Tasks",
		Version: Version,
		Description: "The user's Google Tasks in every Google account logged in to Middlebird, read and changed through the official Google Tasks API. " +
			"Its tasks are used through the todo_* tools.",
		Capabilities: []string{"todo_source", "read", "write"},
	}
}

// Start opens the task index, registers the source and starts syncing every
// logged-in account in the background.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log, c.secrets = env.Logger, env.Secrets
	return todo.Lifecycle.Start(ctx, env.DataDir, c, &c.store, c.startLoop)
}

func (c *Connector) startLoop() {
	c.pool = &google.Pool[*acctState]{
		Source: ID, Product: "Google Tasks", Scope: google.ScopeTasks, Secrets: c.secrets, Log: c.log, Pace: pace, Poll: c.poll, Every: c.every,
		Connect: func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (*acctState, error) {
			cl, err := c.newAPI(ctx, a, hc, p)
			return &acctState{api: cl}, err
		},
		Sync: c.sync,
	}
	c.pool.Start()
}

// Stop stops syncing and closes the index.
func (c *Connector) Stop(context.Context) error {
	return todo.Lifecycle.Stop(c, &c.store, c.pool.Stop)
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.pool.Health() }

// --- todo.Source ---

// Name implements todo.Source.
func (c *Connector) Name() string { return ID }

// Title implements todo.Source.
func (c *Connector) Title() string { return "Google Tasks" }

// Capabilities implements todo.Source: Google Tasks has due dates without
// times, no priorities and no URL field, but subtasks.
func (c *Connector) Capabilities() todo.Capabilities { return todo.Capabilities{Subtasks: true} }

// Status implements todo.Source.
func (c *Connector) Status(context.Context) []todo.AccountStatus { return c.pool.Status() }

type liveAccount = google.PoolAccount[*acctState]

// Create implements todo.Source.
func (c *Connector) Create(ctx context.Context, list todo.List, f todo.Fields) (todo.Task, error) {
	a, st, err := c.pool.Live(list.AccountID)
	if err != nil {
		return todo.Task{}, err
	}
	cl := st.api
	t := &gt.Task{Title: f.Title, Notes: f.Notes, Due: dueOut(f.Due)}
	parent := ""
	if f.ParentID != "" {
		p, _ := todo.ParseID(f.ParentID)
		parent = p.Task
	}
	r, err := cl.Insert(ctx, list.NativeID, parent, t)
	if err != nil {
		return todo.Task{}, a.Explain(err)
	}
	return task(a.ID, list.NativeID, r), nil
}

// Update implements todo.Source.
func (c *Connector) Update(ctx context.Context, t todo.Task, ch todo.Changes) (todo.Task, error) {
	a, st, err := c.pool.Live(t.AccountID)
	if err != nil {
		return todo.Task{}, err
	}
	cl := st.api
	listNative := nativeList(t.ListID)
	taskNative := t.NativeID
	if ch.ListID != nil || ch.ParentID != nil {
		dest, parent := "", ""
		if ch.ListID != nil && *ch.ListID != t.ListID {
			dest = nativeList(*ch.ListID)
		}
		switch {
		case ch.ParentID != nil && *ch.ParentID != "":
			p, _ := todo.ParseID(*ch.ParentID)
			parent = p.Task
		case ch.ParentID == nil && dest == "" && t.ParentID != "":
			p, _ := todo.ParseID(t.ParentID)
			parent = p.Task // a plain re-move keeps the parent
		}
		r, err := cl.Move(ctx, listNative, taskNative, dest, parent)
		if err != nil {
			return todo.Task{}, a.Explain(err)
		}
		if dest != "" {
			listNative = dest
		}
		taskNative = r.Id
		t = task(a.ID, listNative, r)
	}
	patch := &gt.Task{Id: taskNative}
	changed := false
	if ch.Title != nil {
		patch.Title, changed = *ch.Title, true
	}
	if ch.Notes != nil {
		patch.Notes, changed = *ch.Notes, true
		if *ch.Notes == "" {
			patch.NullFields = append(patch.NullFields, "Notes")
		}
	}
	if ch.Due != nil {
		patch.Due, changed = dueOut(*ch.Due), true
		if ch.Due.IsZero() {
			patch.NullFields = append(patch.NullFields, "Due")
		}
	}
	if ch.Completed != nil {
		changed = true
		patch.Status = "needsAction"
		if *ch.Completed {
			patch.Status = "completed"
		} else {
			patch.NullFields = append(patch.NullFields, "Completed")
		}
	}
	if !changed {
		return t, nil
	}
	r, err := cl.Patch(ctx, listNative, patch)
	if err != nil {
		return todo.Task{}, a.Explain(err)
	}
	return task(a.ID, listNative, r), nil
}

// Delete implements todo.Source.
func (c *Connector) Delete(ctx context.Context, t todo.Task) error {
	a, st, err := c.pool.Live(t.AccountID)
	if err != nil {
		return err
	}
	if err := st.api.Delete(ctx, nativeList(t.ListID), t.NativeID); err != nil && !google.IsNotFound(err) {
		return a.Explain(err)
	}
	return nil
}

func nativeList(listID string) string {
	p, _ := todo.ParseID(listID)
	return p.List
}

// dueOut renders a due date as Google Tasks expects it: the date at
// midnight UTC (it ignores the time).
func dueOut(d todo.Due) string {
	if d.IsZero() {
		return ""
	}
	return d.Date + "T00:00:00.000Z"
}

// --- sync ---

func (c *Connector) sync(ctx context.Context, a *liveAccount) (string, error) {
	st := a.State()
	start := c.now()
	s := c.store
	if err := s.PutAccount(ctx, a.Account()); err != nil {
		return "", err
	}
	lists, err := st.api.Lists(ctx)
	if err != nil {
		return "", err
	}
	tl := make([]todo.List, len(lists))
	for i, l := range lists {
		// Google lists the default list ("My Tasks") first.
		tl[i] = todo.List{ID: todo.ListID(a.ID, l.Id), AccountID: a.ID, NativeID: l.Id, Title: l.Title, Default: i == 0}
	}
	if err := s.ReplaceLists(ctx, a.ID, tl); err != nil {
		return "", err
	}
	full, updatedMin := st.inc.Plan(start, fullEvery)
	var tasks []todo.Task
	for _, l := range lists {
		items, err := st.api.Tasks(ctx, l.Id, updatedMin)
		if err != nil {
			return "", err
		}
		for _, it := range items {
			tasks = append(tasks, task(a.ID, l.Id, it))
		}
	}
	if full {
		err = s.ReplaceTasks(ctx, a.ID, tasks)
	} else {
		err = s.SyncTasks(ctx, tasks)
	}
	if err != nil {
		return "", err
	}
	st.inc.Done(start, full)
	return fmt.Sprintf("Synced %d list(s).", len(lists)), nil
}

// task converts a Google task in list listNative.
func task(accountID, listNative string, it *gt.Task) todo.Task {
	t := todo.Task{
		ID: todo.TaskID(accountID, it.Id), AccountID: accountID, ListID: todo.ListID(accountID, listNative), NativeID: it.Id,
		Title: it.Title, Notes: it.Notes, Completed: it.Status == "completed", UpdatedAt: connector.ParseUTC(it.Updated),
		Position: it.Position, Deleted: it.Deleted,
	}
	if it.Parent != "" {
		t.ParentID = todo.TaskID(accountID, it.Parent)
	}
	if len(it.Due) >= len(time.DateOnly) {
		t.Due.Date = it.Due[:len(time.DateOnly)]
	}
	if it.Completed != nil {
		t.CompletedAt = connector.ParseUTC(*it.Completed)
	}
	// Tasks created from Gmail or Docs link back to them (read-only).
	for _, l := range it.Links {
		if l != nil && l.Link != "" {
			t.URL = l.Link
			break
		}
	}
	return t
}
