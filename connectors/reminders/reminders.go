// Package reminders connects Middlebird to Apple Reminders on this Mac through
// EventKit, which needs the user to allow Middlebird access to Reminders once
// (macOS asks when the connector starts). Every Reminders account (iCloud,
// On My Mac, Exchange, …) is a todo account; the connector keeps their lists
// and reminders in the shared task index, re-reading them whenever
// Reminders reports a change, and is a todo.Source, so the todo_* tools
// create, change, complete and delete reminders through it. It has no tools
// of its own.
//
// EventKit does not expose subtasks, tags, flags or sections, so those are
// not available.
package reminders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/ekit"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "reminders"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the todo tools read Reminders.
	ScopeRead = "reminders:read"
	// ScopeWrite lets the todo tools change Reminders.
	ScopeWrite = "reminders:write"
)

// kit is the part of EventKit the connector uses; tests use a fake.
type kit interface {
	ekit.Access
	Snapshot() (snapshot, error)
	// Save creates (no ID) or changes a reminder.
	Save(req saveRequest) (reminder, error)
	Delete(id string) error
}

type snapshot struct {
	Sources   []ekit.Source `json:"sources"`
	Lists     []ekList      `json:"lists"`
	Reminders []reminder    `json:"reminders"`
}

type ekList struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Source   string `json:"source"`
	Default  bool   `json:"default"`
	Writable bool   `json:"writable"`
}

type reminder struct {
	ID          string `json:"id"`
	List        string `json:"list"`
	Title       string `json:"title"`
	Notes       string `json:"notes"`
	URL         string `json:"url"`
	Priority    int    `json:"priority"`
	Completed   bool   `json:"completed"`
	CompletedAt string `json:"completed_at"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	DueDate     string `json:"due_date"`
	DueAt       string `json:"due_at"`
}

type saveRequest struct {
	ID        string  `json:"id,omitempty"`
	List      *string `json:"list,omitempty"`
	Title     *string `json:"title,omitempty"`
	Notes     *string `json:"notes,omitempty"`
	URL       *string `json:"url,omitempty"`
	Priority  *int    `json:"priority,omitempty"`
	Due       *dueReq `json:"due,omitempty"`
	Completed *bool   `json:"completed,omitempty"`
}

// dueReq is a due date for the bridge; both empty clears it.
type dueReq struct {
	Date string `json:"due_date,omitempty"`
	At   string `json:"due_at,omitempty"`
}

var changed = ekit.NewNotifier()

// notifyChanged is called by the bridge when Reminders' data changed.
func notifyChanged() { changed.Notify() }

// Connector implements connector.Connector and todo.Source.
type Connector struct {
	connector.SourceOnly

	log   *slog.Logger
	kit   kit
	store *todo.Store
	now   func() time.Time

	runner ekit.Runner

	mu sync.Mutex
	// listAccount maps a native list ID to its account ID.
	listAccount map[string]string
}

// New returns the Reminders connector. It does nothing until Start.
func New() *Connector {
	return &Connector{log: slog.Default(), kit: newKit(), now: time.Now, listAccount: map[string]string{},
		runner: ekit.Runner{Source: ID, App: "Reminders", Title: "Reminders"}}
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Apple Reminders",
		Version: Version,
		Description: "The user's Apple Reminders (iCloud and other accounts on this Mac), read and changed through EventKit. " +
			"Its reminders are used through the todo_* tools.",
		Capabilities: []string{"todo_source", "read", "write"},
	}
}

// Start opens the task index, registers the source and starts syncing in
// the background (after macOS has asked the user for access, if needed).
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	return todo.Lifecycle.Start(ctx, env.DataDir, c, &c.store, c.startLoop)
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return todo.Lifecycle.Stop(c, &c.store, c.runner.Stop)
}

func (c *Connector) startLoop() { c.runner.Start(c.kit, changed, c.log, c.sync) }

func (c *Connector) sync(ctx context.Context) error {
	snap, err := c.kit.Snapshot()
	if err != nil {
		return err
	}
	accts := ekit.Accounts(ID, snap.Sources)
	listAccount := map[string]string{}
	lists := map[string][]todo.List{}
	for _, l := range snap.Lists {
		a, ok := accts[l.Source]
		if !ok {
			continue
		}
		listAccount[l.ID] = a.ID
		lists[a.ID] = append(lists[a.ID], todo.List{ID: todo.ListID(a.ID, l.ID), AccountID: a.ID, NativeID: l.ID, Title: l.Title, Default: l.Default})
	}
	tasks := map[string][]todo.Task{}
	for _, r := range snap.Reminders {
		acct, ok := listAccount[r.List]
		if !ok {
			continue
		}
		tasks[acct] = append(tasks[acct], c.task(acct, r))
	}
	var order []todo.Account
	for _, a := range accts {
		// Accounts without reminder lists (e.g. a calendar-only CalDAV
		// account) are not task accounts.
		if len(lists[a.ID]) == 0 {
			continue
		}
		order = append(order, a)
		if err := c.store.PutAccount(ctx, a); err != nil {
			return err
		}
		if err := c.store.ReplaceLists(ctx, a.ID, lists[a.ID]); err != nil {
			return err
		}
		if err := c.store.ReplaceTasks(ctx, a.ID, tasks[a.ID]); err != nil {
			return err
		}
	}
	// Accounts that are gone from this Mac leave the index, as in applecal.
	if err := ekit.RemoveGone(ctx, c.store, ID, order); err != nil {
		return err
	}
	c.mu.Lock()
	c.listAccount = listAccount
	c.mu.Unlock()
	c.runner.Synced(order, fmt.Sprintf("Synced %d list(s) and %d reminder(s).", len(snap.Lists), len(snap.Reminders)), c.now())
	return nil
}

func (c *Connector) task(accountID string, r reminder) todo.Task {
	t := todo.Task{
		ID: todo.TaskID(accountID, r.ID), AccountID: accountID, ListID: todo.ListID(accountID, r.List), NativeID: r.ID,
		Title: r.Title, Notes: r.Notes, URL: r.URL, Priority: r.Priority, Completed: r.Completed,
		CompletedAt: connector.ParseUTC(r.CompletedAt), CreatedAt: connector.ParseUTC(r.CreatedAt), UpdatedAt: connector.ParseUTC(r.UpdatedAt),
		Due: todo.Due{Date: r.DueDate, At: connector.ParseUTC(r.DueAt)},
	}
	if t.Due.Date == "" {
		t.Due = todo.Due{}
	}
	return t
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.runner.Health() }

// --- todo.Source ---

// Name implements todo.Source.
func (c *Connector) Name() string { return ID }

// Title implements todo.Source.
func (c *Connector) Title() string { return "Apple Reminders" }

// Capabilities implements todo.Source: EventKit has due times, priorities
// and URLs, but does not expose subtasks.
func (c *Connector) Capabilities() todo.Capabilities {
	return todo.Capabilities{DueTime: true, Priority: true, URL: true}
}

// Status implements todo.Source. Before the first sync there are no
// accounts yet, so the connector reports one placeholder with its state.
func (c *Connector) Status(context.Context) []todo.AccountStatus { return c.runner.Status() }

func dueReqOf(d todo.Due) *dueReq {
	r := &dueReq{Date: d.Date}
	if d.HasTime() {
		r.At = d.At.UTC().Format(time.RFC3339)
	}
	return r
}

func (c *Connector) saved(r reminder, err error) (todo.Task, error) {
	if err != nil {
		return todo.Task{}, err
	}
	c.mu.Lock()
	acct, ok := c.listAccount[r.List]
	c.mu.Unlock()
	if !ok {
		return todo.Task{}, errors.New("the reminder was saved in a list Middlebird does not know yet; it appears after the next sync")
	}
	return c.task(acct, r), nil
}

// Create implements todo.Source.
func (c *Connector) Create(_ context.Context, list todo.List, f todo.Fields) (todo.Task, error) {
	if err := c.runner.Ready(); err != nil {
		return todo.Task{}, err
	}
	req := saveRequest{List: &list.NativeID, Title: &f.Title, Priority: &f.Priority}
	req.Notes, req.URL = ekit.NonEmpty(f.Notes), ekit.NonEmpty(f.URL)
	if !f.Due.IsZero() {
		req.Due = dueReqOf(f.Due)
	}
	return c.saved(c.kit.Save(req))
}

// Update implements todo.Source.
func (c *Connector) Update(_ context.Context, t todo.Task, ch todo.Changes) (todo.Task, error) {
	if err := c.runner.Ready(); err != nil {
		return todo.Task{}, err
	}
	req := saveRequest{ID: t.NativeID, Title: ch.Title, Notes: ch.Notes, URL: ch.URL, Priority: ch.Priority, Completed: ch.Completed}
	if ch.Due != nil {
		req.Due = dueReqOf(*ch.Due)
	}
	if ch.ListID != nil {
		p, err := todo.ParseID(*ch.ListID)
		if err != nil {
			return todo.Task{}, err
		}
		req.List = &p.List
	}
	return c.saved(c.kit.Save(req))
}

// Delete implements todo.Source.
func (c *Connector) Delete(_ context.Context, t todo.Task) error {
	if err := c.runner.Ready(); err != nil {
		return err
	}
	return c.kit.Delete(t.NativeID)
}
