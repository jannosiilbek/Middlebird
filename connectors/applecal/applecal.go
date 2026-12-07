// Package applecal connects Middlebird to Apple Calendar on this Mac through
// EventKit, which needs the user to allow Middlebird access to Calendars once
// (macOS asks when the connector starts). Every Calendar account (iCloud,
// On My Mac, Exchange, subscriptions, …) is a calendar account; the
// connector keeps their calendars and the events of the sync window
// (recurring events expanded) in the shared calendar index, re-reading
// them whenever Calendar reports a change, and is a calendar.Source, so the
// calendar_* tools create, change and delete events through it. It has no
// tools of its own.
//
// Google accounts that are also logged in to Middlebird are left out here: the
// gcal connector reads them directly, with invitations and answers, so
// their events are not listed twice. EventKit cannot invite guests or
// answer invitations.
package applecal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/calendar"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/ekit"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "applecal"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the calendar tools read Apple Calendar.
	ScopeRead = "applecal:read"
	// ScopeWrite lets the calendar tools change Apple Calendar.
	ScopeWrite = "applecal:write"
)

// kit is the part of EventKit the connector uses; tests use a fake.
type kit interface {
	ekit.Access
	Snapshot(w window) (snapshot, error)
	// Save creates (no ID) or changes an event.
	Save(req saveRequest) (ekEvent, error)
	// Get reads one event or occurrence.
	Get(req eventRef) (ekEvent, error)
	Delete(req eventRef) error
}

type window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type snapshot struct {
	Sources   []ekit.Source `json:"sources"`
	Calendars []ekCalendar  `json:"calendars"`
	Events    []ekEvent     `json:"events"`
}

type ekCalendar struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Source   string `json:"source"`
	Color    string `json:"color"`
	Default  bool   `json:"default"`
	Writable bool   `json:"writable"`
}

type ekAttendee struct {
	Email     string `json:"email"`
	Name      string `json:"name"`
	Response  string `json:"response"`
	Organizer bool   `json:"organizer"`
	Self      bool   `json:"self"`
	Optional  bool   `json:"optional"`
}

type ekEvent struct {
	ID         string       `json:"id"`
	Calendar   string       `json:"calendar"`
	Title      string       `json:"title"`
	Notes      string       `json:"notes"`
	Location   string       `json:"location"`
	URL        string       `json:"url"`
	AllDay     bool         `json:"all_day"`
	Start      string       `json:"start"`
	End        string       `json:"end"`
	StartDate  string       `json:"start_date"`
	EndDate    string       `json:"end_date"`
	Occurrence string       `json:"occurrence"`
	Recurring  bool         `json:"recurring"`
	RRule      string       `json:"rrule"`
	Status     string       `json:"status"`
	Free       bool         `json:"free"`
	Attendees  []ekAttendee `json:"attendees"`
	CreatedAt  string       `json:"created_at"`
	UpdatedAt  string       `json:"updated_at"`
}

type saveRequest struct {
	ID         string   `json:"id,omitempty"`
	Occurrence string   `json:"occurrence,omitempty"`
	Span       string   `json:"span,omitempty"`
	Calendar   *string  `json:"calendar,omitempty"`
	Title      *string  `json:"title,omitempty"`
	Notes      *string  `json:"notes,omitempty"`
	Location   *string  `json:"location,omitempty"`
	URL        *string  `json:"url,omitempty"`
	Free       *bool    `json:"free,omitempty"`
	AllDay     *bool    `json:"all_day,omitempty"`
	Start      string   `json:"start,omitempty"`
	End        string   `json:"end,omitempty"`
	StartDate  string   `json:"start_date,omitempty"`
	EndDate    string   `json:"end_date,omitempty"`
	Shift      *float64 `json:"shift,omitempty"`
	ShiftEnd   *float64 `json:"shift_end,omitempty"`
	RRule      *string  `json:"rrule,omitempty"`
}

// eventRef names an event or an occurrence of a recurring event.
type eventRef struct {
	ID         string `json:"id"`
	Occurrence string `json:"occurrence,omitempty"`
	Span       string `json:"span,omitempty"`
}

var changed = ekit.NewNotifier()

// notifyChanged is called by the bridge when Calendar's data changed.
func notifyChanged() { changed.Notify() }

// Connector implements connector.Connector and calendar.Source.
type Connector struct {
	connector.SourceOnly

	log     *slog.Logger
	kit     kit
	store   *calendar.Store
	secrets secrets.Store
	now     func() time.Time

	runner ekit.Runner

	mu sync.Mutex
	// calAccount maps a native calendar ID to its account ID.
	calAccount map[string]string
	// preferred is the gcal calendar Calendar's default is a copy of.
	preferred string
}

// New returns the Apple Calendar connector. It does nothing until Start.
func New() *Connector {
	return &Connector{log: slog.Default(), kit: newKit(), now: time.Now, calAccount: map[string]string{},
		runner: ekit.Runner{Source: ID, App: "Calendars", Title: "Calendar"}}
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Apple Calendar",
		Version: Version,
		Description: "The user's Apple Calendar (iCloud and other accounts on this Mac), read and changed through EventKit. " +
			"Its events are used through the calendar_* tools.",
		Capabilities: []string{"calendar_source", "read", "write"},
	}
}

// Start opens the calendar index, registers the source and starts syncing
// in the background (after macOS has asked the user for access, if needed).
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log, c.secrets = env.Logger, env.Secrets
	return calendar.Lifecycle.Start(ctx, env.DataDir, c, &c.store, c.startLoop)
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return calendar.Lifecycle.Stop(c, &c.store, c.runner.Stop)
}

func (c *Connector) startLoop() { c.runner.Start(c.kit, changed, c.log, c.sync) }

// googleCopies finds the Calendar accounts that are Google accounts Middlebird
// also reads through gcal: titled with a login's address, or titled like a
// Google account ("Google", "Gmail") with calendars named like a login's.
// While gcal has synced nothing yet, Google-like accounts are left out
// until the next sync decides. It also returns the gcal calendar that
// Calendar's default calendar is a copy of, if it is in one of them.
func (c *Connector) googleCopies(ctx context.Context, snap snapshot) (map[string]bool, string) {
	skip := map[string]bool{}
	logins, err := google.LoadAccounts(c.secrets)
	if err != nil || len(logins) == 0 {
		return skip, ""
	}
	gcals := map[string][]calendar.Calendar{} // by login address
	if accts, err := c.store.Accounts(ctx); err == nil {
		for _, a := range accts {
			if a.Source == "gcal" {
				gcals[strings.ToLower(a.Name)], _ = c.store.Calendars(ctx, a.ID)
			}
		}
	}
	bySource := map[string][]ekCalendar{}
	for _, k := range snap.Calendars {
		bySource[k.Source] = append(bySource[k.Source], k)
	}
	preferred := ""
	for _, s := range snap.Sources {
		title := strings.ToLower(s.Title)
		match := ""
		for _, l := range logins {
			if strings.EqualFold(l.Email, title) {
				match = strings.ToLower(l.Email)
			}
		}
		googly := strings.Contains(title, "google") || strings.Contains(title, "gmail")
		if match == "" && googly {
			for email, cs := range gcals {
				if overlap(bySource[s.ID], cs) {
					match = email
				}
			}
		}
		// Google-like accounts wait for gcal's first sync to be compared.
		undecided := googly && len(gcals) == 0
		if match == "" && !undecided {
			continue
		}
		skip[s.ID] = true
		for _, k := range bySource[s.ID] {
			if !k.Default {
				continue
			}
			for _, g := range gcals[match] {
				if strings.EqualFold(g.Title, k.Title) && g.Writable {
					preferred = g.ID
				}
			}
		}
	}
	return skip, preferred
}

// overlap reports whether two accounts share a calendar title.
func overlap(eks []ekCalendar, cs []calendar.Calendar) bool {
	for _, k := range eks {
		for _, g := range cs {
			if strings.EqualFold(k.Title, g.Title) {
				return true
			}
		}
	}
	return false
}

func (c *Connector) sync(ctx context.Context) error {
	from, to := calendar.SyncWindow(c.now())
	snap, err := c.kit.Snapshot(window{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)})
	if err != nil {
		return err
	}
	skip, preferred := c.googleCopies(ctx, snap)
	var srcs []ekit.Source
	for _, s := range snap.Sources {
		if !skip[s.ID] {
			srcs = append(srcs, s)
		}
	}
	accts := ekit.Accounts(ID, srcs)
	calAccount := map[string]string{}
	cals := map[string][]calendar.Calendar{}
	for _, k := range snap.Calendars {
		a, ok := accts[k.Source]
		if !ok {
			continue
		}
		calAccount[k.ID] = a.ID
		cals[a.ID] = append(cals[a.ID], calendar.Calendar{ID: calendar.CalendarID(a.ID, k.ID), AccountID: a.ID, NativeID: k.ID,
			Title: k.Title, Color: k.Color, Default: k.Default, Writable: k.Writable})
	}
	events := map[string][]calendar.Event{}
	n := 0
	for _, e := range snap.Events {
		acct, ok := calAccount[e.Calendar]
		if !ok {
			continue
		}
		ce := c.event(acct, e)
		events[ce.CalendarID] = append(events[ce.CalendarID], ce)
		n++
	}
	var order []calendar.Account
	for _, a := range accts {
		// Accounts without calendars (e.g. Reminders-only) are not
		// calendar accounts.
		if len(cals[a.ID]) == 0 {
			continue
		}
		order = append(order, a)
		if err := c.store.PutAccount(ctx, a); err != nil {
			return err
		}
		if err := c.store.ReplaceCalendars(ctx, a.ID, cals[a.ID]); err != nil {
			return err
		}
		for _, k := range cals[a.ID] {
			if err := c.store.ReplaceEvents(ctx, k.ID, from, to, events[k.ID]); err != nil {
				return err
			}
		}
	}
	// Accounts that are gone (or now read through gcal) leave the index.
	if err := ekit.RemoveGone(ctx, c.store, ID, order); err != nil {
		return err
	}
	detail := fmt.Sprintf("Synced %d calendar(s) and %d event(s).", len(calAccount), n)
	if len(skip) > 0 {
		detail += " Google accounts in Calendar that are logged in to Middlebird are read through Google Calendar instead."
	}
	c.mu.Lock()
	c.calAccount, c.preferred = calAccount, preferred
	c.mu.Unlock()
	c.runner.Synced(order, detail, c.now())
	return nil
}

// nativeID makes an event's native ID: EventKit's event identifier, plus
// the original start for occurrences of recurring events. It is
// base64url-encoded because EventKit identifiers contain colons and
// slashes.
func nativeID(e ekEvent) string {
	raw := e.ID
	if e.Recurring {
		raw += "|" + e.Occurrence
	}
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// seriesOf is the identifier of the series an occurrence belongs to:
// EventKit gives changed occurrences their own identifier with a
// "/RID=<original start>" suffix.
func seriesOf(eventID string) string {
	base, _, _ := strings.Cut(eventID, "/RID=")
	return base
}

// splitNative undoes nativeID.
func splitNative(native string) (id, occurrence string, err error) {
	b, err := base64.RawURLEncoding.DecodeString(native)
	if err != nil {
		return "", "", errors.New("not an Apple Calendar event ID")
	}
	id, occurrence, _ = strings.Cut(string(b), "|")
	return id, occurrence, nil
}

func (c *Connector) event(accountID string, e ekEvent) calendar.Event {
	ce := calendar.Event{
		ID: calendar.EventID(accountID, nativeID(e)), AccountID: accountID, CalendarID: calendar.CalendarID(accountID, e.Calendar), NativeID: nativeID(e),
		Title: e.Title, Description: e.Notes, Location: e.Location, URL: e.URL, Status: e.Status, Free: e.Free,
		CreatedAt: connector.ParseUTC(e.CreatedAt), UpdatedAt: connector.ParseUTC(e.UpdatedAt),
	}
	if e.Recurring {
		ce.SeriesID = calendar.EventID(accountID, base64.RawURLEncoding.EncodeToString([]byte(seriesOf(e.ID))))
		ce.Recurrence = e.RRule
	}
	if e.AllDay {
		ce.When, _ = calendar.Days(e.StartDate, e.EndDate, c.store.Loc)
	} else {
		ce.When = calendar.Timed(connector.ParseUTC(e.Start), connector.ParseUTC(e.End))
	}
	for _, a := range e.Attendees {
		ce.Attendees = append(ce.Attendees, calendar.Attendee(a))
	}
	ce.MyResponse = calendar.MyResponseOf(ce.Attendees)
	return ce
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.runner.Health() }

// --- calendar.Source ---

// Name implements calendar.Source.
func (c *Connector) Name() string { return ID }

// Title implements calendar.Source.
func (c *Connector) Title() string { return "Apple Calendar" }

// Capabilities implements calendar.Source: EventKit has a URL field but
// cannot invite guests or answer invitations.
func (c *Connector) Capabilities() calendar.Capabilities { return calendar.Capabilities{URL: true} }

// DefaultCalendarID implements calendar.DefaultChooser: when Calendar's
// default calendar is in a Google account Middlebird reads through gcal, new
// events go to that Google calendar.
func (c *Connector) DefaultCalendarID(context.Context) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.preferred
}

// Status implements calendar.Source. Before the first sync there are no
// accounts yet, so the connector reports one placeholder with its state.
func (c *Connector) Status(context.Context) []calendar.AccountStatus { return c.runner.Status() }

// saved converts what the bridge returned for a change. EventKit does not
// report Middlebird's own changes, so it also asks for a re-read: a series
// changes more occurrences than the one returned.
func (c *Connector) saved(e ekEvent, err error) (calendar.Event, error) {
	if err != nil {
		return calendar.Event{}, err
	}
	changed.Notify()
	c.mu.Lock()
	acct, ok := c.calAccount[e.Calendar]
	c.mu.Unlock()
	if !ok {
		return calendar.Event{}, errors.New("the event was saved in a calendar Middlebird does not know yet; it appears after the next sync")
	}
	return c.event(acct, e), nil
}

// setWhen puts a span into a save request.
func setWhen(req *saveRequest, w calendar.When) {
	req.AllDay = &w.AllDay
	if w.AllDay {
		req.StartDate, req.EndDate = w.StartDate, w.EndDate
		return
	}
	req.Start, req.End = w.Start.Format(time.RFC3339), w.End.Format(time.RFC3339)
}

// Create implements calendar.Source.
func (c *Connector) Create(_ context.Context, cal calendar.Calendar, f calendar.Fields) (calendar.Event, error) {
	if err := c.runner.Ready(); err != nil {
		return calendar.Event{}, err
	}
	req := saveRequest{Calendar: &cal.NativeID, Title: &f.Title, Free: &f.Free}
	req.Notes, req.Location, req.URL, req.RRule = ekit.NonEmpty(f.Description), ekit.NonEmpty(f.Location), ekit.NonEmpty(f.URL), ekit.NonEmpty(f.Recurrence)
	setWhen(&req, f.When)
	return c.saved(c.kit.Save(req))
}

// Update implements calendar.Source. A change to the whole series is made
// on its first occurrence; new times move its start and end by as much as
// they move this occurrence's.
func (c *Connector) Update(_ context.Context, e calendar.Event, ch calendar.Changes, span string) (calendar.Event, error) {
	if err := c.runner.Ready(); err != nil {
		return calendar.Event{}, err
	}
	id, occ, err := splitNative(e.NativeID)
	if err != nil {
		return calendar.Event{}, err
	}
	if span == calendar.SpanSeries {
		id = seriesOf(id)
	}
	req := saveRequest{ID: id, Occurrence: occ, Span: span, Title: ch.Title, Notes: ch.Description, Location: ch.Location, URL: ch.URL, Free: ch.Free}
	if ch.CalendarID != nil {
		p, err := calendar.ParseID(*ch.CalendarID)
		if err != nil {
			return calendar.Event{}, err
		}
		req.Calendar = &p.Calendar
	}
	if ch.When != nil {
		if span == calendar.SpanSeries {
			ds, de := ch.When.Start.Sub(e.When.Start).Seconds(), ch.When.End.Sub(e.When.End).Seconds()
			req.Shift, req.ShiftEnd = &ds, &de
		} else {
			setWhen(&req, *ch.When)
		}
	}
	saved, err := c.saved(c.kit.Save(req))
	if err != nil || span != calendar.SpanSeries || occ == "" {
		return saved, err
	}
	// The bridge returns the series' first occurrence; the caller wants
	// this one, which moved with the series.
	if req.Shift != nil {
		occ = connector.ParseUTC(occ).Add(time.Duration(*req.Shift * float64(time.Second))).Format(time.RFC3339)
	}
	if got, err := c.saved(c.kit.Get(eventRef{ID: id, Occurrence: occ})); err == nil {
		return got, nil
	}
	return e, nil // the re-read brings it
}

// Delete implements calendar.Source.
func (c *Connector) Delete(_ context.Context, e calendar.Event, span string) error {
	if err := c.runner.Ready(); err != nil {
		return err
	}
	id, occ, err := splitNative(e.NativeID)
	if err != nil {
		return err
	}
	if span == calendar.SpanSeries {
		id = seriesOf(id)
	}
	err = c.kit.Delete(eventRef{ID: id, Occurrence: occ, Span: span})
	changed.Notify()
	return err
}
