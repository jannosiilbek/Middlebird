package event

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("TZ", "Europe/Tallinn") // before connector.UserZone reads it
	os.Exit(m.Run())
}

// replies are what the fake operations answer, by name.
var replies = map[string]string{
	"calendar_get_event": `{"event":{"id":"gcal:work/e1","title":"Demo Council board","start":"2026-11-05T10:00:00+02:00","end":"2026-11-05T11:00:00+02:00",
		"description":"Q3 numbers","recurring":true,"recurrence":"FREQ=MONTHLY","calendar_id":"gcal:work/cals/primary","calendar":"Work",
		"organizer":{"email":"me@work.example","self":true},
		"attendees":[{"email":"me@work.example","self":true},{"email":"avery@council.example","name":"Avery"}]}}`,
	"calendar_list_accounts": `{"accounts":[
		{"account":"gcal:work","name":"me@work.example","source_title":"Google Calendar","state":"ok","capabilities":{"invite":true},
		 "calendars":[{"id":"gcal:work/cals/primary","title":"Work","writable":true},{"id":"gcal:work/cals/team","title":"Team","writable":true},{"id":"gcal:work/cals/holidays","title":"Holidays"}]},
		{"account":"applecal:icloud","name":"iCloud","source_title":"Apple Calendar","state":"ok","capabilities":{"invite":false},
		 "calendars":[{"id":"applecal:icloud/calendars/home","title":"Home","writable":true}]}]}`,
}

// assistant is the agent the tool works for.
type assistant struct{}

func (assistant) Info() agents.Info { return agents.Info{Name: "assistant"} }

func run(t *testing.T) (*agents.Run, map[string][]map[string]any) {
	t.Helper()
	calls := map[string][]map[string]any{}
	ops := &api.Ops{}
	ops.Bind(func(_ context.Context, c api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		if c.Name != "agent:assistant" {
			return nil, fmt.Errorf("called as %s", c.Name)
		}
		var in map[string]any
		_ = json.Unmarshal(args, &in)
		calls[name] = append(calls[name], in)
		return json.RawMessage(replies[name]), nil
	}, nil)
	r := agents.NewRun(ops, nil, nil, assistant{}, nil)
	r.Started = time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)
	return r, calls
}

// write has the model write event f for req in r, with what the runtime
// reads of its subject.
func write(t *testing.T, r *agents.Run, req agents.Request, f Fields) (Draft, agents.Seen, error) {
	ctx := t.Context()
	seen, err := r.See(ctx, req.Subject)
	if err != nil {
		return Draft{}, seen, err
	}
	in, _ := json.Marshal(f)
	v, err := Tool(r, agents.Case{Request: req, Seen: seen}).Run(ctx, in)
	d, _ := v.(Draft)
	return d, seen, err
}

// onScreen is what is on screen with event f open in the editor.
func onScreen(f any) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"page": "calendar", "event": f})
	return b
}

// A saved event: the tool reads it as saved; what the model may not
// change (the repeat rule, the account) stays.
func TestRewriteASavedEvent(t *testing.T) {
	ans := Fields{Title: " Demo Council board call ", Start: "2026-11-06T10:00", End: "2026-11-06T11:00", Description: "Agenda:\n- Q3 numbers",
		Calendar: "applecal:icloud/calendars/home", Guests: []string{"avery@council.example", "Robin <robin@council.example>", "nope"}, Recurrence: "FREQ=DAILY"}
	r, calls := run(t)
	req := agents.Request{Subject: agents.Subject{EventID: "gcal:work/e1"}, Text: "Move it to Friday and invite Robin"}
	d, seen, err := write(t, r, req, ans)
	if err != nil {
		t.Fatal(err)
	}
	want := Fields{Title: "Demo Council board call", Start: "2026-11-06T10:00", End: "2026-11-06T11:00", Description: "Agenda:\n- Q3 numbers",
		Calendar: "gcal:work/cals/primary", Guests: []string{"avery@council.example", "robin@council.example"}, Recurrence: "FREQ=MONTHLY"}
	if fmt.Sprint(d.Fields) != fmt.Sprint(want) {
		t.Fatalf("draft =\n%+v\nwant\n%+v", d.Fields, want)
	}
	if seen.Event["id"] != "gcal:work/e1" || calls["calendar_get_event"][0]["event_id"] != "gcal:work/e1" {
		t.Fatalf("seen %+v, calls = %v", seen, calls)
	}

	// The event the user edits on screen wins over the saved one.
	current := Fields{Title: "Demo Council board", Start: "2026-11-05T10:00", End: "2026-11-05T11:00", Calendar: "gcal:work/cals/team", Guests: []string{"avery@council.example"}}
	r, _ = run(t)
	req.Current = onScreen(current)
	if d, _, err = write(t, r, req, Fields{Title: "Demo Council board", Start: "x"}); err != nil || d.Calendar != "gcal:work/cals/team" || d.Start != "2026-11-05T10:00" {
		t.Fatalf("on screen = %+v, %v", d, err)
	}
}

// For a new event the tool takes what is on screen as it was; a time that
// does not parse, or ends before it starts, is mended, and guests stay off
// a calendar that cannot invite.
func TestWriteANewEvent(t *testing.T) {
	screen := Fields{Title: "", Start: "2026-11-03T12:00", End: "2026-11-03T13:00", Calendar: "applecal:icloud/calendars/home", Guests: []string{}}
	cases := []struct {
		name string
		ans  Fields
		want Fields
	}{
		{"moved and renamed",
			Fields{Title: "Lunch with Robin", Start: "2026-11-04T12:30", End: "2026-11-04T12:00", Calendar: "gcal:work/cals/team", Recurrence: "RRULE:FREQ=WEEKLY"},
			Fields{Title: "Lunch with Robin", Start: "2026-11-04T12:30", End: "2026-11-04T13:30", Calendar: "gcal:work/cals/team", Guests: []string{}, Recurrence: "FREQ=WEEKLY"}},
		{"all day",
			Fields{Title: "Offsite", AllDay: true, Start: "2026-11-04", End: "2026-11-05", Calendar: "gcal:work/cals/holidays"},
			Fields{Title: "Offsite", AllDay: true, Start: "2026-11-04", End: "2026-11-05", Calendar: "applecal:icloud/calendars/home", Guests: []string{}}},
		{"bad time, no invites on iCloud",
			Fields{Title: "Call", Start: "tomorrow", End: "", Calendar: "applecal:icloud/calendars/home", Guests: []string{"robin@council.example"}},
			Fields{Title: "Call", Start: "2026-11-03T12:00", End: "2026-11-03T13:00", Calendar: "applecal:icloud/calendars/home", Guests: []string{}}},
	}
	for _, c := range cases {
		r, calls := run(t)
		d, seen, err := write(t, r, agents.Request{Text: "x", Current: onScreen(screen)}, c.ans)
		if err != nil || fmt.Sprint(d.Fields) != fmt.Sprint(c.want) {
			t.Errorf("%s: draft =\n%+v\nwant\n%+v (%v)", c.name, d.Fields, c.want, err)
		}
		if seen.Event != nil || len(calls["calendar_get_event"]) != 0 {
			t.Errorf("%s: seen = %+v", c.name, seen)
		}
	}

	// Without an event editor on screen, or with one that holds no event,
	// the tool refuses.
	r, _ := run(t)
	if _, _, err := write(t, r, agents.Request{Text: "x", Current: json.RawMessage(`{"page":"calendar"}`)}, screen); err == nil || !strings.Contains(err.Error(), "no event editor") {
		t.Fatalf("no event: %v", err)
	}
	if _, _, err := write(t, r, agents.Request{Text: "x", Current: onScreen("Friday")}, screen); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("not an event: %v", err)
	}
}
