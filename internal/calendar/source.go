package calendar

import (
	"context"
	"time"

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

// Window is how far around today sources keep events in the index.
const (
	WindowPast   = 2 * 365 * 24 * time.Hour
	WindowFuture = 2 * 365 * 24 * time.Hour
)

// SyncWindow returns the span of time sources index at now.
func SyncWindow(now time.Time) (from, to time.Time) {
	day := now.UTC().Truncate(24 * time.Hour)
	return day.Add(-WindowPast), day.Add(WindowFuture)
}

// Capabilities says what a source can do beyond the basics (title,
// description, location, times, moving between calendars, deleting). The
// tools refuse what a source cannot do instead of silently dropping it.
type Capabilities struct {
	// Invite: Middlebird can add and remove attendees (the source emails them).
	Invite bool
	// Respond: Middlebird can accept or decline invitations for the user.
	Respond bool
	// URL: events have a link field.
	URL bool
}

// Fields are what a caller sets when creating an event.
type Fields struct {
	Title       string
	Description string
	Location    string
	URL         string
	When        When
	Free        bool
	// Attendees are email addresses to invite (sources with Invite).
	Attendees []string
	// Recurrence is an RRULE (without "RRULE:") for a recurring event.
	Recurrence string
}

// Changes are the fields a caller changes; nil fields stay as they are.
type Changes struct {
	Title       *string
	Description *string
	Location    *string
	URL         *string
	// When is the new span of the occurrence the caller named. For a whole
	// series, sources move every occurrence by the same amount.
	When *When
	Free *bool
	// Attendees replaces the guest list (email addresses).
	Attendees *[]string
	// Response answers the invitation for the user.
	Response *string
	// CalendarID moves the event to another calendar of the same account.
	CalendarID *string
}

// Spans of a change to a recurring event.
const (
	SpanThis   = "this"   // only this occurrence
	SpanSeries = "series" // every occurrence
)

// Source is a calendar source that the calendar tools can change. Methods
// change the event at the source and return the occurrence as the source
// now has it; the caller stores it in the index. Changes to a whole series
// reach the index's other occurrences with the source's next sync, which
// sources start right away.
type Source interface {
	// Name is the source's ID namespace, e.g. "gcal".
	Name() string
	// Title is its display name, e.g. "Google Calendar".
	Title() string
	Capabilities() Capabilities
	// Status reports every account the source has, with its sync state.
	Status(ctx context.Context) []AccountStatus
	Create(ctx context.Context, cal Calendar, f Fields) (Event, error)
	Update(ctx context.Context, e Event, c Changes, span string) (Event, error)
	Delete(ctx context.Context, e Event, span string) error
}

// DefaultChooser is a source that can say which calendar, possibly of
// another source, the user's own default for new events is (Apple
// Calendar's default can be a Google calendar that gcal serves).
type DefaultChooser interface {
	DefaultCalendarID(ctx context.Context) string
}

// SourceOrder is the order sources are listed in, and the order in which
// their default calendars are tried for events created without a calendar.
var SourceOrder = []string{"applecal", "gcal"}

// Registry holds the running sources; sources register in Start and
// unregister in Stop.
var Registry = &sources.Registry[Source]{Order: SourceOrder}

// Lifecycle starts and stops source connectors: it opens the calendar index
// and registers them in Registry.
var Lifecycle = sources.Lifecycle[Source, *Store]{Registry: Registry, Open: OpenFor}
