package calendar

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/calendar"
)

// fakeSource is an in-memory calendar app.
type fakeSource struct {
	name    string
	caps    calendar.Capabilities
	acct    calendar.Account
	n       int
	updates int
}

func (f *fakeSource) Name() string                        { return f.name }
func (f *fakeSource) Title() string                       { return "Fake " + f.name }
func (f *fakeSource) Capabilities() calendar.Capabilities { return f.caps }
func (f *fakeSource) Delete(context.Context, calendar.Event, string) error {
	return nil
}

func (f *fakeSource) Status(context.Context) []calendar.AccountStatus {
	return []calendar.AccountStatus{{Account: f.acct, State: calendar.AccountOK}}
}

func (f *fakeSource) Create(_ context.Context, cal calendar.Calendar, in calendar.Fields) (calendar.Event, error) {
	f.n++
	native := fmt.Sprintf("e%d", f.n)
	return calendar.Event{ID: calendar.EventID(f.acct.ID, native), AccountID: f.acct.ID, CalendarID: cal.ID, NativeID: native,
		Title: in.Title, When: in.When, Location: in.Location}, nil
}

func (f *fakeSource) Update(_ context.Context, e calendar.Event, c calendar.Changes, _ string) (calendar.Event, error) {
	f.updates++
	if c.Title != nil {
		e.Title = *c.Title
	}
	if c.When != nil {
		e.When = *c.When
	}
	return e, nil
}

func setup(t *testing.T) (*Connector, *calendar.Store) {
	t.Helper()
	ctx := context.Background()
	s, err := calendar.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Loc, _ = time.LoadLocation("Europe/Tallinn")
	c := New()
	c.store.Set(s)
	c.now = func() time.Time { return time.Date(2026, 10, 26, 6, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { _ = c.Stop(ctx) })
	apple := &fakeSource{name: "applecal", caps: calendar.Capabilities{URL: true}, acct: calendar.Account{ID: "applecal:icloud", Source: "applecal", Alias: "icloud", Name: "iCloud"}}
	goog := &fakeSource{name: "gcal", caps: calendar.Capabilities{Invite: true, Respond: true}, acct: calendar.Account{ID: "gcal:work", Source: "gcal", Alias: "work", Name: "me@work.example"}}
	colors := map[string]string{"applecal": "#ff3b30", "gcal": "#4285f4"}
	for _, src := range []*fakeSource{apple, goog} {
		calendar.Registry.Register(src)
		t.Cleanup(func() { calendar.Registry.Unregister(src) })
		_ = s.PutAccount(ctx, src.acct)
		_ = s.ReplaceCalendars(ctx, src.acct.ID, []calendar.Calendar{{ID: calendar.CalendarID(src.acct.ID, "home"), AccountID: src.acct.ID, NativeID: "home",
			Title: "Home", Color: colors[src.name], Default: true, Writable: true}})
	}
	return c, s
}

func TestCreateListFree(t *testing.T) {
	ctx := context.Background()
	c, s := setup(t)
	// Without a calendar, events go to Apple Calendar's default.
	out, _, err := c.createEvent(ctx, CreateEventInput{Title: "Lunch", Start: "2026-10-26T12:00"})
	if err != nil || out.Event.CalendarID != "applecal:icloud/calendars/home" || out.Event.End != "2026-10-26T13:00:00+02:00" {
		t.Fatalf("create = %+v %v", out.Event, err)
	}
	// Apple Calendar cannot invite.
	if _, _, err := c.createEvent(ctx, CreateEventInput{Title: "x", Start: "2026-10-27T12:00", Attendees: []string{"a@b.c"}}); err == nil || !strings.Contains(err.Error(), "invite") {
		t.Errorf("invite on apple = %v", err)
	}
	// Titles repeat across accounts: account narrows.
	if _, _, err := c.createEvent(ctx, CreateEventInput{Title: "x", Start: "2026-10-27", Calendar: "Home"}); err == nil {
		t.Error("ambiguous calendar accepted")
	}
	g, _, err := c.createEvent(ctx, CreateEventInput{Title: "Offsite", Start: "2026-10-27", End: "2026-10-28", Calendar: "Home", Account: "work", Attendees: []string{"a@b.c"}})
	if err != nil || !g.Event.AllDay || g.Event.End != "2026-10-28" {
		t.Fatalf("all-day = %+v %v", g.Event, err)
	}
	list, _, err := c.listEvents(ctx, ListEventsInput{})
	if err != nil || len(list.Events) != 2 || list.Events[0].Title != "Lunch" {
		t.Fatalf("list = %+v %v", list, err)
	}
	// Each event carries its calendar's colour, for clients that draw it.
	if list.Events[0].Color != "#ff3b30" || list.Events[1].Color != "#4285f4" {
		t.Errorf("colours = %q, %q", list.Events[0].Color, list.Events[1].Color)
	}
	// Moving keeps the length.
	start := "2026-10-26T15:00"
	up, _, err := c.updateEvent(ctx, UpdateEventInput{EventID: out.Event.ID, Start: &start})
	if err != nil || up.Event.End != "2026-10-26T16:00:00+02:00" {
		t.Errorf("move = %+v %v", up.Event, err)
	}
	free, _, err := c.findFreeTime(ctx, FindFreeTimeInput{Range: Range{After: "2026-10-26", Before: "2026-10-27"}, Minutes: 60})
	if err != nil || len(free.Free) != 2 || free.Free[0].End != "2026-10-26T15:00:00+02:00" {
		t.Errorf("free = %+v %v", free, err)
	}
	if _, _, err := c.deleteEvent(ctx, DeleteEventInput{EventID: out.Event.ID}); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.GetEvent(ctx, out.Event.ID); !e.Deleted {
		t.Error("not deleted in index")
	}
}

func TestCollectionScope(t *testing.T) {
	c, s := setup(t)
	ctx := api.WithCaller(t.Context(), api.Caller{Scopes: []string{"gcal:read", "gcal:write"}})
	event, _, err := c.createEvent(ctx, CreateEventInput{Title: "Meeting", Start: "2026-10-27", Calendar: "Home"})
	if err != nil || event.Event.CalendarID != calendar.CalendarID("gcal:work", "home") {
		t.Fatalf("scoped create by shared title: %+v, %v", event, err)
	}
	events, _, err := c.listEvents(ctx, ListEventsInput{Calendars: []string{"Home"}})
	if err != nil || len(events.Events) != 1 || events.Events[0].ID != event.Event.ID {
		t.Fatalf("scoped read by shared title: %+v, %v", events, err)
	}
	apple := calendar.CalendarID("applecal:icloud", "home")
	if _, _, err := c.listEvents(ctx, ListEventsInput{Calendars: []string{apple}}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("hidden calendar by ID: %v", err)
	}
	other := calendar.Account{ID: "gcal:other", Source: "gcal", Alias: "other"}
	if err := s.PutAccount(ctx, other); err != nil {
		t.Fatal(err)
	}
	id := calendar.CalendarID(other.ID, "home")
	if err := s.ReplaceCalendars(ctx, other.ID, []calendar.Calendar{{ID: id, NativeID: "home", Title: "Home", Writable: true}}); err != nil {
		t.Fatal(err)
	}
	_, _, err = c.createEvent(ctx, CreateEventInput{Title: "Wrong account", Start: "2026-10-27", Account: "work", Calendar: id})
	if api.KindOf(err) != api.KindNotFound {
		t.Errorf("account conflicts with calendar ID: %v", err)
	}
	if _, _, err := c.updateEvent(ctx, UpdateEventInput{EventID: event.Event.ID, Calendar: &id}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("move outside event account: %v", err)
	}
	src, _ := calendar.Registry.Lookup("gcal")
	if f := src.(*fakeSource); f.n != 1 || f.updates != 0 {
		t.Fatalf("out-of-selection requests reached fake source: %d creates, %d updates", f.n, f.updates)
	}
}

func TestSeriesCannotSwitchAllDay(t *testing.T) {
	ctx := context.Background()
	c, s := setup(t)
	start := time.Date(2026, 10, 26, 10, 0, 0, 0, s.Loc)
	e, err := s.PutEvent(ctx, calendar.Event{ID: calendar.EventID("applecal:icloud", "s1"), AccountID: "applecal:icloud", CalendarID: "applecal:icloud/calendars/home",
		NativeID: "s1", SeriesID: "applecal:icloud/s", Title: "Standup", When: calendar.When{Start: start, End: start.Add(time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	src, _ := calendar.Registry.Lookup("applecal")
	apple := src.(*fakeSource)
	day := "2026-10-26"
	_, _, err = c.updateEvent(ctx, UpdateEventInput{EventID: e.ID, Start: &day, Scope: calendar.SpanSeries})
	if err == nil || !strings.Contains(err.Error(), "all-day and timed") || apple.updates != 0 {
		t.Errorf("series to all-day = %v, %d update(s)", err, apple.updates)
	}
}
