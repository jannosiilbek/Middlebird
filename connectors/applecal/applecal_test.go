package applecal

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/ekit"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// fakeKit is an in-memory EventKit.
type fakeKit struct {
	mu     sync.Mutex
	status string
	snap   snapshot
	saved  []saveRequest
}

func (k *fakeKit) Status() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.status, nil
}

func (k *fakeKit) Authorize() (string, error) { return k.Status() }

func (k *fakeKit) Snapshot(window) (snapshot, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.snap
	s.Events = append([]ekEvent(nil), s.Events...)
	return s, nil
}

func (k *fakeKit) Save(req saveRequest) (ekEvent, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.saved = append(k.saved, req)
	e := ekEvent{ID: req.ID, Calendar: "C1", Start: req.Start, End: req.End}
	if e.ID == "" {
		e.ID = "NEW:1"
	}
	if req.Title != nil {
		e.Title = *req.Title
	}
	return e, nil
}

func (k *fakeKit) Get(r eventRef) (ekEvent, error) {
	return ekEvent{ID: r.ID, Calendar: "C1", Recurring: true, Occurrence: r.Occurrence, Start: r.Occurrence, End: r.Occurrence}, nil
}

func (k *fakeKit) Delete(eventRef) error { return nil }

func newTest(t *testing.T, k *fakeKit) (*Connector, *calendar.Store) {
	t.Helper()
	ctx := context.Background()
	s, err := calendar.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sec := secrets.NewMemory()
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@work.example"}})
	_ = sec.Set(google.SecretAccounts, string(b))
	c := New()
	c.log, c.kit, c.store, c.secrets = slog.New(slog.DiscardHandler), k, s, sec
	c.now = func() time.Time { return time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC) }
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

func TestSyncAndSave(t *testing.T) {
	ctx := context.Background()
	k := &fakeKit{status: ekit.StatusFull, snap: snapshot{
		Sources: []ekit.Source{{ID: "S1", Title: "iCloud", Type: "caldav"}, {ID: "S2", Title: "me@work.example", Type: "caldav"}},
		Calendars: []ekCalendar{{ID: "C1", Title: "Home", Source: "S1", Default: true, Writable: true},
			{ID: "C2", Title: "Work", Source: "S2", Writable: true}},
		Events: []ekEvent{
			{ID: "E:1", Calendar: "C1", Title: "Dentist", Start: "2026-10-26T12:00:00Z", End: "2026-10-26T13:00:00Z",
				Attendees: []ekAttendee{{Email: "Me@cloud.example", Self: true, Response: "tentative"}, {Email: "doc@x.example", Organizer: true}}},
			{ID: "E:2", Calendar: "C1", Title: "Gym", Recurring: true, Occurrence: "2026-10-27T06:00:00Z", Start: "2026-10-27T06:00:00Z", End: "2026-10-27T07:00:00Z", RRule: "FREQ=WEEKLY"},
			{ID: "E:3", Calendar: "C1", Title: "Trip", AllDay: true, StartDate: "2026-10-30", EndDate: "2026-11-01"},
			{ID: "W:1", Calendar: "C2", Title: "Work thing", Start: "2026-10-26T08:00:00Z", End: "2026-10-26T09:00:00Z"},
		},
	}}
	c, s := newTest(t, k)
	waitFor(t, "sync", func() bool { return c.Status(ctx)[0].State == calendar.AccountOK })
	// The Google account Middlebird reads directly is left out.
	if as, _ := s.Accounts(ctx); len(as) != 1 || as[0].ID != "applecal:icloud" {
		t.Fatalf("accounts = %+v", as)
	}
	evs, _, _ := s.Events(ctx, calendar.EventQuery{IncludeDeclined: true})
	if len(evs) != 3 {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].MyResponse != calendar.ResponseTentative || evs[0].Attendees[0].Email != "me@cloud.example" {
		t.Errorf("dentist = %+v", evs[0])
	}
	gym := evs[1]
	if !gym.Recurring() || gym.Recurrence != "FREQ=WEEKLY" || gym.SeriesID == gym.ID {
		t.Errorf("gym = %+v", gym)
	}
	if id, occ, _ := splitNative(gym.NativeID); id != "E:2" || occ != "2026-10-27T06:00:00Z" {
		t.Errorf("native = %q %q", id, occ)
	}
	if trip := evs[2]; !trip.When.AllDay || trip.When.EndDate != "2026-11-01" {
		t.Errorf("trip = %+v", trip.When)
	}

	// A series move shifts start and end and returns this occurrence.
	nw := gym.When.Move(time.Hour, 2*time.Hour, s.Loc)
	got, err := c.Update(ctx, gym, calendar.Changes{When: &nw}, calendar.SpanSeries)
	if err != nil {
		t.Fatal(err)
	}
	req := k.saved[len(k.saved)-1]
	if req.Span != calendar.SpanSeries || *req.Shift != 3600 || *req.ShiftEnd != 7200 || req.Occurrence != "2026-10-27T06:00:00Z" {
		t.Errorf("save = %+v", req)
	}
	if _, occ, _ := splitNative(got.NativeID); occ != "2026-10-27T07:00:00Z" {
		t.Errorf("moved occurrence = %q", occ)
	}
	if _, err := c.Create(ctx, calendar.Calendar{NativeID: "C1"}, calendar.Fields{Title: "New", When: calendar.Timed(time.Now(), time.Now().Add(time.Hour))}); err != nil {
		t.Error(err)
	}
}

func TestGoogleCopySkipped(t *testing.T) {
	ctx := context.Background()
	k := &fakeKit{status: ekit.StatusFull, snap: snapshot{
		Sources:   []ekit.Source{{ID: "S1", Title: "iCloud", Type: "caldav"}, {ID: "G", Title: "Google", Type: "caldav"}},
		Calendars: []ekCalendar{{ID: "C1", Title: "Home", Source: "S1", Writable: true}, {ID: "GC", Title: "Work cal", Source: "G", Default: true, Writable: true}},
	}}
	c, s := newTest(t, k)
	_ = s.PutAccount(ctx, calendar.Account{ID: "gcal:work", Source: "gcal", Alias: "work", Name: "me@work.example"})
	_ = s.ReplaceCalendars(ctx, "gcal:work", []calendar.Calendar{{ID: "gcal:work/calendars/me@work.example", AccountID: "gcal:work", NativeID: "me@work.example", Title: "Work cal", Default: true, Writable: true}})
	notifyChanged()
	waitFor(t, "skip", func() bool { return c.DefaultCalendarID(ctx) == "gcal:work/calendars/me@work.example" })
	if as, _ := s.Accounts(ctx); len(as) != 2 {
		t.Errorf("accounts = %+v", as)
	}
}

func TestDenied(t *testing.T) {
	c, _ := newTest(t, &fakeKit{status: "denied"})
	waitFor(t, "denied", func() bool { return c.Status(context.Background())[0].State == calendar.AccountAuthError })
	if _, err := c.Create(context.Background(), calendar.Calendar{}, calendar.Fields{Title: "x"}); err == nil {
		t.Error("created without access")
	}
}
