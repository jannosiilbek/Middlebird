package todo

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Account states, as reported by Source.Status.
const (
	AccountStarting  = sources.AccountStarting
	AccountOK        = sources.AccountOK
	AccountAuthError = sources.AccountAuthError
	AccountError     = sources.AccountError
	AccountRemoved   = sources.AccountRemoved
)

// AccountStatus is a source's view of one account.
type AccountStatus = sources.AccountStatus

// Capabilities says which task fields a source stores. The tools refuse to
// set a field the source would silently drop.
type Capabilities struct {
	DueTime  bool // due at a time of day, not only a date
	Priority bool
	URL      bool
	Subtasks bool // ParentID
}

// Fields are the task fields a caller sets when creating a task.
type Fields struct {
	Title    string
	Notes    string
	URL      string
	Due      Due
	Priority int
	// ParentID makes the task a subtask (sources with Subtasks).
	ParentID string
}

// Changes are the fields a caller changes; nil fields stay as they are.
type Changes struct {
	Title     *string
	Notes     *string
	URL       *string
	Due       *Due // a zero Due clears it
	Priority  *int
	Completed *bool
	// ListID moves the task to another list of the same account.
	ListID *string
	// ParentID makes the task a subtask of another one, or a top-level task
	// when it points to "".
	ParentID *string
}

// Source is a task source that the todo tools can change. Methods change
// the task at the source and return it as the source now has it; the
// caller stores the result in the index.
type Source interface {
	// Name is the source's ID namespace, e.g. "reminders".
	Name() string
	// Title is its display name, e.g. "Apple Reminders".
	Title() string
	Capabilities() Capabilities
	// Status reports every account the source has, with its sync state.
	Status(ctx context.Context) []AccountStatus
	Create(ctx context.Context, list List, f Fields) (Task, error)
	Update(ctx context.Context, t Task, c Changes) (Task, error)
	Delete(ctx context.Context, t Task) error
}

// SourceOrder is the order sources are listed in, and the order in which
// their default lists are tried for tasks created without a list.
var SourceOrder = []string{"reminders", "gtasks"}

// Registry holds the running sources; sources register in Start and
// unregister in Stop.
var Registry = &sources.Registry[Source]{Order: SourceOrder}

// Lifecycle starts and stops source connectors: it opens the task index
// and registers them in Registry.
var Lifecycle = sources.Lifecycle[Source, *Store]{Registry: Registry, Open: OpenFor}
