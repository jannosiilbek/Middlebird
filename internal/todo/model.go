// Package todo is the shared domain for task sources (Apple Reminders,
// Google Tasks, later others): one model, one local index with full-text
// search and a change feed, and the Source interface through which the
// unified todo_* tools change tasks at their source. It is the task
// counterpart of packages messaging and email.
//
// Sources sync their accounts, lists and tasks into the index
// (<data dir>/index/todo.db) and register themselves with Register; the
// todo connector reads the index and sends changes to the registered
// source, then stores what the source returns.
//
// All IDs are namespaced by source and account alias so they stay unique
// across sources and accounts:
//
//	account  gtasks:work
//	list     gtasks:work/lists/MTAyNzU4MDgx
//	task     gtasks:work/c3RhcnQ
//
// A task's ID does not contain its list, so moving it keeps its ID.
package todo

import (
	"fmt"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Account is one account of a source, e.g. a Google account or the iCloud
// account of Reminders.
type Account = sources.Account

// List is a task list (a Reminders list, a Google Tasks list).
type List struct {
	// ID is <account ID>/lists/<native ID>.
	ID        string
	AccountID string
	NativeID  string
	Title     string
	// Default is true for the list the source puts new tasks in.
	Default bool
}

// Priorities, as in iCalendar: 0 none, 1 high, 5 medium, 9 low.
const (
	PriorityNone   = 0
	PriorityHigh   = 1
	PriorityMedium = 5
	PriorityLow    = 9
)

// Due is when a task is due: a calendar date, optionally with a time.
type Due struct {
	// Date is YYYY-MM-DD in the user's time zone; empty means no due date.
	Date string
	// At is the exact time for tasks due at a time; zero for date-only.
	At time.Time
}

// IsZero reports whether there is no due date.
func (d Due) IsZero() bool { return d.Date == "" }

// HasTime reports whether the task is due at a time of day.
func (d Due) HasTime() bool { return !d.At.IsZero() }

// String renders the due date as YYYY-MM-DD or RFC 3339.
func (d Due) String() string {
	if d.HasTime() {
		return d.At.Format(time.RFC3339)
	}
	return d.Date
}

// Start is the first instant the task is due: At, or the date's midnight
// in loc.
func (d Due) Start(loc *time.Location) time.Time {
	if d.HasTime() {
		return d.At
	}
	t, err := time.ParseInLocation(time.DateOnly, d.Date, loc)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Overdue reports whether an open task with this due date is late at now:
// past its time, or past the end of its date.
func (d Due) Overdue(now time.Time, loc *time.Location) bool {
	if d.IsZero() {
		return false
	}
	if d.HasTime() {
		return now.After(d.At)
	}
	return d.Date < now.In(loc).Format(time.DateOnly)
}

// ParseDue reads a due date as given by a caller: YYYY-MM-DD for a
// date, or a date and time (RFC 3339, or YYYY-MM-DDTHH:MM[:SS] in loc).
// "" means no due date.
func ParseDue(s string, loc *time.Location) (Due, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Due{}, nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		return Due{Date: t.Format(time.DateOnly)}, nil
	}
	if t, err := connector.ParseTime(s, loc); err == nil {
		return Due{Date: t.In(loc).Format(time.DateOnly), At: t}, nil
	}
	return Due{}, fmt.Errorf("due %q is not a date (2026-10-31) or a date and time (2026-10-31T09:00 or RFC 3339)", s)
}

// Change kinds recorded with each task, for Store.Updates.
const (
	ChangeNew       = "new"       // first seen
	ChangeUpdated   = "updated"   // any field changed, other than completion
	ChangeCompleted = "completed" // marked done
	ChangeReopened  = "reopened"  // marked not done
	ChangeDeleted   = "deleted"   // deleted at the source
)

// Task is one task or reminder.
type Task struct {
	// ID is <account ID>/<native ID>.
	ID        string
	AccountID string
	ListID    string
	NativeID  string
	// ParentID is the parent task's ID for subtasks.
	ParentID string

	Title    string
	Notes    string
	URL      string
	Due      Due
	Priority int

	Completed   bool
	CompletedAt time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// Position orders tasks within a list or parent, as the source sorts
	// them (string comparison).
	Position string

	Deleted bool

	// ChangeSeq orders changes; ChangeKind says which happened last.
	ChangeSeq  int64
	ChangeKind string
}

// From is the message a task was made from. Middlebird keeps it beside the
// task, since task apps have no such field.
type From struct {
	ConversationID string `json:"conversation_id" jsonschema:"The conversation the task was made from, for inbox_get_messages."`
	MessageID      string `json:"message_id,omitempty" jsonschema:"The message in it the task is about."`
}

// ListID builds a list ID.
func ListID(accountID, nativeListID string) string {
	return sources.CollectionID(accountID, "lists", nativeListID)
}

// TaskID builds a task ID.
func TaskID(accountID, nativeTaskID string) string { return sources.ItemID(accountID, nativeTaskID) }

// ParsedID is a namespaced account, list or task ID split into its parts.
type ParsedID struct {
	Source, Alias string
	// List or Task is set for list and task IDs.
	List, Task string
}

// ParseID splits an account, list or task ID.
func ParseID(id string) (ParsedID, error) {
	p, err := sources.ParseID(id, "lists")
	return ParsedID{Source: p.Source, Alias: p.Alias, List: p.Collection, Task: p.Item}, err
}
