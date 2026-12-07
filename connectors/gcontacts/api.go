package gcontacts

import (
	"context"
	"net/http"

	"google.golang.org/api/option"
	people "google.golang.org/api/people/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
)

// api is the part of the Google People API Middlebird uses. The real
// implementation is rate-limited and retries throttling; tests use a fake.
type api interface {
	// Contacts returns the user's contacts.
	Contacts(ctx context.Context) ([]*people.Person, error)
	// OtherContacts returns the people Gmail saved from mail the user
	// exchanged.
	OtherContacts(ctx context.Context) ([]*people.Person, error)
}

// The People API allows 90 reads a minute per user; Middlebird reads a few
// pages every quarter hour.
const (
	callsPerSecond = 1
	callsBurst     = 5
	pageSize       = 1000
	fields         = "names,nicknames,organizations,emailAddresses,phoneNumbers,photos"
)

// pace is how every call of one account is paced (see google.Pace).
var pace = google.Pace(callsPerSecond, callsBurst)

type peopleAPI struct {
	svc  *people.Service
	pace *connector.Pacer
}

func newPeopleAPI(ctx context.Context, _ google.Account, hc *http.Client, p *connector.Pacer) (api, error) {
	svc, err := people.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &peopleAPI{svc: svc, pace: p}, nil
}

func (a *peopleAPI) Contacts(ctx context.Context) ([]*people.Person, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*people.ListConnectionsResponse, error) {
		c := a.svc.People.Connections.List("people/me").PersonFields(fields).PageSize(pageSize).Context(ctx)
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *people.ListConnectionsResponse) ([]*people.Person, string) {
		return r.Connections, r.NextPageToken
	})
}

func (a *peopleAPI) OtherContacts(ctx context.Context) ([]*people.Person, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*people.ListOtherContactsResponse, error) {
		c := a.svc.OtherContacts.List().ReadMask("names,emailAddresses,phoneNumbers,photos").PageSize(pageSize).Context(ctx)
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *people.ListOtherContactsResponse) ([]*people.Person, string) {
		return r.OtherContacts, r.NextPageToken
	})
}
