package calendar

import (
	"context"
	"testing"
	"time"
)

var tallinn, _ = time.LoadLocation("Europe/Tallinn")

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, tallinn)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.Loc = tallinn
	s.now = func() time.Time { return at("2026-10-25 12:00") }
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ev(id, title string, w When, attendees ...Attendee) Event {
	return Event{ID: "gcal:work/" + id, AccountID: "gcal:work", CalendarID: "gcal:work/calendars/primary", NativeID: id, Title: title, When: w, Attendees: attendees}
}

func ids(es []Event) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.NativeID)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEventsQueryAndFeed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	day, _ := Days("2026-10-27", "2026-10-28", tallinn)
	events := []Event{
		ev("a", "Standup", Timed(at("2026-10-26 09:00"), at("2026-10-26 09:15")), Attendee{Email: "Mari@Example.com", Name: "Mari Maasikas"}),
		ev("b", "Offsite", day),
		ev("c", "Dentist", Timed(at("2026-10-26 14:00"), at("2026-10-26 15:00"))),
		ev("d", "Declined sync", Timed(at("2026-10-26 10:00"), at("2026-10-26 11:00")), Attendee{Email: "boss@example.com", Organizer: true}),
	}
	events[3].MyResponse = ResponseDeclined
	if err := s.ReplaceEvents(ctx, "gcal:work/calendars/primary", at("2026-01-01 00:00"), at("2027-01-01 00:00"), events); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Events(ctx, EventQuery{After: at("2026-10-26 00:00"), Before: at("2026-10-29 00:00")})
	if err != nil || !eq(ids(got), []string{"a", "c", "b"}) {
		t.Fatalf("range = %v %v", ids(got), err)
	}
	if got[2].When.StartDate != "2026-10-27" || got[2].When.EndDate != "2026-10-28" || !got[2].When.AllDay {
		t.Errorf("all-day = %+v", got[2].When)
	}
	got, _, _ = s.Events(ctx, EventQuery{Emails: []string{"mari@example.com"}})
	if !eq(ids(got), []string{"a"}) || got[0].Attendees[0].Email != "mari@example.com" {
		t.Errorf("by email = %v", got)
	}
	got, _, _ = s.Events(ctx, EventQuery{Text: "maasik"})
	if !eq(ids(got), []string{"a"}) {
		t.Errorf("text = %v", ids(got))
	}
	got, _, _ = s.Events(ctx, EventQuery{IncludeDeclined: true, Order: OrderStartDesc, Limit: 2})
	if !eq(ids(got), []string{"b", "c"}) {
		t.Errorf("desc = %v", ids(got))
	}

	_, cur, _, _ := s.Updates(ctx, UpdatesQuery{})
	// Unchanged content keeps its sequence; a removed event is a tombstone.
	if err := s.ReplaceEvents(ctx, "gcal:work/calendars/primary", at("2026-01-01 00:00"), at("2027-01-01 00:00"), events[:3]); err != nil {
		t.Fatal(err)
	}
	ch, _, _, err := s.Updates(ctx, UpdatesQuery{Cursor: cur})
	if err != nil || len(ch) != 1 || ch[0].NativeID != "d" || ch[0].ChangeKind != ChangeDeleted {
		t.Fatalf("updates = %+v %v", ch, err)
	}

	busy, err := s.Busy(ctx, EventQuery{}, at("2026-10-26 00:00"), at("2026-10-27 00:00"))
	if err != nil || len(busy) != 2 {
		t.Fatalf("busy = %v %v", busy, err)
	}
	free := FreeSlots(busy, at("2026-10-26 00:00"), at("2026-10-27 00:00"), 30*time.Minute, 9*60, 18*60, tallinn)
	want := []Span{{at("2026-10-26 09:15"), at("2026-10-26 14:00")}, {at("2026-10-26 15:00"), at("2026-10-26 18:00")}}
	if len(free) != 2 || !free[0].Start.Equal(want[0].Start) || !free[1].End.Equal(want[1].End) {
		t.Errorf("free = %v", free)
	}
}

func TestShiftAndDays(t *testing.T) {
	w, _ := Days("2026-10-30", "2026-10-31", tallinn)
	if w.EndExclusive() != "2026-11-01" {
		t.Errorf("exclusive = %s", w.EndExclusive())
	}
	s := w.Move(72*time.Hour, 72*time.Hour, tallinn)
	if s.StartDate != "2026-11-02" || s.EndDate != "2026-11-03" {
		t.Errorf("shift = %+v", s)
	}
	x, _ := DaysExclusive("2026-10-30", "2026-10-31", tallinn)
	if x.EndDate != "2026-10-30" {
		t.Errorf("exclusive in = %+v", x)
	}
	if _, err := ParseID("gcal:work/calendars/abc@group.calendar.google.com"); err != nil {
		t.Error(err)
	}
}
