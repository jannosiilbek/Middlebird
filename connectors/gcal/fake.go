package gcal

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	gc "google.golang.org/api/calendar/v3"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

// NewFake returns the account of address, with its primary calendar.
func NewFake(address string) *Fake {
	return &Fake{address: address, now: clock.Now, cals: []*gc.CalendarListEntry{{Id: address, Summary: address, Primary: true, AccessRole: "owner", BackgroundColor: "#4285f4"}},
		events: map[string]*gc.Event{}, calOf: map[string]string{}}
}

// stamp is a time as Google Calendar writes it.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Event is an event to put in a fake calendar (see Fake.AddEvent).
type Event struct {
	Title       string
	Start, End  time.Time
	Location    string
	Description string
	// Attendees are email addresses; the first organises it.
	Attendees []string
}

// AddEvent adds e to the primary calendar and returns its ID.
func (f *Fake) AddEvent(e Event) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("e%d", f.n)
	ev := &gc.Event{Id: id, Summary: e.Title, Location: e.Location, Description: e.Description, Status: "confirmed", Updated: stamp(f.now()),
		Start: &gc.EventDateTime{DateTime: e.Start.UTC().Format(time.RFC3339)}, End: &gc.EventDateTime{DateTime: e.End.UTC().Format(time.RFC3339)}}
	for i, a := range e.Attendees {
		ev.Attendees = append(ev.Attendees, &gc.EventAttendee{Email: a, Organizer: i == 0, ResponseStatus: "accepted"})
	}
	if len(ev.Attendees) > 0 {
		ev.Attendees = append(ev.Attendees, &gc.EventAttendee{Email: f.address, Self: true, ResponseStatus: "needsAction"})
	}
	f.events[id] = ev
	return id
}

// wrote is the write of event e (kind create, update or delete) for the
// hooks, which are told once the account is unlocked.
func wrote(kind string, e *gc.Event) googlefake.Write {
	return googlefake.Write{Kind: kind, ID: e.Id, Title: e.Summary}
}

// Fake is an in-memory Google Calendar account, the Calendar API of
// Middlebird's tests and simulator (see Connector.UseFakes): its own primary
// calendar, which holds the events, and calendars of others. Its Hooks
// are told every event Middlebird writes. A deleted event stays as cancelled,
// as Google keeps it for incremental syncs.
type Fake struct {
	googlefake.Hooks
	address string
	now     func() time.Time

	cals    []*gc.CalendarListEntry
	n       int
	mu      sync.Mutex
	events  map[string]*gc.Event // by ID, instances included
	calOf   map[string]string    // the calendar of each event that is not in the primary one, by ID
	patches []*gc.Event
	sends   []string
}

// Calendars implements the Google Calendar API (api).
func (f *Fake) Calendars(context.Context) ([]*gc.CalendarListEntry, error) {
	if err := f.Check("Calendars"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cals), nil
}

// Events implements the Google Calendar API (api): the single events of
// calendar cal that overlap timeMin..timeMax (RFC 3339, either may be
// empty), and with updatedMin only those changed since, cancelled ones
// included.
func (f *Fake) Events(_ context.Context, cal, timeMin, timeMax, updatedMin string) ([]*gc.Event, error) {
	if err := f.Check("Events"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	from, _ := time.Parse(time.RFC3339, timeMin)
	to, _ := time.Parse(time.RFC3339, timeMax)
	since, _ := time.Parse(time.RFC3339, updatedMin)
	var out []*gc.Event
	for _, id := range slices.Sorted(maps.Keys(f.events)) {
		e := f.events[id]
		if f.calendarOf(id) != cal || len(e.Recurrence) > 0 {
			continue
		}
		if updatedMin == "" && e.Status == "cancelled" {
			continue
		}
		if up, _ := time.Parse(time.RFC3339, e.Updated); updatedMin != "" && up.Before(since) {
			continue
		}
		start, _ := time.Parse(time.RFC3339, e.Start.DateTime)
		end, _ := time.Parse(time.RFC3339, e.End.DateTime)
		if (!to.IsZero() && !start.Before(to)) || (!from.IsZero() && !end.IsZero() && !end.After(from)) {
			continue
		}
		c := *e
		out = append(out, &c)
	}
	return out, nil
}

// calendarOf is the calendar of event id: the primary one unless it moved.
func (f *Fake) calendarOf(id string) string {
	if c, ok := f.calOf[id]; ok {
		return c
	}
	return f.address
}

// live is the event id, unless it is missing or cancelled.
func (f *Fake) live(id string) (*gc.Event, error) {
	e, ok := f.events[id]
	if !ok || e.Status == "cancelled" {
		return nil, googlefake.ErrNotFound
	}
	return e, nil
}

// Get implements the Google Calendar API (api).
func (f *Fake) Get(_ context.Context, _, id string) (*gc.Event, error) {
	if err := f.Check("Get"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.live(id)
	if err != nil {
		return nil, err
	}
	c := *e
	return &c, nil
}

// Insert implements the Google Calendar API (api).
func (f *Fake) Insert(_ context.Context, cal string, e *gc.Event, send string) (*gc.Event, error) {
	if err := f.Check("Insert"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.sends = append(f.sends, send)
	f.n++
	c := *e
	c.Id, c.Status, c.Updated = fmt.Sprintf("n%d", f.n), "confirmed", stamp(f.now())
	f.events[c.Id], f.calOf[c.Id] = &c, cal
	if len(e.Recurrence) > 0 {
		in := c
		in.Recurrence, in.RecurringEventId = nil, c.Id
		in.Id = c.Id + "_" + strings.NewReplacer("-", "", ":", "").Replace(e.Start.DateTime[:19]) + "Z"
		f.events[in.Id], f.calOf[in.Id] = &in, cal
	}
	w := wrote(googlefake.WriteCreate, &c)
	f.mu.Unlock()
	f.Wrote(w)
	return &c, nil
}

// Patch implements the Google Calendar API (api): the patch's fields
// replace the event's, and its NullFields clear theirs.
func (f *Fake) Patch(_ context.Context, _, id string, p *gc.Event, send string) (*gc.Event, error) {
	if err := f.Check("Patch"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	e, err := f.live(id)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.patches, f.sends = append(f.patches, p), append(f.sends, send)
	b, _ := json.Marshal(p)
	_ = json.Unmarshal(b, e)
	for _, field := range p.NullFields {
		switch field {
		case "Attendees":
			e.Attendees = nil
		case "Location":
			e.Location = ""
		case "Description":
			e.Description = ""
		case "Recurrence":
			e.Recurrence = nil
		}
	}
	e.Updated = stamp(f.now())
	c, w := *e, wrote(googlefake.WriteUpdate, e)
	f.mu.Unlock()
	f.Wrote(w)
	return &c, nil
}

// Move implements the Google Calendar API (api): the event moves to
// calendar dest.
func (f *Fake) Move(_ context.Context, _, id, dest, send string) (*gc.Event, error) {
	if err := f.Check("Move"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	e, err := f.live(id)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.sends = append(f.sends, send)
	f.calOf[id], e.Updated = dest, stamp(f.now())
	c, w := *e, wrote(googlefake.WriteUpdate, e)
	f.mu.Unlock()
	f.Wrote(w)
	return &c, nil
}

// Delete implements the Google Calendar API (api): the event stays, as
// cancelled.
func (f *Fake) Delete(_ context.Context, _, id, send string) error {
	if err := f.Check("Delete"); err != nil {
		return err
	}
	f.mu.Lock()
	e, err := f.live(id)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	f.sends = append(f.sends, send)
	e.Status, e.Updated = "cancelled", stamp(f.now())
	w := wrote(googlefake.WriteDelete, e)
	f.mu.Unlock()
	f.Wrote(w)
	return nil
}
