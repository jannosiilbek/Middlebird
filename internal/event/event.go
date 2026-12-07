// Package event is the assistant's event work: the user's instructions
// for calendar events (the Events guide) and the tool that writes the
// event open in the editor (screen_set_event) as the user asks: moved,
// renamed, with an agenda, a free slot or the people they name. The tool
// checks the event against what the user's calendars can hold; the user
// reviews it and saves it.
package event

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// Name is the event guide's name.
const Name = "event"

// ToolName is the name of the tool that writes the event on screen.
const ToolName = "screen_set_event"

//go:embed instructions.md
var instructions string

//go:embed tool.md
var description string

// notesChars bounds an event's description.
const notesChars = 4000

// Guide is the user's instructions for calendar events.
var Guide = agents.Guide{
	Name:    Name,
	Title:   "Events",
	About:   "How you want calendar events: the assistant follows it whenever it writes or changes an event.",
	Default: instructions,
}

// Fields are what the user edits of an event, as calendar_create_event
// takes them.
type Fields struct {
	Title       string   `json:"title" jsonschema:"The event's title."`
	AllDay      bool     `json:"all_day" jsonschema:"True for an all-day event."`
	Start       string   `json:"start" jsonschema:"Start: YYYY-MM-DDTHH:MM in the user's time zone, or YYYY-MM-DD for an all-day event."`
	End         string   `json:"end" jsonschema:"End in the same form; for an all-day event the last day, included."`
	Location    string   `json:"location" jsonschema:"Where it is; empty for nowhere."`
	Description string   `json:"description" jsonschema:"Its notes, plain text."`
	Calendar    string   `json:"calendar" jsonschema:"ID of the calendar it is in (calendar_list_accounts)."`
	Guests      []string `json:"guests" jsonschema:"Guests' email addresses."`
	Recurrence  string   `json:"recurrence" jsonschema:"Repeat rule as an iCalendar RRULE, e.g. FREQ=WEEKLY;BYDAY=MO; empty when it does not repeat."`
	Free        bool     `json:"free" jsonschema:"True if it does not block the user's time."`
}

// Draft is the event as the agent rewrote it, not saved.
type Draft struct {
	Fields
}

// --- what the agent reads (the operations' output, as much as it needs) ---

// saved is the saved event, as calendar_get_event returns it.
type saved struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Start       string     `json:"start"`
	End         string     `json:"end"`
	AllDay      bool       `json:"all_day"`
	Location    string     `json:"location,omitempty"`
	Description string     `json:"description,omitempty"`
	MeetingURL  string     `json:"meeting_url,omitempty"`
	MyResponse  string     `json:"my_response,omitempty"`
	Recurring   bool       `json:"recurring"`
	Recurrence  string     `json:"recurrence,omitempty"`
	CalendarID  string     `json:"calendar_id"`
	Calendar    string     `json:"calendar"`
	Free        bool       `json:"free,omitempty"`
	Organizer   *attendee  `json:"organizer,omitempty"`
	Attendees   []attendee `json:"attendees,omitempty"`
}

type attendee struct {
	Name     string `json:"name,omitempty"`
	Email    string `json:"email,omitempty"`
	Response string `json:"response,omitempty"`
	Self     bool   `json:"self,omitempty"`
}

type account struct {
	Account      string `json:"account"`
	Name         string `json:"name"`
	SourceTitle  string `json:"source_title"`
	State        string `json:"state"`
	Capabilities struct {
		Invite bool `json:"invite"`
	} `json:"capabilities"`
	Calendars []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Writable bool   `json:"writable"`
	} `json:"calendars"`
}

// Tool is the tool that writes the event on screen, for case c in run r.
func Tool(r *agents.Run, c agents.Case) agents.LocalTool {
	return agents.LocalTool{
		Name: ToolName, Description: strings.TrimSpace(description), Input: agents.AnswerSchema[Fields](),
		Run: func(ctx context.Context, in json.RawMessage) (any, error) {
			var screen struct {
				Event json.RawMessage `json:"event"`
			}
			if len(c.Current) > 0 {
				_ = json.Unmarshal(c.Current, &screen) // the runtime checked it is an object
			}
			if len(screen.Event) == 0 && c.Seen.Event == nil {
				return nil, errors.New("no event editor is open: to create an event call calendar_create_event, to change one calendar_update_event (both wait for the user)")
			}
			var x Fields
			if err := json.Unmarshal(in, &x); err != nil {
				return nil, fmt.Errorf("reading the event: %w", err)
			}
			return check(ctx, r, c, screen.Event, x)
		},
	}
}

// check is the event x the model wrote, for case c with the event current
// on screen, checked against what the calendars can hold; what it got
// wrong stays as on screen.
func check(ctx context.Context, r *agents.Run, c agents.Case, current json.RawMessage, x Fields) (Draft, error) {
	var ev *saved
	var was Fields
	if c.Seen.Event != nil {
		ev = &saved{}
		b, _ := json.Marshal(c.Seen.Event)
		if err := json.Unmarshal(b, ev); err != nil {
			return Draft{}, err
		}
		was = fieldsOf(*ev)
	}
	if len(current) > 0 && string(current) != "null" {
		if err := json.Unmarshal(current, &was); err != nil {
			return Draft{}, api.Invalid("on_screen.event is not an event: %v", err)
		}
	}
	cals, err := writable(ctx, r)
	if err != nil {
		return Draft{}, err
	}
	return finish(x, was, ev != nil, cals), nil
}

// writable are the calendars an event can be in, by ID, each with whether
// it can invite guests.
func writable(ctx context.Context, r *agents.Run) (map[string]bool, error) {
	var out struct {
		Accounts []account `json:"accounts"`
	}
	if err := r.Call(ctx, "calendar_list_accounts", map[string]any{}, &out); err != nil {
		return nil, err
	}
	cals := map[string]bool{}
	for _, a := range out.Accounts {
		for _, c := range a.Calendars {
			if c.Writable && a.State == "ok" {
				cals[c.ID] = a.Capabilities.Invite
			}
		}
	}
	return cals, nil
}

// fieldsOf is a saved event as the user edits it.
func fieldsOf(e saved) Fields {
	f := Fields{Title: e.Title, AllDay: e.AllDay, Start: e.Start, End: e.End, Location: e.Location, Description: e.Description,
		Calendar: e.CalendarID, Guests: []string{}, Recurrence: e.Recurrence, Free: e.Free}
	if !e.AllDay {
		f.Start, f.End = local(e.Start), local(e.End)
	}
	for _, a := range e.Attendees {
		if !a.Self && a.Email != "" && (e.Organizer == nil || a.Email != e.Organizer.Email) {
			f.Guests = append(f.Guests, a.Email)
		}
	}
	return f
}

// local is an RFC 3339 time as YYYY-MM-DDTHH:MM in the user's time zone,
// or s as it is when it is not one.
func local(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.In(connector.UserZone()).Format(minute)
}

const (
	day    = "2006-01-02"
	minute = "2006-01-02T15:04"
)

// finish is a checked against what the calendars cals can hold, for the
// event was on screen (saved when saved).
func finish(a Fields, was Fields, saved bool, cals map[string]bool) Draft {
	f := Fields{
		Title:       connector.Clip(strings.TrimSpace(a.Title), 300),
		Location:    connector.Clip(strings.TrimSpace(a.Location), 500),
		Description: connector.Clip(strings.TrimSpace(a.Description), notesChars),
		Free:        a.Free,
		Calendar:    was.Calendar,
		Recurrence:  strings.TrimPrefix(strings.TrimSpace(a.Recurrence), "RRULE:"),
	}
	if _, ok := cals[a.Calendar]; ok && (!saved || sameAccount(a.Calendar, was.Calendar)) {
		f.Calendar = a.Calendar
	}
	if saved { // a saved event's repeat rule does not change here
		f.Recurrence = was.Recurrence
	}
	f.AllDay, f.Start, f.End = span(a, was)
	f.Guests = []string{}
	for _, s := range a.Guests {
		if addr, err := mail.ParseAddress(strings.TrimSpace(s)); err == nil && !slices.Contains(f.Guests, addr.Address) {
			f.Guests = append(f.Guests, addr.Address)
		}
	}
	if !cals[f.Calendar] {
		f.Guests = was.Guests // the calendar cannot invite: keep what is on screen
	}
	if f.Guests == nil {
		f.Guests = []string{}
	}
	return Draft{Fields: f}
}

// sameAccount reports whether calendars a and b are of one account (an
// event moves only within its account); calendar IDs start with it.
func sameAccount(a, b string) bool {
	acct := func(id string) string { x, _, _ := strings.Cut(id, "/"); return x }
	return acct(a) == acct(b)
}

// span is the answer's time when it parses, ends after it starts and is
// in the form all_day asks for; else the time on screen.
func span(a, was Fields) (bool, string, string) {
	layout := minute
	if a.AllDay {
		layout = day
	}
	zone := connector.UserZone()
	s, err1 := time.ParseInLocation(layout, a.Start, zone)
	e, err2 := time.ParseInLocation(layout, cmp.Or(a.End, a.Start), zone)
	switch {
	case err1 != nil || err2 != nil:
		return was.AllDay, was.Start, was.End
	case a.AllDay && e.Before(s):
		e = s
	case !a.AllDay && !e.After(s):
		e = s.Add(time.Hour)
	}
	return a.AllDay, s.Format(layout), e.Format(layout)
}
