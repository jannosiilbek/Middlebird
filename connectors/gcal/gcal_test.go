package gcal

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	gc "google.golang.org/api/calendar/v3"

	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

var now = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

// newFake is the tests' account me@work.example: a weekly meeting with one
// occurrence, a holiday and a working location, and two calendars of
// others.
func newFake() *Fake {
	f := NewFake("me@work.example")
	f.cals = append(f.cals, &gc.CalendarListEntry{Id: "holidays", Summary: "Holidays", AccessRole: "reader"}, &gc.CalendarListEntry{Id: "boss", Summary: "Boss", AccessRole: "freeBusyReader"})
	f.events = map[string]*gc.Event{
		"m1": {Id: "m1", Summary: "Sync", Recurrence: []string{"RRULE:FREQ=WEEKLY"}, Start: &gc.EventDateTime{DateTime: "2026-10-26T09:00:00Z"}, End: &gc.EventDateTime{DateTime: "2026-10-26T09:30:00Z"}},
		"m1_20261026T090000Z": {Id: "m1_20261026T090000Z", RecurringEventId: "m1", Summary: "Sync", Status: "confirmed",
			Start: &gc.EventDateTime{DateTime: "2026-10-26T09:00:00Z"}, End: &gc.EventDateTime{DateTime: "2026-10-26T09:30:00Z"},
			Attendees: []*gc.EventAttendee{{Email: "boss@x.example", Organizer: true, ResponseStatus: "accepted"}, {Email: "me@work.example", Self: true, ResponseStatus: "needsAction"}}},
		"a1":  {Id: "a1", Summary: "Holiday", Start: &gc.EventDateTime{Date: "2026-10-30"}, End: &gc.EventDateTime{Date: "2026-11-02"}, Transparency: "transparent"},
		"wl1": {Id: "wl1", EventType: "workingLocation", Start: &gc.EventDateTime{Date: "2026-10-27"}, End: &gc.EventDateTime{Date: "2026-10-28"}},
	}
	return f
}

func newTest(t *testing.T, fake *Fake, scopes []string) (*Connector, *calendar.Store) {
	t.Helper()
	ctx := context.Background()
	sec := secrets.NewMemory()
	_ = sec.Set(google.SecretClient, `{"client_id":"id","client_secret":"s"}`)
	_ = sec.Set(google.SecretTokenPfx+"work", `{"refresh_token":"r"}`)
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@work.example", LoginAt: now, Scopes: scopes}})
	_ = sec.Set(google.SecretAccounts, string(b))
	s, err := calendar.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Loc = time.UTC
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
	waitFor(t, "sync", func() bool { return state(c) == calendar.AccountOK })
	cals, _ := s.Calendars(ctx, "gcal:work")
	if len(cals) != 2 || !cals[0].Default || !cals[0].Writable || cals[1].Writable {
		t.Fatalf("calendars = %+v", cals)
	}
	sync, err := s.GetEvent(ctx, "gcal:work/m1_20261026T090000Z")
	if err != nil || sync.SeriesID != "gcal:work/m1" || sync.Recurrence != "FREQ=WEEKLY" || sync.MyResponse != calendar.ResponseNeedsAction {
		t.Fatalf("sync = %+v %v", sync, err)
	}
	if o, _ := sync.Organizer(); o.Email != "boss@x.example" {
		t.Errorf("organizer = %+v", o)
	}
	hol, _ := s.GetEvent(ctx, "gcal:work/a1")
	if !hol.Free || hol.When.StartDate != "2026-10-30" || hol.When.EndDate != "2026-11-01" {
		t.Errorf("holiday = %+v", hol)
	}
	if _, err := s.GetEvent(ctx, "gcal:work/wl1"); err == nil {
		t.Error("working location indexed")
	}

	// Answering sends the guest list with the user's entry changed.
	yes := calendar.ResponseAccepted
	if _, err := c.Update(ctx, sync, calendar.Changes{Response: &yes}, calendar.SpanThis); err != nil {
		t.Fatal(err)
	}
	p := fake.patches[len(fake.patches)-1]
	if len(p.Attendees) != 2 || p.Attendees[1].ResponseStatus != "accepted" || fake.sends[len(fake.sends)-1] != "all" {
		t.Errorf("answer patch = %+v %v", p.Attendees, fake.sends)
	}

	// A series move patches the series and returns the renamed occurrence.
	nw := sync.When.Move(time.Hour, time.Hour, time.UTC)
	fake.mu.Lock() // the connector syncs meanwhile
	fake.events["m1_20261026T100000Z"] = &gc.Event{Id: "m1_20261026T100000Z", RecurringEventId: "m1", Start: &gc.EventDateTime{DateTime: "2026-10-26T10:00:00Z"}, End: &gc.EventDateTime{DateTime: "2026-10-26T10:30:00Z"}}
	fake.mu.Unlock()
	got, err := c.Update(ctx, sync, calendar.Changes{When: &nw}, calendar.SpanSeries)
	if err != nil || got.NativeID != "m1_20261026T100000Z" {
		t.Fatalf("series move = %+v %v", got, err)
	}
	if p := fake.patches[len(fake.patches)-1]; p.Start.DateTime != "2026-10-26T10:00:00Z" {
		t.Errorf("series patch start = %+v", p.Start)
	}

	// Creating a recurring event returns its first occurrence.
	cal, _ := s.GetCalendar(ctx, "gcal:work/calendars/me@work.example")
	start := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	ne, err := c.Create(ctx, cal, calendar.Fields{Title: "Weekly", When: calendar.Timed(start, start.Add(time.Hour)), Recurrence: "FREQ=WEEKLY;COUNT=2"})
	if err != nil || ne.NativeID != "n1_20261102T080000Z" || ne.SeriesID != "gcal:work/n1" || fake.sends[len(fake.sends)-1] != "none" {
		t.Errorf("create = %+v %v %v", ne, err, fake.sends)
	}
	if err := c.Delete(ctx, ne, calendar.SpanSeries); err != nil {
		t.Error(err)
	}
	fake.mu.Lock()
	e, ok := fake.events["n1"]
	fake.mu.Unlock()
	if !ok || e.Status != "cancelled" {
		t.Error("series not cancelled")
	}
}

func TestScopeMissing(t *testing.T) {
	c, _ := newTest(t, newFake(), []string{google.ScopeGmail, google.ScopeTasks})
	waitFor(t, "not granted", func() bool { return state(c) == calendar.AccountAuthError })
}

func TestRestartKeepsSeriesRules(t *testing.T) {
	ctx := context.Background()
	s, err := calendar.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Loc = time.UTC
	c := New()
	c.store = s
	occ := newFake().events["m1_20261026T090000Z"]
	// Synced before the restart, with the rule learnt.
	before := &acctState{rules: map[string]string{"m1": "FREQ=WEEKLY"}}
	if err := s.SyncEvents(ctx, []calendar.Event{c.event("gcal:work", "me@work.example", occ, before)}); err != nil {
		t.Fatal(err)
	}
	stored, _ := s.GetEvent(ctx, "gcal:work/m1_20261026T090000Z")
	// After the restart the rule comes from the index, so syncing the
	// occurrence again changes nothing.
	after := &acctState{rules: map[string]string{}}
	if err := after.seed(ctx, s, "gcal:work"); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncEvents(ctx, []calendar.Event{c.event("gcal:work", "me@work.example", occ, after)}); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetEvent(ctx, stored.ID); again.Recurrence != "FREQ=WEEKLY" || again.ChangeSeq != stored.ChangeSeq {
		t.Errorf("after restart = %q seq %d, was seq %d", again.Recurrence, again.ChangeSeq, stored.ChangeSeq)
	}
}
