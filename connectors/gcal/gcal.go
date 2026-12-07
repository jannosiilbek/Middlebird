// Package gcal connects Middlebird to Google Calendar for every Google account
// logged in to Middlebird (the same logins as Gmail and Google Tasks, see
// package google). It keeps each account's calendars and the events of the
// sync window (recurring events expanded) in the shared calendar index,
// polling about every minute for what changed, and is a calendar.Source,
// so the calendar_* tools create, change, answer and delete events through
// it. It has no tools of its own.
package gcal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	gc "google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"

	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "gcal"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the calendar tools read Google Calendar.
	ScopeRead = "gcal:read"
	// ScopeWrite lets the calendar tools change Google Calendar.
	ScopeWrite = "gcal:write"

	// accountPoll is how often the connector looks for new or removed logins.
	accountPoll = 15 * time.Second
	// syncEvery is how often each account is checked for changes.
	syncEvery = time.Minute
	// fullEvery is how often an account's window is read in full, to catch
	// anything an incremental sync missed and to move the window along.
	fullEvery = time.Hour
	// masterBatch bounds how many series rules are fetched per sync.
	masterBatch = 50
)

// Connector implements connector.Connector and calendar.Source.
type Connector struct {
	connector.SourceOnly

	log     *slog.Logger
	secrets secrets.Store
	store   *calendar.Store

	// newAPI builds an account's API client; tests replace it.
	newAPI func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (api, error)
	now    func() time.Time
	poll   time.Duration
	every  time.Duration
	pool   *google.Pool[*acctState]
}

// acctState is one account's API client and sync bookkeeping.
type acctState struct {
	api api
	inc google.Incremental
	// rules caches series' repeat rules by native series ID; writes made
	// for the user read it too. seeded is set once the rules in the index
	// are in it.
	mu     sync.Mutex
	rules  map[string]string
	seeded bool
}

func (st *acctState) rule(id string) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	r, ok := st.rules[id]
	return r, ok
}

func (st *acctState) setRule(id, r string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.rules[id] = r
}

// seed adds the rules the index has for account accountID once, so that
// series learnt before a restart keep their rule.
func (st *acctState) seed(ctx context.Context, s *calendar.Store, accountID string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.seeded {
		return nil
	}
	rules, err := s.SeriesRules(ctx, accountID)
	if err != nil {
		return err
	}
	for id, r := range rules {
		if _, ok := st.rules[id]; !ok {
			st.rules[id] = r
		}
	}
	st.seeded = true
	return nil
}

type liveAccount = google.PoolAccount[*acctState]

// New returns the Google Calendar connector. It does nothing until Start.
func New() *Connector {
	return &Connector{log: slog.Default(), newAPI: newCalendarAPI, now: clock.Now, poll: accountPoll, every: syncEvery}
}

// UseFakes makes each account's Google Calendar the fake that fakes returns for
// its alias instead of Google's API (Middlebird's simulator). It returns c.
func (c *Connector) UseFakes(fakes func(alias string) *Fake) *Connector {
	c.newAPI = google.Fake(func(alias string) api { return fakes(alias) })
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Google Calendar",
		Version: Version,
		Description: "The user's Google Calendar in every Google account logged in to Middlebird, read and changed through the official Google Calendar API. " +
			"Its events are used through the calendar_* tools.",
		Capabilities: []string{"calendar_source", "read", "write"},
	}
}

// Start opens the calendar index, registers the source and starts syncing
// every logged-in account in the background.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log, c.secrets = env.Logger, env.Secrets
	return calendar.Lifecycle.Start(ctx, env.DataDir, c, &c.store, c.startLoop)
}

func (c *Connector) startLoop() {
	c.pool = &google.Pool[*acctState]{
		Source: ID, Product: "Google Calendar", Scope: google.ScopeCalendar, Secrets: c.secrets, Log: c.log, Pace: pace, Poll: c.poll, Every: c.every,
		Connect: func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (*acctState, error) {
			cl, err := c.newAPI(ctx, a, hc, p)
			return &acctState{api: cl, rules: map[string]string{}}, err
		},
		Sync: c.sync,
	}
	c.pool.Start()
}

// Stop stops syncing and closes the index.
func (c *Connector) Stop(context.Context) error {
	return calendar.Lifecycle.Stop(c, &c.store, c.pool.Stop)
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.pool.Health() }

// --- sync ---

// readable reports whether Middlebird can list a calendar's events.
func readable(e *gc.CalendarListEntry) bool {
	return !e.Deleted && e.AccessRole != "freeBusyReader" && e.AccessRole != "none"
}

func (c *Connector) sync(ctx context.Context, a *liveAccount) (string, error) {
	st := a.State()
	start := c.now()
	s := c.store
	if err := s.PutAccount(ctx, a.Account()); err != nil {
		return "", err
	}
	entries, err := st.api.Calendars(ctx)
	if err != nil {
		return "", err
	}
	var cals []calendar.Calendar
	for _, e := range entries {
		if !readable(e) {
			continue
		}
		title := e.SummaryOverride
		if title == "" {
			title = e.Summary
		}
		cals = append(cals, calendar.Calendar{ID: calendar.CalendarID(a.ID, e.Id), AccountID: a.ID, NativeID: e.Id, Title: title,
			Color: e.BackgroundColor, Default: e.Primary, Writable: e.AccessRole == "owner" || e.AccessRole == "writer"})
	}
	if err := s.ReplaceCalendars(ctx, a.ID, cals); err != nil {
		return "", err
	}
	if err := st.seed(ctx, s, a.ID); err != nil {
		return "", err
	}
	full, updatedMin := st.inc.Plan(start, fullEvery)
	from, to := calendar.SyncWindow(start)
	n := 0
	for _, cal := range cals {
		items, err := st.api.Events(ctx, cal.NativeID, from.Format(time.RFC3339), to.Format(time.RFC3339), updatedMin)
		if err != nil {
			return "", fmt.Errorf("calendar %s: %w", cal.Title, err)
		}
		c.learnRules(ctx, st, cal.NativeID, items)
		var events []calendar.Event
		for _, it := range items {
			if it.EventType == "workingLocation" {
				continue
			}
			events = append(events, c.event(a.ID, cal.NativeID, it, st))
		}
		n += len(events)
		if full {
			err = s.ReplaceEvents(ctx, cal.ID, from, to, events)
		} else {
			err = s.SyncEvents(ctx, events)
		}
		if err != nil {
			return "", err
		}
	}
	st.inc.Done(start, full)
	return fmt.Sprintf("Synced %d calendar(s).", len(cals)), nil
}

// learnRules fetches the repeat rules of series not seen before (a few per
// sync), so occurrences can say how they repeat.
func (c *Connector) learnRules(ctx context.Context, st *acctState, calNative string, items []*gc.Event) {
	fetched := 0
	for _, it := range items {
		id := it.RecurringEventId
		if id == "" {
			continue
		}
		if _, ok := st.rule(id); ok || fetched >= masterBatch {
			continue
		}
		fetched++
		m, err := st.api.Get(ctx, calNative, id)
		if err != nil {
			if google.IsNotFound(err) {
				st.setRule(id, "")
			}
			continue
		}
		st.setRule(id, ruleOf(m.Recurrence))
	}
}

func ruleOf(lines []string) string {
	for _, l := range lines {
		if r, ok := strings.CutPrefix(l, "RRULE:"); ok {
			return r
		}
	}
	return ""
}

var responses = map[string]string{"needsAction": calendar.ResponseNeedsAction, "accepted": calendar.ResponseAccepted,
	"declined": calendar.ResponseDeclined, "tentative": calendar.ResponseTentative}

// event converts a Google event in calendar calNative.
func (c *Connector) event(accountID, calNative string, it *gc.Event, st *acctState) calendar.Event {
	e := calendar.Event{
		ID: calendar.EventID(accountID, it.Id), AccountID: accountID, CalendarID: calendar.CalendarID(accountID, calNative), NativeID: it.Id,
		Title: it.Summary, Description: it.Description, Location: it.Location, MeetingURL: it.HangoutLink, Status: it.Status,
		Free: it.Transparency == "transparent", CreatedAt: connector.ParseUTC(it.Created), UpdatedAt: connector.ParseUTC(it.Updated),
		Deleted: it.Status == calendar.StatusCancelled,
	}
	if it.RecurringEventId != "" {
		e.SeriesID = calendar.EventID(accountID, it.RecurringEventId)
		if st != nil {
			e.Recurrence, _ = st.rule(it.RecurringEventId)
		}
	} else if len(it.Recurrence) > 0 {
		e.SeriesID, e.Recurrence = e.ID, ruleOf(it.Recurrence)
	}
	if e.MeetingURL == "" && it.ConferenceData != nil {
		for _, ep := range it.ConferenceData.EntryPoints {
			if ep != nil && ep.EntryPointType == "video" {
				e.MeetingURL = ep.Uri
				break
			}
		}
	}
	if it.Start != nil && it.End != nil {
		if it.Start.Date != "" {
			e.When, _ = calendar.DaysExclusive(it.Start.Date, it.End.Date, c.store.Loc)
		} else {
			e.When = calendar.Timed(connector.ParseUTC(it.Start.DateTime), connector.ParseUTC(it.End.DateTime))
		}
	}
	for _, at := range it.Attendees {
		if at == nil || at.Resource {
			continue
		}
		e.Attendees = append(e.Attendees, calendar.Attendee{Email: at.Email, Name: at.DisplayName, Response: responses[at.ResponseStatus],
			Organizer: at.Organizer, Self: at.Self, Optional: at.Optional})
	}
	if o := it.Organizer; o != nil && len(e.Attendees) > 0 && !slices.ContainsFunc(e.Attendees, func(a calendar.Attendee) bool { return a.Organizer }) {
		e.Attendees = append([]calendar.Attendee{{Email: o.Email, Name: o.DisplayName, Organizer: true, Self: o.Self}}, e.Attendees...)
	}
	e.MyResponse = calendar.MyResponseOf(e.Attendees)
	return e
}

// --- calendar.Source ---

// Name implements calendar.Source.
func (c *Connector) Name() string { return ID }

// Title implements calendar.Source.
func (c *Connector) Title() string { return "Google Calendar" }

// Capabilities implements calendar.Source: Google Calendar invites guests
// and answers invitations, but has no link field.
func (c *Connector) Capabilities() calendar.Capabilities {
	return calendar.Capabilities{Invite: true, Respond: true}
}

// Status implements calendar.Source.
func (c *Connector) Status(context.Context) []calendar.AccountStatus { return c.pool.Status() }

func (c *Connector) zone() string {
	if n := c.store.Loc.String(); n != "Local" && n != "" {
		return n
	}
	return "UTC"
}

// dateTimes renders a span as Google's start and end.
func (c *Connector) dateTimes(w calendar.When) (*gc.EventDateTime, *gc.EventDateTime) {
	if w.AllDay {
		return &gc.EventDateTime{Date: w.StartDate}, &gc.EventDateTime{Date: w.EndExclusive()}
	}
	z := c.zone()
	return &gc.EventDateTime{DateTime: w.Start.In(c.store.Loc).Format(time.RFC3339), TimeZone: z},
		&gc.EventDateTime{DateTime: w.End.In(c.store.Loc).Format(time.RFC3339), TimeZone: z}
}

func guests(emails []string) []*gc.EventAttendee {
	out := make([]*gc.EventAttendee, 0, len(emails))
	for _, m := range emails {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, &gc.EventAttendee{Email: m})
		}
	}
	return out
}

// notify is sendUpdates for a change to an event with these guests.
func notify(hasGuests bool) string {
	if hasGuests {
		return "all"
	}
	return "none"
}

// done stores nothing itself: it converts the result and makes the
// account sync soon, so series changes reach the index.
func (c *Connector) done(a *liveAccount, calNative string, it *gc.Event, err error) (calendar.Event, error) {
	if err != nil {
		return calendar.Event{}, a.Explain(err)
	}
	a.Wake()
	return c.event(a.ID, calNative, it, a.State()), nil
}

func nativeOf(id string) string {
	p, _ := calendar.ParseID(id)
	if p.Calendar != "" {
		return p.Calendar
	}
	return p.Event
}

// Create implements calendar.Source.
func (c *Connector) Create(ctx context.Context, cal calendar.Calendar, f calendar.Fields) (calendar.Event, error) {
	a, st, err := c.pool.Live(cal.AccountID)
	if err != nil {
		return calendar.Event{}, err
	}
	ev := &gc.Event{Summary: f.Title, Description: f.Description, Location: f.Location, Attendees: guests(f.Attendees)}
	ev.Start, ev.End = c.dateTimes(f.When)
	if f.Free {
		ev.Transparency = "transparent"
	}
	if f.Recurrence != "" {
		ev.Recurrence = []string{"RRULE:" + f.Recurrence}
	}
	it, err := st.api.Insert(ctx, cal.NativeID, ev, notify(len(ev.Attendees) > 0))
	if err == nil && len(it.Recurrence) > 0 {
		// Middlebird indexes occurrences, not the series itself: return the
		// first one.
		it, err = st.api.Get(ctx, cal.NativeID, instanceID(it.Id, f.When))
	}
	return c.done(a, cal.NativeID, it, err)
}

// Update implements calendar.Source.
func (c *Connector) Update(ctx context.Context, e calendar.Event, ch calendar.Changes, span string) (calendar.Event, error) {
	a, st, err := c.pool.Live(e.AccountID)
	if err != nil {
		return calendar.Event{}, err
	}
	calNative := nativeOf(e.CalendarID)
	target := e.NativeID
	if span == calendar.SpanSeries {
		target = nativeOf(e.SeriesID)
	}
	hasGuests := len(e.Attendees) > 0
	if ch.CalendarID != nil {
		if e.Recurring() && span != calendar.SpanSeries {
			return calendar.Event{}, errors.New("recurring events move to another Google calendar only as a whole series; pass scope series")
		}
		dest := nativeOf(*ch.CalendarID)
		if _, err := st.api.Move(ctx, calNative, target, dest, notify(hasGuests)); err != nil {
			return calendar.Event{}, a.Explain(err)
		}
		calNative = dest
	}
	patch := &gc.Event{}
	changed := false
	set := func(dst *string, v *string, field string) {
		if v == nil {
			return
		}
		*dst, changed = *v, true
		if *v == "" {
			patch.NullFields = append(patch.NullFields, field)
		}
	}
	set(&patch.Summary, ch.Title, "Summary")
	set(&patch.Description, ch.Description, "Description")
	set(&patch.Location, ch.Location, "Location")
	if ch.Free != nil {
		patch.Transparency, changed = "opaque", true
		if *ch.Free {
			patch.Transparency = "transparent"
		}
	}
	if ch.When != nil {
		w := *ch.When
		if span == calendar.SpanSeries {
			// The series moves (and stretches) by as much as this
			// occurrence would.
			m, err := st.api.Get(ctx, calNative, target)
			if err != nil {
				return calendar.Event{}, a.Explain(err)
			}
			w = c.event(a.ID, calNative, m, nil).When.Move(w.Start.Sub(e.When.Start), w.End.Sub(e.When.End), c.store.Loc)
		}
		patch.Start, patch.End = c.dateTimes(w)
		changed = true
	}
	if ch.Attendees != nil {
		patch.Attendees, changed = guests(*ch.Attendees), true
		if len(patch.Attendees) == 0 {
			patch.NullFields = append(patch.NullFields, "Attendees")
		}
		hasGuests = hasGuests || len(patch.Attendees) > 0
	}
	if ch.Response != nil {
		// Answering means sending the whole guest list with the user's
		// entry changed.
		cur, err := st.api.Get(ctx, calNative, target)
		if err != nil {
			return calendar.Event{}, a.Explain(err)
		}
		found := false
		for _, at := range cur.Attendees {
			if at.Self {
				at.ResponseStatus, found = googleResponse(*ch.Response), true
			}
		}
		if !found {
			return calendar.Event{}, errors.New("the user is not on this event's guest list")
		}
		patch.Attendees, changed, hasGuests = cur.Attendees, true, true
	}
	if !changed {
		it, err := st.api.Get(ctx, calNative, e.NativeID)
		return c.done(a, calNative, it, err)
	}
	it, err := st.api.Patch(ctx, calNative, target, patch, notify(hasGuests))
	if err != nil {
		return calendar.Event{}, a.Explain(err)
	}
	if span == calendar.SpanSeries {
		// The patch returned the series; the caller wants this occurrence.
		// Google names occurrences by their start, so moving the series
		// renames them.
		native := e.NativeID
		if ch.When != nil {
			native = instanceID(target, *ch.When)
		}
		it, err := st.api.Get(ctx, calNative, native)
		return c.done(a, calNative, it, err)
	}
	return c.done(a, calNative, it, nil)
}

// instanceID is Google's ID of a series' occurrence that starts at w.
func instanceID(series string, w calendar.When) string {
	if w.AllDay {
		return series + "_" + strings.ReplaceAll(w.StartDate, "-", "")
	}
	return series + "_" + w.Start.UTC().Format("20060102T150405Z")
}

func googleResponse(r string) string {
	for g, ours := range responses {
		if ours == r {
			return g
		}
	}
	return r
}

// Delete implements calendar.Source.
func (c *Connector) Delete(ctx context.Context, e calendar.Event, span string) error {
	a, st, err := c.pool.Live(e.AccountID)
	if err != nil {
		return err
	}
	target := e.NativeID
	if span == calendar.SpanSeries {
		target = nativeOf(e.SeriesID)
	}
	org, _ := e.Organizer()
	if err := st.api.Delete(ctx, nativeOf(e.CalendarID), target, notify(len(e.Attendees) > 0 && org.Self)); err != nil && !google.IsNotFound(err) && !isGone(err) {
		return a.Explain(err)
	}
	a.Wake()
	return nil
}

// isGone reports Google's answer for an event that was already deleted.
func isGone(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusGone
}
