package calendar

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// --- wire types ---

// AttendeeInfo is an attendee or organizer in tool output.
type AttendeeInfo struct {
	Email     string `json:"email,omitempty" jsonschema:"Email address."`
	Name      string `json:"name,omitempty" jsonschema:"Name as the calendar has it."`
	Response  string `json:"response,omitempty" jsonschema:"Their answer: accepted, declined, tentative or needs_action."`
	Optional  bool   `json:"optional,omitempty" jsonschema:"True for optional attendees."`
	Self      bool   `json:"self,omitempty" jsonschema:"True for the user's own entry."`
	ContactID string `json:"contact_id,omitempty" jsonschema:"The contact this address belongs to (see contacts_get_contact); pass it as contact to calendar_list_events or to the inbox tools."`
	Contact   string `json:"contact,omitempty" jsonschema:"That contact's name."`
}

// EventInfo describes an event in tool output.
type EventInfo struct {
	ID          string `json:"id" jsonschema:"Event ID, unique across Middlebird; each occurrence of a recurring event has its own. Pass it as event_id to the other calendar tools."`
	Title       string `json:"title" jsonschema:"The event's title."`
	Start       string `json:"start" jsonschema:"Start: RFC 3339 with the user's UTC offset, or YYYY-MM-DD for all-day events."`
	End         string `json:"end" jsonschema:"End: RFC 3339 with the user's UTC offset, or for all-day events the last day (YYYY-MM-DD, included)."`
	AllDay      bool   `json:"all_day" jsonschema:"True for all-day events."`
	Location    string `json:"location,omitempty" jsonschema:"Where the event is."`
	Description string `json:"description,omitempty" jsonschema:"The event's description (shortened in lists; calendar_get_event has all of it)."`
	URL         string `json:"url,omitempty" jsonschema:"Link attached to the event."`
	MeetingURL  string `json:"meeting_url,omitempty" jsonschema:"Video call link (Google Meet and the like)."`
	Status      string `json:"status" jsonschema:"confirmed or tentative."`
	Free        bool   `json:"free,omitempty" jsonschema:"True if the event does not block the user's time."`
	MyResponse  string `json:"my_response,omitempty" jsonschema:"The user's answer to the invitation: accepted, declined, tentative or needs_action. Omitted when the user is not invited (their own event without guests)."`
	Recurring   bool   `json:"recurring" jsonschema:"True for an occurrence of a recurring event."`
	SeriesID    string `json:"series_id,omitempty" jsonschema:"Groups the occurrences of a recurring event."`
	Recurrence  string `json:"recurrence,omitempty" jsonschema:"The series' repeat rule (iCalendar RRULE), where known."`
	CalendarID  string `json:"calendar_id" jsonschema:"ID of the event's calendar."`
	Calendar    string `json:"calendar" jsonschema:"Title of the event's calendar."`
	Color       string `json:"color,omitempty" jsonschema:"The event's colour as #rrggbb: its calendar's colour, where the calendar app has one."`
	Account     string `json:"account" jsonschema:"Account ID, e.g. applecal:icloud or gcal:work."`
	Source      string `json:"source" jsonschema:"Calendar app: applecal (Apple Calendar) or gcal (Google Calendar)."`

	Organizer     *AttendeeInfo  `json:"organizer,omitempty" jsonschema:"Who organises the event, when it has guests."`
	Attendees     []AttendeeInfo `json:"attendees,omitempty" jsonschema:"Guests (up to 10 in lists; calendar_get_event has everyone)."`
	AttendeeCount int            `json:"attendee_count,omitempty" jsonschema:"How many guests the event has."`
	CreatedAt     string         `json:"created_at,omitempty" jsonschema:"When the event was created, RFC 3339 in UTC."`
	UpdatedAt     string         `json:"updated_at,omitempty" jsonschema:"When the event last changed, RFC 3339 in UTC."`
}

// CalendarInfo describes a calendar in tool output.
type CalendarInfo struct { //nolint:revive // named like EventInfo and AccountInfo
	ID       string `json:"id" jsonschema:"Calendar ID. Pass it (or the title) as calendar to the other calendar tools."`
	Title    string `json:"title" jsonschema:"The calendar's title."`
	Color    string `json:"color,omitempty" jsonschema:"Its colour, #rrggbb."`
	Default  bool   `json:"default" jsonschema:"True for the account's default calendar for new events."`
	Writable bool   `json:"writable" jsonschema:"False for calendars the user can only read (holidays, subscriptions, shared calendars)."`
}

// CapabilitiesInfo says what a source can do.
type CapabilitiesInfo struct {
	Invite  bool `json:"invite" jsonschema:"True if Middlebird can invite guests (the calendar app emails them)."`
	Respond bool `json:"respond" jsonschema:"True if Middlebird can accept or decline invitations for the user."`
	URL     bool `json:"url" jsonschema:"True if events have a link field."`
}

// AccountInfo describes an account in tool output.
type AccountInfo struct {
	Source       string           `json:"source" jsonschema:"Calendar app: applecal or gcal."`
	SourceTitle  string           `json:"source_title" jsonschema:"The calendar app's name, e.g. Google Calendar."`
	Account      string           `json:"account" jsonschema:"Account ID, e.g. applecal:icloud or gcal:work. Pass it (or its alias) as account to the other tools."`
	Alias        string           `json:"alias" jsonschema:"Account alias, the part after the colon."`
	Name         string           `json:"name" jsonschema:"The account as the user knows it: an email address or the app's account name."`
	State        string           `json:"state" jsonschema:"starting: connecting; ok: synced and following changes; auth_error: access was denied or revoked, see detail for what the user must do; error: other problem, see detail (Middlebird retries); not_logged_in: in the index but no longer connected."`
	Detail       string           `json:"detail" jsonschema:"Human-readable explanation of the state."`
	LastSyncedAt string           `json:"last_synced_at,omitempty" jsonschema:"When Middlebird last synced the account, RFC 3339 in UTC."`
	Capabilities CapabilitiesInfo `json:"capabilities" jsonschema:"What Middlebird can do in this calendar app beyond the basics."`
	Calendars    []CalendarInfo   `json:"calendars" jsonschema:"The account's calendars, default first."`
}

// UpdateInfo is one change in calendar_get_updates output.
type UpdateInfo struct {
	Change string    `json:"change" jsonschema:"new, updated or deleted (deleted also covers cancelled)."`
	Event  EventInfo `json:"event" jsonschema:"The event as it is now (as it was last seen, for deleted events)."`
}

// SpanInfo is a stretch of time.
type SpanInfo struct {
	Start   string `json:"start" jsonschema:"Start, RFC 3339 with the user's UTC offset."`
	End     string `json:"end" jsonschema:"End, RFC 3339 with the user's UTC offset."`
	Minutes int    `json:"minutes" jsonschema:"Length in minutes."`
}

// --- inputs and outputs ---

// ListAccountsInput is the input of calendar_list_accounts.
type ListAccountsInput struct {
	Sources []string `json:"sources,omitempty" jsonschema:"Only these calendar apps. Omit for all your token may read."`
}

// ListAccountsOutput is the output of calendar_list_accounts.
type ListAccountsOutput struct {
	TimeZone string        `json:"time_zone" jsonschema:"The user's time zone (IANA name), which times without an offset are read in."`
	Accounts []AccountInfo `json:"accounts" jsonschema:"Accounts per calendar app, with their calendars."`
}

// Filters select events in calendar_list_events, calendar_find_free_time
// and calendar_get_updates.
type Filters struct {
	Sources  []string `json:"sources,omitempty" jsonschema:"Only these calendar apps: applecal, gcal. Omit for every one your token may read."`
	Accounts []string `json:"accounts,omitempty" jsonschema:"Only these accounts, by ID (gcal:work) or alias (work)."`
}

// Range is a time window.
type Range struct {
	After  string `json:"after,omitempty" jsonschema:"Only events still going on at or after this time (RFC 3339, 2026-10-31T09:00 in the user's time zone, or a date for its start)."`
	Before string `json:"before,omitempty" jsonschema:"Only events starting before this time (same formats; a date means the start of that day, so pass tomorrow for everything up to today)."`
}

// ListEventsInput is the input of calendar_list_events.
type ListEventsInput struct {
	Filters
	Range
	Calendars       []string `json:"calendars,omitempty" jsonschema:"Only these calendars, by ID or title."`
	Query           string   `json:"query,omitempty" jsonschema:"Words to find in title, description, location and attendee names and addresses; every word must match as a word prefix, accents ignored."`
	Contact         string   `json:"contact,omitempty" jsonschema:"Only events this contact is invited to or organises: a contact ID, name, phone or email (all of the contact's known addresses count)."`
	IncludeDeclined bool     `json:"include_declined,omitempty" jsonschema:"Also list events the user declined."`
	Order           string   `json:"order,omitempty" jsonschema:"start (default): earliest first; start_desc: latest first (e.g. the last meeting with someone); relevance: best query match first."`
	Limit           int      `json:"limit,omitempty" jsonschema:"Maximum events to return, 1 to 200. Default 50."`
	connector.Page
}

// ListEventsOutput is the output of calendar_list_events.
type ListEventsOutput struct {
	Events []EventInfo `json:"events" jsonschema:"Matching events."`
	connector.NextPage
}

// GetEventInput is the input of calendar_get_event.
type GetEventInput struct {
	EventID string `json:"event_id" jsonschema:"ID of the event."`
}

// EventOutput is the output of calendar_get_event and the tools that change
// one event.
type EventOutput struct {
	Event EventInfo `json:"event" jsonschema:"The event as the calendar app has it."`
}

// GetUpdatesInput is the input of calendar_get_updates.
type GetUpdatesInput struct {
	Filters
	connector.Follow
	Limit int `json:"limit,omitempty" jsonschema:"Maximum changes to return, 1 to 500. Default 100."`
}

// GetUpdatesOutput is the output of calendar_get_updates.
type GetUpdatesOutput struct {
	Updates []UpdateInfo `json:"updates" jsonschema:"Changes since the cursor, oldest first; an event appears once per call with its latest state."`
	connector.Followed
}

// FindFreeTimeInput is the input of calendar_find_free_time.
type FindFreeTimeInput struct {
	Filters
	Range
	Calendars       []string `json:"calendars,omitempty" jsonschema:"Only count events in these calendars, by ID or title. Omit for all."`
	Minutes         int      `json:"minutes,omitempty" jsonschema:"Shortest free slot worth listing, in minutes. Default 30."`
	DayStart        string   `json:"day_start,omitempty" jsonschema:"Earliest time of day for slots, HH:MM in the user's time zone. Default 09:00."`
	DayEnd          string   `json:"day_end,omitempty" jsonschema:"Latest time of day for slots, HH:MM in the user's time zone. Default 18:00."`
	IncludeWeekends bool     `json:"include_weekends,omitempty" jsonschema:"Also look on Saturdays and Sundays."`
}

// FindFreeTimeOutput is the output of calendar_find_free_time.
type FindFreeTimeOutput struct {
	Free []SpanInfo `json:"free" jsonschema:"Open slots, earliest first."`
	Busy []SpanInfo `json:"busy" jsonschema:"Blocked time in the range (merged; declined and free events do not count)."`
}

// CreateEventInput is the input of calendar_create_event.
type CreateEventInput struct {
	Title       string   `json:"title" jsonschema:"The event's title."`
	Start       string   `json:"start" jsonschema:"Start: 2026-10-31T09:00 (the user's time zone) or RFC 3339; a date (2026-10-31) makes an all-day event."`
	End         string   `json:"end,omitempty" jsonschema:"End, in the same form as start; for all-day events the last day (included). Default: one hour after start, or the same day."`
	Location    string   `json:"location,omitempty" jsonschema:"Where the event is."`
	Description string   `json:"description,omitempty" jsonschema:"Notes or agenda."`
	URL         string   `json:"url,omitempty" jsonschema:"A link to attach, where the calendar app supports it (Apple Calendar); otherwise put it in description."`
	Calendar    string   `json:"calendar,omitempty" jsonschema:"Calendar to put the event in, by ID or title. Omit for the user's default calendar."`
	Account     string   `json:"account,omitempty" jsonschema:"Account (ID or alias) whose calendar to use: narrows calendar by title, or picks that account's default calendar."`
	Attendees   []string `json:"attendees,omitempty" jsonschema:"Email addresses to invite (Google Calendar). Google emails them an invitation."`
	Recurrence  string   `json:"recurrence,omitempty" jsonschema:"Repeat rule as an iCalendar RRULE, e.g. FREQ=WEEKLY;BYDAY=MO or FREQ=DAILY;COUNT=5."`
	Free        bool     `json:"free,omitempty" jsonschema:"Show the time as free instead of busy."`
}

// UpdateEventInput is the input of calendar_update_event.
type UpdateEventInput struct {
	EventID     string    `json:"event_id" jsonschema:"ID of the event (occurrence) to change."`
	Scope       string    `json:"scope,omitempty" jsonschema:"For recurring events: this (default) changes only this occurrence; series changes every occurrence (new times move each one by the same amount, and its occurrences get new IDs; the result has this occurrence's new ID)."`
	Title       *string   `json:"title,omitempty" jsonschema:"New title."`
	Start       *string   `json:"start,omitempty" jsonschema:"New start (same forms as in calendar_create_event). Without end, the event keeps its length."`
	End         *string   `json:"end,omitempty" jsonschema:"New end (same forms as start). Without start, the event keeps its start."`
	Location    *string   `json:"location,omitempty" jsonschema:"New location; empty clears it."`
	Description *string   `json:"description,omitempty" jsonschema:"New description, replacing the old one; empty clears it."`
	URL         *string   `json:"url,omitempty" jsonschema:"New link (Apple Calendar); empty clears it."`
	Attendees   *[]string `json:"attendees,omitempty" jsonschema:"New guest list as email addresses, replacing the old one (Google Calendar; Google emails added and removed guests)."`
	Free        *bool     `json:"free,omitempty" jsonschema:"true shows the time as free, false as busy."`
	Response    *string   `json:"response,omitempty" jsonschema:"Answer the invitation for the user: accepted, declined or tentative (Google Calendar; the organiser is told)."`
	Calendar    *string   `json:"calendar,omitempty" jsonschema:"Move the event to this calendar of the same account, by ID or title."`
}

// DeleteEventInput is the input of calendar_delete_event.
type DeleteEventInput struct {
	EventID string `json:"event_id" jsonschema:"ID of the event (occurrence) to delete."`
	Scope   string `json:"scope,omitempty" jsonschema:"For recurring events: this (default) deletes only this occurrence; series deletes every occurrence."`
}

// DeleteEventOutput is the output of calendar_delete_event.
type DeleteEventOutput struct {
	Deleted EventInfo `json:"deleted" jsonschema:"The event as it was before it was deleted."`
}

// --- tool definitions ---

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	read := func(t api.Operation) api.Operation { return t.WithAnyOf(domain.Scopes("read")...) }
	write := func(t api.Operation) api.Operation { return t.WithAnyOf(domain.Scopes("write")...) }
	local := "Reads Middlebird's local index of the user's calendars, which Middlebird keeps in sync, so it is fast and contacts nobody. "
	live := "The change is made in the calendar app right away (and syncs to the user's devices); Middlebird's index is updated with the result. "
	sourceEnum := api.Enum("sources", calendar.SourceOrder...)
	scope := api.Enum("scope", calendar.SpanThis, calendar.SpanSeries)
	return []api.Operation{
		read(api.New(api.Spec{
			Name:  "calendar_list_accounts",
			Route: "GET /v1/calendar/accounts",
			Title: "List calendar apps, accounts and calendars",
			Description: "Lists the user's calendar apps (Apple Calendar, Google Calendar), each account with its connection state and what Middlebird can do there, " +
				"and its calendars (default first, read-only ones marked), plus the user's time zone. Call it first to learn calendar names and IDs, and when other " +
				"calendar tools return nothing or fail: its detail says when the user has to grant access or log in again. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[ListAccountsInput](sourceEnum),
			Scope:  ScopeRead,
		}, c.listAccounts)),

		read(api.New(api.Spec{
			Name:  "calendar_list_events",
			Route: "GET /v1/calendar/events",
			Title: "List or search events",
			Description: "Lists the user's events across every calendar app, earliest first; without after, before, query or contact it lists what is coming up from now. " +
				"after/before select events overlapping that window (after=<today>, before=<tomorrow> for today's agenda). Filter by sources, accounts, calendars, " +
				"or contact to find meetings with someone (they are invited or organise; order=start_desc for the most recent first). With query, finds events whose title, " +
				"description, location or attendees contain the words. Declined events are left out unless include_declined is true. " +
				"Attendees carry contact_id when Middlebird knows who they are. Results are paged with cursor. " + local,
			Effect: api.Read(false),
			Input: api.Schema[ListEventsInput](api.Refine(sourceEnum, api.Bounds("limit", 1, 200, 50),
				api.Enum("order", calendar.OrderStart, calendar.OrderStartDesc, calendar.OrderRelevance))),
			Scope: ScopeRead,
		}, c.listEvents)),

		read(api.New(api.Spec{
			Name:  "calendar_get_event",
			Route: "GET /v1/calendar/events/{event_id}",
			Title: "Get event",
			Description: "Returns one event with its full description, every attendee with their answer (linked to people where Middlebird knows them), meeting link and repeat rule. " +
				"Fails if the event_id is unknown; deleted events are returned with their last known content. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[GetEventInput](api.Required("event_id")),
			Scope:  ScopeRead,
		}, c.getEvent)),

		read(api.New(api.Spec{
			Name:  "calendar_find_free_time",
			Route: "GET /v1/calendar/free-time",
			Title: "Find free time",
			Description: "Finds open slots of at least minutes (default 30) between after and before (default: now to seven days ahead), within day_start and day_end " +
				"(default 09:00 to 18:00, the user's time zone) on weekdays, across the user's calendars or the ones named. Busy time is every event that blocks time; " +
				"declined events and events marked free do not count. Only the user's own calendars are known, not other people's. " + local,
			Effect: api.Read(false),
			Input: api.Schema[FindFreeTimeInput](api.Refine(sourceEnum, api.Bounds("minutes", 5, 1440, 30),
				api.Describe("after", "Look for free time from this time (RFC 3339, 2026-10-31T09:00 in the user's time zone, or a date for its start). Default now."),
				api.Describe("before", "Look for free time until this time (same forms; a date means the start of that day). Default seven days after after."))),
			Scope: ScopeRead,
		}, c.findFreeTime)),

		read(api.New(api.Spec{
			Name:  "calendar_get_updates",
			Route: "GET /v1/calendar/updates",
			Title: "Get calendar updates",
			Description: "Returns events created, changed, cancelled or deleted in any calendar app since the previous call, for agents that follow the user's calendar " +
				"(new invitations arrive as new events with my_response needs_action). " + connector.FollowHow +
				"Middlebird picks up changes from Apple Calendar within seconds and from Google Calendar within about a minute. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[GetUpdatesInput](api.Refine(sourceEnum, api.Bounds("limit", 1, 500, 100))),
			Scope:  ScopeRead,
		}, c.getUpdates)),

		write(api.New(api.Spec{
			Name:  "calendar_create_event",
			Route: "POST /v1/calendar/events",
			Title: "Create event",
			Description: "Creates an event with a title and start, and optionally end, location, description, link, guests, a repeat rule or free time. A date as start makes " +
				"an all-day event. Without calendar it goes to the user's default calendar: Apple Calendar's default when it is connected (also when that is one of their Google calendars), otherwise the first connected account's. " +
				"Name a calendar by title or ID to choose another; pass account when titles repeat across accounts. Guests can only be invited in Google calendars, " +
				"and Google emails them, so only invite people the user asked for. Fails, before changing anything, when the calendar app cannot store what was given. " + live,
			Effect: api.Write(false, false),
			Input:  api.Schema[CreateEventInput](api.Required("title", "start")),
			Scope:  ScopeWrite,
		}, c.createEvent)),

		write(api.New(api.Spec{
			Name:  "calendar_update_event",
			Route: "PATCH /v1/calendar/events/{event_id}",
			Title: "Update or answer event",
			Description: "Changes an event's title, times, location, description, link, guests or free/busy, moves it to another calendar of the same account, or answers an " +
				"invitation for the user with response (accepted, declined, tentative; Google Calendar). Only the fields given change; pass an empty string to clear location, " +
				"description or url. For a recurring event, scope says whether only this occurrence (default) or the whole series changes. Changing guests or times of an " +
				"event with guests makes Google email them. " + live,
			Effect: api.Write(true, true),
			Input: api.Schema[UpdateEventInput](api.Refine(api.Required("event_id"), scope,
				api.Enum("response", calendar.ResponseAccepted, calendar.ResponseDeclined, calendar.ResponseTentative))),
			Scope: ScopeWrite,
		}, c.updateEvent)),

		write(api.New(api.Spec{
			Name:  "calendar_delete_event",
			Route: "DELETE /v1/calendar/events/{event_id}",
			Title: "Delete event",
			Description: "Deletes an event from its calendar app; for a recurring event only this occurrence unless scope is series. Deleting an event the user organises " +
				"with guests cancels it for them (Google emails them); for an invitation from someone else, decline it with calendar_update_event instead. " +
				"Only delete when the user asked for it. Returns the event as it was. " + live,
			Effect: api.Write(true, true),
			Input:  api.Schema[DeleteEventInput](api.Refine(api.Required("event_id"), scope)),
			Scope:  ScopeWrite,
		}, c.deleteEvent)),
	}
}

// --- conversion ---

// namer resolves calendar titles and attendee people for output.
type namer struct {
	ctx    context.Context
	s      *calendar.Store
	people *messaging.Store
	cals   map[string]calendar.Calendar
	who    map[string]messaging.HandlePerson
}

func newNamer(ctx context.Context, s *calendar.Store, people *messaging.Store, events ...calendar.Event) *namer {
	n := &namer{ctx: ctx, s: s, people: people, cals: map[string]calendar.Calendar{}, who: map[string]messaging.HandlePerson{}}
	n.learn(events)
	return n
}

// learn looks up the people behind the events' attendees in one query.
func (n *namer) learn(events []calendar.Event) {
	if n.people == nil {
		return
	}
	var emails []string
	for _, e := range events {
		for _, a := range e.Attendees {
			if _, ok := n.who[a.Email]; !ok && a.Email != "" {
				emails = append(emails, a.Email)
			}
		}
	}
	if found, err := n.people.PeopleByEmail(n.ctx, emails); err == nil {
		for k, v := range found {
			n.who[k] = v
		}
	}
}

// calendar looks up an event's calendar once per output.
func (n *namer) calendar(id string) calendar.Calendar {
	if c, ok := n.cals[id]; ok {
		return c
	}
	c, _ := n.s.GetCalendar(n.ctx, id)
	n.cals[id] = c
	return c
}

func (n *namer) attendee(a calendar.Attendee) AttendeeInfo {
	p := AttendeeInfo{Email: a.Email, Name: a.Name, Response: a.Response, Optional: a.Optional, Self: a.Self}
	if hp, ok := n.who[a.Email]; ok {
		p.ContactID, p.Contact = hp.ID, hp.Name
	}
	return p
}

func (n *namer) local(t time.Time) string { return t.In(n.s.Loc).Format(time.RFC3339) }

// maxListAttendees bounds the guests shown per event in lists.
const (
	maxListAttendees   = 10
	maxListDescription = 300
)

// info renders an event; full keeps the whole description and guest list.
func (n *namer) info(e calendar.Event, full bool) EventInfo {
	p, _ := calendar.ParseID(e.AccountID)
	cal := n.calendar(e.CalendarID)
	ei := EventInfo{
		ID: e.ID, Title: e.Title, AllDay: e.When.AllDay, Location: e.Location, Description: e.Description, URL: e.URL, MeetingURL: e.MeetingURL,
		Status: e.Status, Free: e.Free, MyResponse: e.MyResponse, Recurring: e.Recurring(), SeriesID: e.SeriesID, Recurrence: e.Recurrence,
		CalendarID: e.CalendarID, Calendar: cal.Title, Color: cal.Color, Account: e.AccountID, Source: p.Source,
		CreatedAt: connector.RFC3339(e.CreatedAt), UpdatedAt: connector.RFC3339(e.UpdatedAt),
	}
	if e.When.AllDay {
		ei.Start, ei.End = e.When.StartDate, e.When.EndDate
	} else {
		ei.Start, ei.End = n.local(e.When.Start), n.local(e.When.End)
	}
	if !full {
		ei.Description = connector.ClipTrim(ei.Description, maxListDescription)
	}
	for _, a := range e.Attendees {
		if a.Organizer {
			o := n.attendee(a)
			ei.Organizer = &o
		}
		if !a.Organizer || len(e.Attendees) > 1 {
			ei.AttendeeCount++
			if full || len(ei.Attendees) < maxListAttendees {
				ei.Attendees = append(ei.Attendees, n.attendee(a))
			}
		}
	}
	return ei
}

func (n *namer) when(e EventInfo) string {
	if e.AllDay {
		if e.Start == e.End {
			return e.Start + " (all day)"
		}
		return e.Start + " to " + e.End + " (all day)"
	}
	s, _ := time.Parse(time.RFC3339, e.Start)
	f, _ := time.Parse(time.RFC3339, e.End)
	end := f.Format("15:04")
	if s.Format(time.DateOnly) != f.Format(time.DateOnly) {
		end = f.Format("2006-01-02 15:04")
	}
	return s.Format("2006-01-02 15:04") + "–" + end
}

func (n *namer) line(e EventInfo) string {
	extra := []string{e.Calendar}
	if e.Location != "" {
		extra = append(extra, e.Location)
	}
	if e.MyResponse != "" && e.MyResponse != calendar.ResponseAccepted {
		extra = append(extra, "you: "+e.MyResponse)
	}
	if e.AttendeeCount > 0 {
		var names []string
		for _, a := range e.Attendees {
			if a.Self {
				continue
			}
			names = append(names, cmp.Or(a.Contact, a.Name, a.Email))
			if len(names) == 4 {
				break
			}
		}
		g := fmt.Sprintf("%d guest(s)", e.AttendeeCount)
		if len(names) > 0 {
			g += ": " + strings.Join(names, ", ")
		}
		extra = append(extra, g)
	}
	if e.Recurring {
		extra = append(extra, "recurring")
	}
	return fmt.Sprintf("- %s %s (%s) %s\n", n.when(e), e.Title, strings.Join(extra, "; "), e.ID)
}

// --- handlers ---

func (c *Connector) listAccounts(ctx context.Context, in ListAccountsInput) (ListAccountsOutput, string, error) {
	s, _, err := c.open()
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	out := ListAccountsOutput{TimeZone: s.Loc.String(), Accounts: []AccountInfo{}}
	var b strings.Builder
	fmt.Fprintf(&b, "Time zone: %s\n", out.TimeZone)
	err = domain.EachAccount(ctx, s, in.Sources, &b, func(name string, src calendar.Source, ok bool, st sources.AccountStatus) error {
		title, caps := name, calendar.Capabilities{}
		if ok {
			title, caps = src.Title(), src.Capabilities()
		}
		ai := AccountInfo{
			Source: name, SourceTitle: title, Account: st.Account.ID, Alias: st.Account.Alias, Name: st.Account.Name, State: st.State, Detail: st.Detail,
			LastSyncedAt: connector.RFC3339(st.LastSyncedAt), Capabilities: CapabilitiesInfo(caps), Calendars: []CalendarInfo{},
		}
		cs, err := s.Calendars(ctx, st.Account.ID)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %s (%s): %s %s\n", title, ai.Account, ai.Name, ai.State, ai.Detail)
		for _, cal := range cs {
			ai.Calendars = append(ai.Calendars, CalendarInfo{ID: cal.ID, Title: cal.Title, Color: cal.Color, Default: cal.Default, Writable: cal.Writable})
			var tags []string
			if cal.Default {
				tags = append(tags, "default")
			}
			if !cal.Writable {
				tags = append(tags, "read-only")
			}
			t := ""
			if len(tags) > 0 {
				t = " (" + strings.Join(tags, ", ") + ")"
			}
			fmt.Fprintf(&b, "  - %s%s %s\n", cal.Title, t, cal.ID)
		}
		out.Accounts = append(out.Accounts, ai)
		return nil
	})
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	return out, connector.Text(b.String()), nil
}

// scope is Filters, a range and calendars resolved for one caller.
type scope struct {
	q      calendar.EventQuery
	header string
}

func (c *Connector) resolve(ctx context.Context, s *calendar.Store, people *messaging.Store, f Filters, r Range, cals []string, contact string) (scope, error) {
	var sc scope
	var err error
	if sc.q.Sources, sc.q.AccountIDs, err = domain.Filter(ctx, s, f.Sources, f.Accounts); err != nil {
		return sc, err
	}
	for _, ref := range cals {
		cal, err := resolveCalendar(ctx, s, ref, sc.q.AccountIDs)
		if err != nil {
			return sc, err
		}
		sc.q.CalendarIDs = append(sc.q.CalendarIDs, cal.ID)
	}
	if sc.q.After, sc.q.Before, err = connector.ParseWindow(r.After, r.Before, s.Loc); err != nil {
		return sc, err
	}
	if contact != "" {
		if sc.q.Emails, sc.header, err = contactFilter(ctx, s, people, contact); err != nil {
			return sc, err
		}
	}
	return sc, nil
}

func (c *Connector) listEvents(ctx context.Context, in ListEventsInput) (ListEventsOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return ListEventsOutput{}, "", err
	}
	sc, err := c.resolve(ctx, s, people, in.Filters, in.Range, in.Calendars, in.Contact)
	if err != nil {
		return ListEventsOutput{}, "", err
	}
	q := sc.q
	q.Text, q.IncludeDeclined, q.Order, q.Limit, q.Cursor = in.Query, in.IncludeDeclined, in.Order, in.Limit, in.Cursor
	if in.After == "" && in.Before == "" && in.Query == "" && in.Contact == "" {
		q.After = c.now()
	}
	events, next, err := s.Events(ctx, q)
	if err := connector.CursorError(err, sqlindex.ErrBadCursor); err != nil {
		return ListEventsOutput{}, "", err
	}
	n := newNamer(ctx, s, people, events...)
	out := ListEventsOutput{Events: make([]EventInfo, 0, len(events)), NextCursor: next}
	var b strings.Builder
	b.WriteString(sc.header)
	b.WriteString(connector.Summary(len(events), "event", next))
	for _, e := range events {
		ei := n.info(e, false)
		out.Events = append(out.Events, ei)
		b.WriteString(n.line(ei))
	}
	return out, connector.Text(b.String()), nil
}

// readEvent returns an event the caller may read (access "read") or change
// ("write").
func readEvent(ctx context.Context, s *calendar.Store, id, access string) (calendar.Event, error) {
	return sources.ReadItem(ctx, domain, id, access, s.GetEvent)
}

// writeEvent returns event id and its source, for a change.
func writeEvent(ctx context.Context, s *calendar.Store, id string) (calendar.Event, calendar.Source, error) {
	return sources.WriteItem(ctx, domain, id, s.GetEvent, func(e calendar.Event) bool { return e.Deleted })
}

func (c *Connector) render(ctx context.Context, s *calendar.Store, people *messaging.Store, e calendar.Event, verb string) (EventOutput, string) {
	n := newNamer(ctx, s, people, e)
	out := EventOutput{Event: n.info(e, true)}
	var b strings.Builder
	if verb != "" {
		b.WriteString(verb + " ")
	}
	b.WriteString(strings.TrimPrefix(n.line(out.Event), "- "))
	ei := out.Event
	if ei.Recurrence != "" {
		b.WriteString("Repeats: " + ei.Recurrence + "\n")
	}
	if ei.MeetingURL != "" {
		b.WriteString("Meeting: " + ei.MeetingURL + "\n")
	}
	if ei.Organizer != nil {
		fmt.Fprintf(&b, "Organizer: %s\n", attendeeLine(*ei.Organizer))
	}
	for _, a := range ei.Attendees {
		fmt.Fprintf(&b, "  - %s\n", attendeeLine(a))
	}
	if ei.Description != "" {
		b.WriteString("\n" + ei.Description + "\n")
	}
	return out, connector.Text(b.String())
}

func attendeeLine(p AttendeeInfo) string {
	s := cmp.Or(p.Name, p.Contact, p.Email)
	if p.Email != "" && s != p.Email {
		s += " <" + p.Email + ">"
	}
	if p.Response != "" {
		s += " " + p.Response
	}
	if p.Optional {
		s += " (optional)"
	}
	if p.Self {
		s += " (you)"
	}
	if p.ContactID != "" {
		s += " [" + p.ContactID + "]"
	}
	return s
}

func (c *Connector) getEvent(ctx context.Context, in GetEventInput) (EventOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return EventOutput{}, "", err
	}
	e, err := readEvent(ctx, s, in.EventID, "read")
	if err != nil {
		return EventOutput{}, "", err
	}
	verb := ""
	if e.Deleted {
		verb = "(deleted)"
	}
	out, res := c.render(ctx, s, people, e, verb)
	return out, res, nil
}

// timeOfDay parses HH:MM into minutes after midnight.
func timeOfDay(field, v string, def int) (int, error) {
	if v == "" {
		return def, nil
	}
	t, err := time.Parse("15:04", strings.TrimSpace(v))
	if err != nil {
		return 0, api.Invalid("%s %q is not a time of day (HH:MM)", field, v)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (c *Connector) findFreeTime(ctx context.Context, in FindFreeTimeInput) (FindFreeTimeOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return FindFreeTimeOutput{}, "", err
	}
	sc, err := c.resolve(ctx, s, people, in.Filters, in.Range, in.Calendars, "")
	if err != nil {
		return FindFreeTimeOutput{}, "", err
	}
	from, to := sc.q.After, sc.q.Before
	if from.IsZero() {
		from = c.now()
	}
	if to.IsZero() {
		to = from.AddDate(0, 0, 7)
	}
	if !to.After(from) {
		return FindFreeTimeOutput{}, "", api.Invalid("before must be after after")
	}
	if to.Sub(from) > 62*24*time.Hour {
		return FindFreeTimeOutput{}, "", api.Invalid("look at most two months ahead at a time")
	}
	minutes := in.Minutes
	if minutes <= 0 {
		minutes = 30
	}
	dayStart, err := timeOfDay("day_start", in.DayStart, 9*60)
	if err != nil {
		return FindFreeTimeOutput{}, "", err
	}
	dayEnd, err := timeOfDay("day_end", in.DayEnd, 18*60)
	if err != nil {
		return FindFreeTimeOutput{}, "", err
	}
	if dayEnd <= dayStart {
		return FindFreeTimeOutput{}, "", api.Invalid("day_end must be after day_start")
	}
	busy, err := s.Busy(ctx, sc.q, from, to)
	if err != nil {
		return FindFreeTimeOutput{}, "", err
	}
	free := calendar.FreeSlots(busy, from, to, time.Duration(minutes)*time.Minute, dayStart, dayEnd, s.Loc)
	span := func(sp calendar.Span) SpanInfo {
		return SpanInfo{Start: sp.Start.In(s.Loc).Format(time.RFC3339), End: sp.End.In(s.Loc).Format(time.RFC3339), Minutes: int(sp.End.Sub(sp.Start).Minutes())}
	}
	out := FindFreeTimeOutput{Free: []SpanInfo{}, Busy: []SpanInfo{}}
	var b strings.Builder
	for _, sp := range free {
		if wd := sp.Start.In(s.Loc).Weekday(); !in.IncludeWeekends && (wd == time.Saturday || wd == time.Sunday) {
			continue
		}
		si := span(sp)
		out.Free = append(out.Free, si)
		fmt.Fprintf(&b, "- %s–%s (%d min)\n", sp.Start.In(s.Loc).Format("Mon 2006-01-02 15:04"), sp.End.In(s.Loc).Format("15:04"), si.Minutes)
	}
	for _, sp := range busy {
		out.Busy = append(out.Busy, span(sp))
	}
	head := fmt.Sprintf("%d free slot(s) of %d+ minutes between %s and %s, %s–%s\n", len(out.Free), minutes,
		from.In(s.Loc).Format("2006-01-02 15:04"), to.In(s.Loc).Format("2006-01-02 15:04"), hhmm(dayStart), hhmm(dayEnd))
	return out, connector.Text(head + b.String()), nil
}

func hhmm(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

func (c *Connector) getUpdates(ctx context.Context, in GetUpdatesInput) (GetUpdatesOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return GetUpdatesOutput{}, "", err
	}
	q := calendar.UpdatesQuery{Cursor: in.Cursor, Limit: in.Limit}
	if q.Since, q.Sources, q.AccountIDs, err = domain.UpdatesFilter(ctx, s, in.Since, in.Sources, in.Accounts); err != nil {
		return GetUpdatesOutput{}, "", err
	}
	events, cur, more, err := s.Updates(ctx, q)
	if err := connector.CursorError(err, sqlindex.ErrBadCursor); err != nil {
		return GetUpdatesOutput{}, "", err
	}
	n := newNamer(ctx, s, people, events...)
	out := GetUpdatesOutput{Updates: make([]UpdateInfo, 0, len(events)), Cursor: cur, HasMore: more}
	var b strings.Builder
	b.WriteString(connector.UpdatesSummary(len(events), cur, more))
	for _, e := range events {
		u := UpdateInfo{Change: e.ChangeKind, Event: n.info(e, false)}
		out.Updates = append(out.Updates, u)
		b.WriteString(u.Change + " " + n.line(u.Event))
	}
	return out, connector.Text(b.String()), nil
}

// parseWhen reads start and end as given by a tool caller.
func parseWhen(start, end string, loc *time.Location) (calendar.When, error) {
	start, end = strings.TrimSpace(start), strings.TrimSpace(end)
	if connector.IsDate(start) {
		if end == "" {
			end = start
		}
		if !connector.IsDate(end) {
			return calendar.When{}, api.Invalid("an all-day event (start is a date) needs a date as end too")
		}
		return calendar.Days(start, end, loc)
	}
	s, err := connector.ParseTime(start, loc)
	if err != nil {
		return calendar.When{}, fmt.Errorf("start: %w", err)
	}
	e := s.Add(time.Hour)
	if end != "" {
		if connector.IsDate(end) {
			return calendar.When{}, api.Invalid("end is a date but start is a time; give both as dates for an all-day event")
		}
		if e, err = connector.ParseTime(end, loc); err != nil {
			return calendar.When{}, fmt.Errorf("end: %w", err)
		}
	}
	if !e.After(s) {
		return calendar.When{}, api.Invalid("end must be after start")
	}
	return calendar.Timed(s, e), nil
}

// changedWhen applies new start and/or end to an event's span, keeping its
// length when only start is given.
func changedWhen(old calendar.When, start, end *string, loc *time.Location) (calendar.When, error) {
	switch {
	case start != nil && end != nil:
		return parseWhen(*start, *end, loc)
	case start != nil:
		if connector.IsDate(*start) {
			days := 0
			if old.AllDay {
				a, _ := time.Parse(time.DateOnly, old.StartDate)
				b, _ := time.Parse(time.DateOnly, old.EndDate)
				days = int(b.Sub(a).Hours() / 24)
			}
			s, _ := time.Parse(time.DateOnly, strings.TrimSpace(*start))
			return parseWhen(*start, s.AddDate(0, 0, days).Format(time.DateOnly), loc)
		}
		length := old.End.Sub(old.Start)
		if old.AllDay {
			length = time.Hour
		}
		s, err := connector.ParseTime(*start, loc)
		if err != nil {
			return calendar.When{}, fmt.Errorf("start: %w", err)
		}
		return calendar.Timed(s, s.Add(length)), nil
	default:
		st := old.StartDate
		if !old.AllDay {
			st = old.Start.In(loc).Format(time.RFC3339)
		}
		return parseWhen(st, *end, loc)
	}
}

func (c *Connector) createEvent(ctx context.Context, in CreateEventInput) (EventOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return EventOutput{}, "", err
	}
	f := calendar.Fields{Title: strings.TrimSpace(in.Title), Description: in.Description, Location: in.Location, URL: in.URL, Free: in.Free,
		Attendees: in.Attendees, Recurrence: strings.TrimPrefix(strings.TrimSpace(in.Recurrence), "RRULE:")}
	if f.Title == "" {
		return EventOutput{}, "", api.Invalid("title is empty")
	}
	if f.When, err = parseWhen(in.Start, in.End, s.Loc); err != nil {
		return EventOutput{}, "", err
	}
	srcs, err := domain.Allowed(ctx, nil, "write")
	if err != nil {
		return EventOutput{}, "", err
	}
	var accounts []string
	if in.Account != "" {
		if accounts, err = domain.ResolveAccounts(ctx, s, []string{in.Account}, srcs); err != nil {
			return EventOutput{}, "", err
		}
	}
	var cal calendar.Calendar
	if in.Calendar != "" {
		if cal, err = resolveCalendar(ctx, s, in.Calendar, accounts); err != nil {
			return EventOutput{}, "", err
		}
	} else if cal, err = defaultCalendar(ctx, s, srcs, accounts); err != nil {
		return EventOutput{}, "", err
	}
	if !cal.Writable {
		return EventOutput{}, "", api.Precondition("calendar %s (%s) is read-only", cal.Title, cal.ID)
	}
	src, err := domain.Writable(ctx, cal.ID)
	if err != nil {
		return EventOutput{}, "", err
	}
	var attendees *[]string
	if len(f.Attendees) > 0 {
		attendees = &f.Attendees
	}
	if err := check(src, attendees, nil, &f.URL); err != nil {
		return EventOutput{}, "", err
	}
	e, err := src.Create(ctx, cal, f)
	if err != nil {
		return EventOutput{}, "", fmt.Errorf("%s did not create the event: %w", src.Title(), err)
	}
	return c.stored(ctx, s, people, e, "Created")
}

// stored puts an event a source returned into the index and renders it.
func (c *Connector) stored(ctx context.Context, s *calendar.Store, people *messaging.Store, e calendar.Event, verb string) (EventOutput, string, error) {
	e, err := s.PutEvent(ctx, e)
	if err != nil {
		return EventOutput{}, "", sources.NotStored(err)
	}
	out, res := c.render(ctx, s, people, e, verb)
	return out, res, nil
}

func span(e calendar.Event, scope string) (string, error) {
	switch scope {
	case "", calendar.SpanThis:
		return calendar.SpanThis, nil
	case calendar.SpanSeries:
		if !e.Recurring() {
			return calendar.SpanThis, nil
		}
		return calendar.SpanSeries, nil
	}
	return "", api.Invalid("scope %q is not this or series", scope)
}

func (c *Connector) updateEvent(ctx context.Context, in UpdateEventInput) (EventOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return EventOutput{}, "", err
	}
	e, src, err := writeEvent(ctx, s, in.EventID)
	if err != nil {
		return EventOutput{}, "", err
	}
	sp, err := span(e, in.Scope)
	if err != nil {
		return EventOutput{}, "", err
	}
	ch := calendar.Changes{Title: in.Title, Description: in.Description, Location: in.Location, URL: in.URL, Free: in.Free, Attendees: in.Attendees, Response: in.Response}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return EventOutput{}, "", api.Invalid("title cannot be empty")
	}
	if in.Start != nil || in.End != nil {
		w, err := changedWhen(e.When, in.Start, in.End, s.Loc)
		if err != nil {
			return EventOutput{}, "", err
		}
		if sp == calendar.SpanSeries && w.AllDay != e.When.AllDay {
			return EventOutput{}, "", api.Invalid("for a whole series Middlebird cannot switch between all-day and timed; change one occurrence at a time")
		}
		ch.When = &w
	}
	if in.Calendar != nil {
		cal, err := resolveCalendar(ctx, s, *in.Calendar, []string{e.AccountID})
		if err != nil {
			return EventOutput{}, "", err
		}
		if !cal.Writable {
			return EventOutput{}, "", api.Precondition("calendar %s (%s) is read-only", cal.Title, cal.ID)
		}
		if cal.ID != e.CalendarID {
			ch.CalendarID = &cal.ID
		}
	}
	if in.Response != nil && e.MyResponse == "" {
		return EventOutput{}, "", api.Conflict("the user is not invited to this event, so there is nothing to answer")
	}
	if err := check(src, ch.Attendees, ch.Response, ch.URL); err != nil {
		return EventOutput{}, "", err
	}
	ne, err := src.Update(ctx, e, ch, sp)
	if err != nil {
		return EventOutput{}, "", fmt.Errorf("%s did not update the event: %w", src.Title(), err)
	}
	verb := "Updated"
	if sp == calendar.SpanSeries {
		verb = "Updated the series; other occurrences follow with the next sync."
	}
	return c.stored(ctx, s, people, ne, verb)
}

func (c *Connector) deleteEvent(ctx context.Context, in DeleteEventInput) (DeleteEventOutput, string, error) {
	s, people, err := c.open()
	if err != nil {
		return DeleteEventOutput{}, "", err
	}
	e, src, err := writeEvent(ctx, s, in.EventID)
	if err != nil {
		return DeleteEventOutput{}, "", err
	}
	sp, err := span(e, in.Scope)
	if err != nil {
		return DeleteEventOutput{}, "", err
	}
	if err := src.Delete(ctx, e, sp); err != nil {
		return DeleteEventOutput{}, "", fmt.Errorf("%s did not delete the event: %w", src.Title(), err)
	}
	out, res := c.render(ctx, s, people, e, "Deleted")
	if sp == calendar.SpanSeries {
		err = s.DeleteSeries(ctx, e.SeriesID)
	} else {
		err = s.DeleteEvent(ctx, e.ID)
	}
	if err != nil {
		return DeleteEventOutput{}, "", sources.NotStored(err)
	}
	return DeleteEventOutput{Deleted: out.Event}, res, nil
}
