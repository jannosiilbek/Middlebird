// Package calendar is the shared domain for calendar sources (Apple
// Calendar, Google Calendar, later others): one model, one local index with
// full-text search and a change feed, and the Source interface through
// which the unified calendar_* tools change events at their source. It is
// the calendar counterpart of package todo.
//
// Sources sync their accounts, calendars and the events of a window around
// today (recurring events expanded into occurrences) into the index
// (<data dir>/index/calendar.db) and register themselves with Register; the
// calendar connector reads the index and sends changes to the registered
// source, then stores what the source returns.
//
// IDs are namespaced by source and account alias (see package sources):
//
//	account   gcal:work
//	calendar  gcal:work/calendars/<native ID>
//	event     gcal:work/<native ID>
//
// An event's ID does not contain its calendar, so moving it keeps its ID.
// Each occurrence of a recurring event has its own ID; SeriesID groups them.
package calendar

import (
	"fmt"
	"math"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Account is one account of a source.
type Account = sources.Account

// Calendar is one calendar of an account.
type Calendar struct {
	// ID is <account ID>/calendars/<native ID>.
	ID        string
	AccountID string
	NativeID  string
	Title     string
	// Color is the calendar's colour as #rrggbb, if the source has one.
	Color string
	// Default is true for the calendar the source puts new events in.
	Default bool
	// Writable is false for calendars the user can only read (holidays,
	// subscriptions, other people's calendars).
	Writable bool
}

// Responses to an invitation, as in iCalendar PARTSTAT.
const (
	ResponseNeedsAction = "needs_action"
	ResponseAccepted    = "accepted"
	ResponseDeclined    = "declined"
	ResponseTentative   = "tentative"
)

// Event statuses.
const (
	StatusConfirmed = "confirmed"
	StatusTentative = "tentative"
	StatusCancelled = "cancelled"
)

// Attendee is someone invited to an event.
type Attendee struct {
	// Email is lowercased; it is empty for attendees without one (rooms
	// in some sources).
	Email     string
	Name      string
	Response  string
	Organizer bool
	// Self marks the user's own entry.
	Self     bool
	Optional bool
}

// When is an event's time span: from Start to End for timed events, or
// whole days from StartDate to EndDate (both included) for all-day events.
type When struct {
	AllDay bool
	// Start and End are instants. For all-day events they are midnight in
	// the user's time zone of StartDate and of the day after EndDate.
	Start, End time.Time
	// StartDate and EndDate are YYYY-MM-DD, set for all-day events.
	StartDate, EndDate string
}

// Days returns an all-day span from start to end (both YYYY-MM-DD,
// included) with its instants in loc.
func Days(start, end string, loc *time.Location) (When, error) {
	s, err := time.ParseInLocation(time.DateOnly, start, loc)
	if err != nil {
		return When{}, fmt.Errorf("%q is not a date (2026-10-31)", start)
	}
	e, err := time.ParseInLocation(time.DateOnly, end, loc)
	if err != nil {
		return When{}, fmt.Errorf("%q is not a date (2026-10-31)", end)
	}
	if e.Before(s) {
		return When{}, fmt.Errorf("end %s is before start %s", end, start)
	}
	return When{AllDay: true, StartDate: start, EndDate: end, Start: s, End: e.AddDate(0, 0, 1)}, nil
}

// DaysExclusive is Days for sources that give the day after the last day
// (iCalendar's DTEND for all-day events).
func DaysExclusive(start, endExcl string, loc *time.Location) (When, error) {
	e, err := time.ParseInLocation(time.DateOnly, endExcl, loc)
	if err != nil {
		return When{}, fmt.Errorf("%q is not a date (2026-10-31)", endExcl)
	}
	last := e.AddDate(0, 0, -1).Format(time.DateOnly)
	if last < start {
		last = start
	}
	return Days(start, last, loc)
}

// EndExclusive is the day after EndDate, for sources that want it.
func (w When) EndExclusive() string {
	e, err := time.Parse(time.DateOnly, w.EndDate)
	if err != nil {
		return w.EndDate
	}
	return e.AddDate(0, 0, 1).Format(time.DateOnly)
}

// Timed returns a timed span.
func Timed(start, end time.Time) When { return When{Start: start.UTC(), End: end.UTC()} }

// Move moves the start by ds and the end by de; all-day spans move by
// whole days.
func (w When) Move(ds, de time.Duration, loc *time.Location) When {
	if !w.AllDay {
		return Timed(w.Start.Add(ds), w.End.Add(de))
	}
	days := func(d time.Duration) int { return int(math.Round(d.Hours() / 24)) }
	s, _ := time.ParseInLocation(time.DateOnly, w.StartDate, loc)
	e, _ := time.ParseInLocation(time.DateOnly, w.EndDate, loc)
	s, e = s.AddDate(0, 0, days(ds)), e.AddDate(0, 0, days(de))
	if e.Before(s) {
		e = s
	}
	nw, _ := Days(s.Format(time.DateOnly), e.Format(time.DateOnly), loc)
	return nw
}

// Change kinds recorded with each event, for Store.Updates.
const (
	ChangeNew     = "new"     // first seen
	ChangeUpdated = "updated" // any field changed
	ChangeDeleted = "deleted" // deleted or cancelled at the source
)

// Event is one event, or one occurrence of a recurring event.
type Event struct {
	// ID is <account ID>/<native ID>.
	ID         string
	AccountID  string
	CalendarID string
	NativeID   string
	// SeriesID groups the occurrences of a recurring event; "" otherwise.
	SeriesID string
	// Recurrence is the series' rule (RRULE without the prefix), if known.
	Recurrence string

	Title       string
	Description string
	Location    string
	// URL is a link attached to the event; MeetingURL the video call's.
	URL        string
	MeetingURL string
	When       When
	Status     string
	// Free marks events that do not block time (transparent).
	Free bool

	Attendees []Attendee
	// MyResponse is the user's answer to the invitation, "" when the user
	// is not an attendee (their own event without guests).
	MyResponse string

	CreatedAt time.Time
	UpdatedAt time.Time

	Deleted bool

	// ChangeSeq orders changes; ChangeKind says which happened last.
	ChangeSeq  int64
	ChangeKind string
}

// Organizer returns the organizer among the attendees, if listed.
func (e Event) Organizer() (Attendee, bool) {
	for _, a := range e.Attendees {
		if a.Organizer {
			return a, true
		}
	}
	return Attendee{}, false
}

// Recurring reports whether the event is an occurrence of a series.
func (e Event) Recurring() bool { return e.SeriesID != "" }

// CalendarID builds a calendar ID.
func CalendarID(accountID, native string) string { //nolint:revive // named like EventID and todo.ListID
	return sources.CollectionID(accountID, "calendars", native)
}

// EventID builds an event ID.
func EventID(accountID, native string) string { return sources.ItemID(accountID, native) }

// ParsedID is a namespaced account, calendar or event ID split into its
// parts.
type ParsedID struct {
	Source, Alias string
	// Calendar or Event is set for calendar and event IDs.
	Calendar, Event string
}

// ParseID splits an account, calendar or event ID.
func ParseID(id string) (ParsedID, error) {
	p, err := sources.ParseID(id, "calendars")
	return ParsedID{Source: p.Source, Alias: p.Alias, Calendar: p.Collection, Event: p.Item}, err
}

// MyResponseOf is the user's answer to an invitation: the response of the
// attendee marked Self, "" when the user is not listed.
func MyResponseOf(as []Attendee) string {
	for _, a := range as {
		if a.Self {
			if a.Response == "" {
				return ResponseNeedsAction
			}
			return a.Response
		}
	}
	return ""
}
