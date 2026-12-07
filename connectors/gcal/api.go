package gcal

import (
	"context"
	"net/http"

	gc "google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
)

// api is the part of the Google Calendar API Middlebird uses. The real
// implementation is rate-limited and retries throttling; tests use a fake.
type api interface {
	Calendars(ctx context.Context) ([]*gc.CalendarListEntry, error)
	// Events returns a calendar's events overlapping [timeMin, timeMax)
	// with recurring events expanded; with updatedMin (RFC 3339) only those
	// changed since, cancelled ones included.
	Events(ctx context.Context, calendarID, timeMin, timeMax, updatedMin string) ([]*gc.Event, error)
	Get(ctx context.Context, calendarID, eventID string) (*gc.Event, error)
	// Insert, Patch, Move and Delete take sendUpdates: "all" emails the
	// guests, "none" does not.
	Insert(ctx context.Context, calendarID string, e *gc.Event, sendUpdates string) (*gc.Event, error)
	Patch(ctx context.Context, calendarID, eventID string, e *gc.Event, sendUpdates string) (*gc.Event, error)
	Move(ctx context.Context, calendarID, eventID, dest, sendUpdates string) (*gc.Event, error)
	Delete(ctx context.Context, calendarID, eventID, sendUpdates string) error
}

// Google Calendar allows about 10 requests a second per user; Middlebird stays
// below.
const (
	callsPerSecond = 5
	callsBurst     = 10
	pageSize       = 2500
)

// pace is how every call of one account is paced (see google.Pace).
var pace = google.Pace(callsPerSecond, callsBurst)

type calendarAPI struct {
	svc  *gc.Service
	pace *connector.Pacer
}

func newCalendarAPI(ctx context.Context, _ google.Account, hc *http.Client, p *connector.Pacer) (api, error) {
	svc, err := gc.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &calendarAPI{svc: svc, pace: p}, nil
}

func (a *calendarAPI) Calendars(ctx context.Context) ([]*gc.CalendarListEntry, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*gc.CalendarList, error) {
		c := a.svc.CalendarList.List().MaxResults(250).Context(ctx)
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *gc.CalendarList) ([]*gc.CalendarListEntry, string) { return r.Items, r.NextPageToken })
}

func (a *calendarAPI) Events(ctx context.Context, calendarID, timeMin, timeMax, updatedMin string) ([]*gc.Event, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*gc.Events, error) {
		c := a.svc.Events.List(calendarID).SingleEvents(true).TimeMin(timeMin).TimeMax(timeMax).MaxResults(pageSize).Context(ctx)
		if updatedMin != "" {
			c = c.UpdatedMin(updatedMin).ShowDeleted(true)
		}
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *gc.Events) ([]*gc.Event, string) { return r.Items, r.NextPageToken })
}

func (a *calendarAPI) Get(ctx context.Context, calendarID, eventID string) (*gc.Event, error) {
	return google.Call(ctx, a.pace, 1, func() (*gc.Event, error) { return a.svc.Events.Get(calendarID, eventID).Context(ctx).Do() })
}

func (a *calendarAPI) Insert(ctx context.Context, calendarID string, e *gc.Event, sendUpdates string) (*gc.Event, error) {
	return google.Call(ctx, a.pace, 1, func() (*gc.Event, error) {
		return a.svc.Events.Insert(calendarID, e).SendUpdates(sendUpdates).Context(ctx).Do()
	})
}

func (a *calendarAPI) Patch(ctx context.Context, calendarID, eventID string, e *gc.Event, sendUpdates string) (*gc.Event, error) {
	return google.Call(ctx, a.pace, 1, func() (*gc.Event, error) {
		return a.svc.Events.Patch(calendarID, eventID, e).SendUpdates(sendUpdates).Context(ctx).Do()
	})
}

func (a *calendarAPI) Move(ctx context.Context, calendarID, eventID, dest, sendUpdates string) (*gc.Event, error) {
	return google.Call(ctx, a.pace, 1, func() (*gc.Event, error) {
		return a.svc.Events.Move(calendarID, eventID, dest).SendUpdates(sendUpdates).Context(ctx).Do()
	})
}

func (a *calendarAPI) Delete(ctx context.Context, calendarID, eventID, sendUpdates string) error {
	_, err := google.Call(ctx, a.pace, 1, func() (struct{}, error) {
		return struct{}{}, a.svc.Events.Delete(calendarID, eventID).SendUpdates(sendUpdates).Context(ctx).Do()
	})
	return err
}
