// Package gcontacts brings Google Contacts into Middlebird for every Google
// account logged in to Middlebird (the same logins as Gmail, see package
// google): the account's contacts and its "Other contacts", the people
// Gmail saved from mail the user exchanged. Their cards are kept in the
// shared index, where they join the chat and email handles that carry
// their numbers and addresses (see package contacts). It reads through
// the official People API, read-only, about every quarter hour. It has no
// tools of its own; the contacts_* tools use it.
package gcontacts

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	people "google.golang.org/api/people/v1"

	gapi "github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/contacts"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "gcontacts"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the contacts tools read Google Contacts.
	ScopeRead = "gcontacts:read"

	// accountPoll is how often the connector looks for new or removed logins.
	accountPoll = 15 * time.Second
	// syncEvery is how often each account is read again.
	syncEvery = 15 * time.Minute
)

// Connector implements connector.Connector and contacts.Source.
type Connector struct {
	connector.SourceOnly

	log     *slog.Logger
	secrets secrets.Store
	store   *messaging.Store

	// newAPI builds an account's API client; tests replace it.
	newAPI func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (api, error)
	poll   time.Duration
	every  time.Duration
	pool   *google.Pool[api]
	// get fetches photos; tests replace it.
	get func(ctx context.Context, url string) ([]byte, error)

	mu sync.Mutex
	// photos are the photo URLs of the cards, by card handle ID, from the
	// last sync of each account.
	photos map[string]string
}

// New returns the Google Contacts connector. It does nothing until Start.
func New() *Connector {
	return &Connector{log: slog.Default(), newAPI: newPeopleAPI, get: fetch, poll: accountPoll, every: syncEvery}
}

// UseFakes makes each account's Google Contacts the fake that fakes returns for
// its alias instead of Google's API (Middlebird's simulator). It returns c.
func (c *Connector) UseFakes(fakes func(alias string) *Fake) *Connector {
	c.newAPI = google.Fake(func(alias string) api { return fakes(alias) })
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Google Contacts",
		Version: Version,
		Description: "The user's Google Contacts and Other contacts in every Google account logged in to Middlebird, read-only through the official People API. " +
			"Its cards are used through the contacts_* tools.",
		Capabilities: []string{"contacts_source", "read"},
	}
}

// Start opens the shared index, registers the source and reads every
// logged-in account in the background.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log, c.secrets = env.Logger, env.Secrets
	return contacts.Lifecycle.Start(ctx, env.DataDir, c, &c.store, c.startLoop)
}

func (c *Connector) startLoop() {
	c.pool = &google.Pool[api]{
		Source: ID, Product: "Google Contacts", Scope: google.ScopeContacts, Secrets: c.secrets, Log: c.log, Pace: pace, Poll: c.poll, Every: c.every,
		Connect: c.newAPI, Sync: c.sync,
	}
	c.pool.Start()
}

// Stop stops syncing and closes the index.
func (c *Connector) Stop(context.Context) error {
	return contacts.Lifecycle.Stop(c, &c.store, c.pool.Stop)
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.pool.Health() }

// Name implements contacts.Source.
func (c *Connector) Name() string { return ID }

// Title implements contacts.Source.
func (c *Connector) Title() string { return "Google Contacts" }

// Status implements contacts.Source.
func (c *Connector) Status(context.Context) []sources.AccountStatus { return c.pool.Status() }

// sync reads an account's contacts, and its Other contacts when the login
// allows them, and replaces the account's cards. A failed read changes
// nothing.
func (c *Connector) sync(ctx context.Context, a *google.PoolAccount[api]) (string, error) {
	cl := a.State()
	ps, err := cl.Contacts(ctx)
	if err != nil {
		return "", err
	}
	note := ""
	if a.Entry.Granted(google.ScopeOtherContacts) {
		other, err := cl.OtherContacts(ctx)
		switch {
		case google.IsScopeError(err):
			note = " Other contacts are not allowed by this login."
		case err != nil:
			return "", err
		default:
			ps = append(ps, other...)
		}
	}
	acct := a.Account()
	cards := make([]messaging.ContactCard, 0, len(ps))
	photos := map[string]string{}
	for _, p := range ps {
		if cd, ok := card(p); ok {
			cards = append(cards, cd)
			if u := photoURL(p); u != "" {
				photos[messaging.CardID(acct.ID, cd.ID)] = u
			}
		}
	}
	if err := c.store.Batch(ctx, func(b *messaging.Batch) error {
		if err := b.PutContactAccount(ctx, acct); err != nil {
			return err
		}
		return b.SetContactCards(ctx, acct.ID, cards)
	}); err != nil {
		return "", err
	}
	c.mu.Lock()
	maps.DeleteFunc(c.photos, func(id, _ string) bool { return strings.HasPrefix(id, acct.ID+"/") })
	if c.photos == nil {
		c.photos = map[string]string{}
	}
	maps.Copy(c.photos, photos)
	c.mu.Unlock()
	return fmt.Sprintf("%d card(s) with a phone number or email.%s", len(cards), note), nil
}

// photoURL is the URL of a person's own photo, not Google's default
// letter image.
func photoURL(p *people.Person) string {
	for _, ph := range p.Photos {
		if ph != nil && !ph.Default && ph.Url != "" {
			return ph.Url
		}
	}
	return ""
}

// Photo implements contacts.Source: the card's photo from Google, as of
// the account's last sync.
func (c *Connector) Photo(ctx context.Context, cardID string) ([]byte, error) {
	c.mu.Lock()
	u := c.photos[cardID]
	c.mu.Unlock()
	if u == "" {
		return nil, messaging.ErrNotFound
	}
	return c.get(ctx, u)
}

// photoClient fetches photos, which Google serves without a login.
var photoClient = &http.Client{Timeout: 30 * time.Second}

// fetch GETs a photo, up to the largest file Middlebird returns.
func fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := photoClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch the photo from Google: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch the photo from Google: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, gapi.MaxFileBytes+1))
}

// card converts a Google person; ok is false without phones and emails.
func card(p *people.Person) (messaging.ContactCard, bool) {
	// Other contacts are the ones Google makes from mail the user exchanged.
	cd := messaging.ContactCard{ID: p.ResourceName, Suggested: strings.HasPrefix(p.ResourceName, "otherContacts/")}
	for _, n := range p.Names {
		if n != nil && strings.TrimSpace(n.DisplayName) != "" {
			cd.Name = strings.TrimSpace(n.DisplayName)
			break
		}
	}
	if cd.Name == "" {
		for _, n := range p.Nicknames {
			if n != nil && n.Value != "" {
				cd.Name = n.Value
				break
			}
		}
	}
	for _, o := range p.Organizations {
		if o != nil && o.Name != "" {
			cd.Organization = o.Name
			break
		}
	}
	if cd.Name == "" {
		cd.Name = cd.Organization
	}
	for _, ph := range p.PhoneNumbers {
		if ph == nil {
			continue
		}
		v := ph.CanonicalForm // E.164 when Google could parse it
		if v == "" {
			v = ph.Value
		}
		cd.Phones = append(cd.Phones, v)
	}
	for _, e := range p.EmailAddresses {
		if e != nil && e.Value != "" {
			cd.Emails = append(cd.Emails, e.Value)
		}
	}
	return cd, cd.ID != "" && len(cd.Phones)+len(cd.Emails) > 0
}
