// Package todo is Middlebird's one view of the user's tasks across sources
// (Apple Reminders, Google Tasks): list, search, create, update, complete
// and delete tasks anywhere with the same tools. It owns no data source: it
// reads the task index the source connectors keep, and sends changes to the
// running source, then stores what the source returns.
//
// Like inbox, a token sees the read tools when it may read at least one
// source (<source>:read) or holds todo:read, and the write tools with
// <source>:write or todo:write; results and changes are limited to the
// sources it may use.
package todo

import (
	"context"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

const (
	// ID is the connector ID.
	ID = "todo"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants reading every source through the todo tools.
	ScopeRead = "todo:read"
	// ScopeWrite grants changing tasks in every source.
	ScopeWrite = "todo:write"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	store sources.Held[*todo.Store]
	now   func() time.Time
}

// New returns the todo connector.
func New() *Connector { return &Connector{now: clock.Now} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Todo",
		Version: Version,
		Description: "Tasks in Apple Reminders and Google Tasks as one list: what is due or overdue, search, and create, update, complete or delete tasks. " +
			"Start with todo_list_accounts for the lists.",
		Capabilities: []string{"tools", "write"},
		Instructions: "Call todo_list_accounts first to see the task apps, accounts and lists (with open and overdue counts) and whether each is connected. " +
			"todo_list_tasks lists open tasks soonest due first; filter by source, account, list, due window or overdue, or search title and notes with query. " +
			"todo_create_task without list puts the task in the user's default list (Apple Reminders' default list when it is connected); " +
			"name a list by title or ID to put it elsewhere. Change a task with todo_update_task, tick it off (or reopen it) with todo_complete_task, " +
			"and delete it with todo_delete_task; changes go straight to the task app and sync to the user's devices. " +
			"Task IDs look like reminders:icloud/<id> or gtasks:work/<id> and survive moving a task to another list. " +
			"Due dates are YYYY-MM-DD, or a date and time where the source supports times (see capabilities); dates are in the user's time zone, other times RFC 3339. " +
			"To follow changes, call todo_get_updates once without a cursor and then with the returned cursor.",
	}
}

// Start implements connector.Connector. It opens the task index next to the
// connectors' data dirs.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	s, err := todo.OpenFor(ctx, env.DataDir)
	if err != nil {
		return err
	}
	c.store.Set(s)
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return c.store.Close()
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	return domain.Health(c.store.Open())
}

func (c *Connector) open() (*todo.Store, error) {
	return c.store.Get(domain.ErrNotOpen)
}

// --- access ---

// domain is the access and lookup plumbing todo shares with calendar.
var domain = &sources.Domain[todo.Source]{
	ID: ID, Item: "task", Collection: "list", App: "task app", Connectors: "Reminders and Google Tasks",
	Sources: todo.Registry, ErrNotFound: todo.ErrNotFound,
}

// resolveList finds one list within the selected sources and accounts.
func resolveList(ctx context.Context, s *todo.Store, ref string, allowedSources, accountIDs []string) (todo.List, error) {
	return sources.ResolveCollection(ctx, domain, ref, allowedSources, accountIDs, s.GetList, s.FindLists, func(c todo.List) string { return c.ID })
}

// defaultList is where tasks go when the caller names no list: the default
// list of the first account (in source order) that is connected.
func defaultList(ctx context.Context, s *todo.Store, sources, accountIDs []string) (todo.List, error) {
	for a := range domain.ConnectedAccounts(ctx, sources, accountIDs) {
		ls, err := s.Lists(ctx, a.ID)
		if err != nil {
			return todo.List{}, err
		}
		// Lists returns the default first, then the remaining lists by title.
		if len(ls) > 0 {
			return ls[0].List, nil
		}
	}
	return todo.List{}, api.Precondition("no connected task app has a list to put the task in; check todo_list_accounts")
}

// priority names.
var priorities = map[string]int{"none": todo.PriorityNone, "high": todo.PriorityHigh, "medium": todo.PriorityMedium, "low": todo.PriorityLow}

func priorityName(p int) string {
	switch {
	case p == 0:
		return "none"
	case p <= 4:
		return "high"
	case p == 5:
		return "medium"
	}
	return "low"
}

func parsePriority(s string) (int, error) {
	p, ok := priorities[s]
	if !ok {
		return 0, api.Invalid("priority %q is not one of none, low, medium, high", s)
	}
	return p, nil
}

// check refuses fields a source would drop.
func check(src todo.Source, due *todo.Due, priority *int, url *string, parent *string) error {
	caps, title := src.Capabilities(), src.Title()
	switch {
	case due != nil && due.HasTime() && !caps.DueTime:
		return api.Invalid("%s stores only a due date, not a time; pass due as YYYY-MM-DD", title)
	case priority != nil && *priority != 0 && !caps.Priority:
		return api.Invalid("%s has no task priorities; leave priority out", title)
	case url != nil && *url != "" && !caps.URL:
		return api.Invalid("%s tasks have no URL field; put the link in notes", title)
	case parent != nil && *parent != "" && !caps.Subtasks:
		return api.Invalid("%s has no subtasks that Middlebird can set; leave parent_id out", title)
	}
	return nil
}

// Changes implements connector.Changer.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	return c.store.Changes(ctx, domain.ErrNotOpen)
}
