// Package calendar is Middlebird's one view of the user's calendars across
// sources (Apple Calendar, Google Calendar): list and search events, find
// free time, and create, change, answer and delete events anywhere with the
// same tools. It owns no data source: it reads the calendar index the
// source connectors keep, and sends changes to the running source, then
// stores what the source returns. Attendees are linked to contacts in the
// shared messaging index, so an event says who someone is and the contact
// filter finds meetings with someone by any of their addresses.
//
// Like todo, a token sees the read tools when it may read at least one
// source (<source>:read) or holds calendar:read, and the write tools with
// <source>:write or calendar:write; results and changes are limited to the
// sources it may use.
package calendar

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	// ID is the connector ID.
	ID = "calendar"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants reading every source through the calendar tools.
	ScopeRead = "calendar:read"
	// ScopeWrite grants changing events in every source.
	ScopeWrite = "calendar:write"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	store  sources.Held[*calendar.Store]
	people sources.Held[*messaging.Store] // empty when the shared index does not exist
	now    func() time.Time
}

// New returns the calendar connector.
func New() *Connector { return &Connector{now: clock.Now} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Calendar",
		Version: Version,
		Description: "Events in Apple Calendar and Google Calendar as one calendar: the agenda, search, meetings with a contact, free time, " +
			"and create, change, answer or delete events. Start with calendar_list_accounts for the calendars and the user's time zone.",
		Capabilities: []string{"tools", "write"},
		Instructions: "Call calendar_list_accounts first to see the calendar apps, accounts and calendars and whether each is connected. " +
			"calendar_list_events lists events in a time range (by default what is coming up from now), soonest first; filter by source, account, calendar or contact " +
			"(a name, phone or email: meetings they are invited to or organise), or search title, description, location and attendees with query. " +
			"calendar_find_free_time returns open slots of a given length across the user's calendars. " +
			"calendar_create_event without calendar puts the event in the user's default calendar (Apple Calendar's default when it is connected); " +
			"change an event with calendar_update_event (also to accept or decline an invitation) and delete it with calendar_delete_event; " +
			"for a recurring event say whether the change is for this occurrence or the whole series. Changes go straight to the calendar app and sync to the user's devices. " +
			"Times are RFC 3339 with the user's UTC offset; give times as 2026-10-31T09:00 (the user's time zone) or RFC 3339, and dates as YYYY-MM-DD for all-day events. " +
			"Middlebird indexes two years back and two years ahead. To follow changes, call calendar_get_updates once without a cursor and then with the returned cursor.",
	}
}

// Start implements connector.Connector. It opens the calendar index and,
// when it exists, the shared messaging index for linking attendees.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	s, err := calendar.OpenFor(ctx, env.DataDir)
	if err != nil {
		return err
	}
	c.store.Set(s)
	people, err := messaging.OpenIndex(ctx, sqlindex.DataDirOf(env.DataDir))
	switch {
	case err == nil:
		c.people.Set(people)
	case !errors.Is(err, messaging.ErrNoIndex):
		env.Logger.Warn("calendar: attendees are not linked to people", "err", err)
	}
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return errors.Join(c.people.Close(), c.store.Close())
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	return domain.Health(c.store.Open())
}

func (c *Connector) open() (*calendar.Store, *messaging.Store, error) {
	s, err := c.store.Get(domain.ErrNotOpen)
	if err != nil {
		return nil, nil, err
	}
	people, _ := c.people.Get(func() error { return nil })
	return s, people, nil
}

// --- access ---

// domain is the access and lookup plumbing calendar shares with todo.
var domain = &sources.Domain[calendar.Source]{
	ID: ID, Item: "event", Collection: "calendar", App: "calendar app", Connectors: "Apple Calendar and Google Calendar",
	Sources: calendar.Registry, ErrNotFound: calendar.ErrNotFound,
}

// resolveCalendar finds one calendar within the selected sources and accounts.
func resolveCalendar(ctx context.Context, s *calendar.Store, ref string, allowedSources, accountIDs []string) (calendar.Calendar, error) {
	return sources.ResolveCollection(ctx, domain, ref, allowedSources, accountIDs, s.GetCalendar, s.FindCalendars, func(c calendar.Calendar) string { return c.ID })
}

// defaultCalendar is where events go when the caller names no calendar:
// the default calendar of the first account (in source order) that is
// connected.
func defaultCalendar(ctx context.Context, s *calendar.Store, sources, accountIDs []string) (calendar.Calendar, error) {
	for _, src := range calendar.Registry.All() {
		dc, ok := src.(calendar.DefaultChooser)
		if !ok || !slices.Contains(sources, src.Name()) {
			continue
		}
		id := dc.DefaultCalendarID(ctx)
		if id == "" {
			continue
		}
		cal, err := s.GetCalendar(ctx, id)
		p, _ := calendar.ParseID(id)
		if err == nil && cal.Writable && slices.Contains(sources, p.Source) && (len(accountIDs) == 0 || slices.Contains(accountIDs, cal.AccountID)) {
			return cal, nil
		}
	}
	for a := range domain.ConnectedAccounts(ctx, sources, accountIDs) {
		cs, err := s.Calendars(ctx, a.ID)
		if err != nil {
			return calendar.Calendar{}, err
		}
		for _, cal := range cs {
			if cal.Default && cal.Writable {
				return cal, nil
			}
		}
	}
	return calendar.Calendar{}, api.Precondition("no connected calendar app has a default calendar to put the event in; name a calendar (see calendar_list_accounts)")
}

// check refuses changes a source would drop.
func check(src calendar.Source, attendees *[]string, response, url *string) error {
	caps, title := src.Capabilities(), src.Title()
	switch {
	case attendees != nil && !caps.Invite:
		return api.Invalid("%s events cannot get guests through Middlebird; create the event in a Google calendar to invite people", title)
	case response != nil && !caps.Respond:
		return api.Invalid("invitations in %s cannot be answered through Middlebird; the user can answer in the Calendar app", title)
	case url != nil && *url != "" && !caps.URL:
		return api.Invalid("%s events have no link field; put the link in the description", title)
	}
	return nil
}

// --- contacts ---

// contactFilter resolves a contact filter to the email addresses whose
// events to show, and a header line naming who was matched. A contact's
// addresses are the ones their handles and cards in the index have, plus
// attendee addresses on events that carry their full name (as the name or
// as first.last@), which covers people Middlebird knows only by phone.
func contactFilter(ctx context.Context, s *calendar.Store, people *messaging.Store, person string) ([]string, string, error) {
	person = strings.TrimSpace(person)
	isEmail := strings.Contains(person, "@") && !strings.ContainsAny(person, " \t")
	if people == nil {
		if isEmail {
			return []string{strings.ToLower(person)}, "", nil
		}
		return nil, "", api.Invalid("the contacts index is not available, so contact must be an email address")
	}
	who := person
	sc, emails, err := people.EmailsOf(ctx, person)
	switch {
	case err == nil:
		who = fmt.Sprintf("%s (%s)", sc.Person.Name, sc.Person.ID)
	case isEmail:
		return []string{strings.ToLower(person)}, "", nil
	default:
		// Not in the contacts index: attendees with that name may still be.
		sc.Person.Name = person
	}
	add := func(m string) {
		if m = strings.ToLower(m); !slices.Contains(emails, m) {
			emails = append(emails, m)
		}
	}
	if isEmail {
		add(person)
	}
	if name := messaging.FoldName(sc.Person.Name); strings.Contains(name, " ") {
		addrs, aerr := s.Addresses(ctx)
		if aerr != nil {
			return nil, "", aerr
		}
		for _, a := range addrs {
			local, _, _ := strings.Cut(a.Email, "@")
			if messaging.FoldName(a.Name) == name || messaging.FoldName(local) == name {
				add(a.Email)
			}
		}
	}
	if len(emails) == 0 && err != nil {
		return nil, "", err
	}
	if len(emails) == 0 {
		return nil, "", api.Invalid("%s has no email address Middlebird knows and is on no event by name, so their meetings cannot be found; pass an email address as contact", who)
	}
	return emails, fmt.Sprintf("Events with %s: %s\n", who, strings.Join(emails, ", ")), nil
}

// Changes implements connector.Changer.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	return c.store.Changes(ctx, domain.ErrNotOpen)
}
