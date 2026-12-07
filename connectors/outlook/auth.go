package outlook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"golang.org/x/oauth2"
)

// Account describes a connected mailbox without exposing its credentials.
// Owner is the stable user ID returned by Graph /me; an email address can change.
type Account struct {
	Alias, Owner, Email string
	Write, Send         bool
}

// Login replaces the generation. Refresh retains it, so an old worker can
// never adopt another login, even if the alias and owner stay the same.
type grant struct {
	Account
	App        publicApp
	Generation string
	Refresh    string
}

type publicApp struct {
	ClientID, Tenant string
}

const appKey = "outlook/public-app"

func grantKey(alias string) string { return "outlook/login/" + alias }

func readSecret(s secrets.Store, key string, value any) error {
	v, err := s.Get(key)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(v), value); err != nil {
		return errors.New("unreadable Outlook authorization in secret store")
	}
	return nil
}

func saveSecret(s secrets.Store, key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.Set(key, string(b))
}

func loadGrant(s secrets.Store, alias string) (grant, error) {
	var g grant
	if !email.ValidAlias(alias) {
		return g, errors.New("invalid Outlook account alias")
	}
	if err := readSecret(s, grantKey(alias), &g); err != nil {
		return grant{}, err
	}
	if g.Alias != alias || g.Owner == "" || g.Generation == "" || g.Refresh == "" || !g.App.valid() {
		return grant{}, errors.New("incomplete Outlook authorization; log in again")
	}
	return g, nil
}

func accountDir(dir, alias string) string { return filepath.Join(dir, "accounts", alias) }

// Accounts returns active aliases in name order. The directory is a catalogue;
// login secrets are kept in the installation's secret store.
func Accounts(dir string, s secrets.Store) ([]Account, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "accounts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Account
	for _, entry := range entries {
		if !entry.IsDir() || !email.ValidAlias(entry.Name()) {
			continue
		}
		g, err := loadGrant(s, entry.Name())
		if errors.Is(err, secrets.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, g.Account)
	}
	return out, nil
}

func lockAccount(ctx context.Context, dir, alias string) (*flock.Lock, error) {
	if !email.ValidAlias(alias) {
		return nil, errors.New("invalid Outlook account alias")
	}
	for {
		lock, err := flock.AcquireDir(accountDir(dir, alias), flock.ErrLocked)
		if !errors.Is(err, flock.ErrLocked) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Use a bounded HTTP client for OAuth and never follow a redirect with login
// secrets. A context-supplied transport lets tests exercise both protocols.
func authHTTP(ctx context.Context) *http.Client {
	transport := http.DefaultTransport
	if c, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok && c.Transport != nil {
		transport = c.Transport
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// AuthorizedClient opens a Graph client for this login. Reuse it for an
// account's worker so its short-lived access token stays in memory.
func AuthorizedClient(ctx context.Context, dir string, s secrets.Store, a Account) (*http.Client, error) {
	g, err := loadGrant(s, a.Alias)
	if err != nil {
		return nil, err
	}
	if g.Account != a {
		return nil, errors.New("the Outlook account authorization changed; reopen the account")
	}
	hc := authHTTP(ctx)
	return &http.Client{Transport: &graphAuth{dir: dir, secrets: s, alias: a.Alias, generation: g.Generation, http: hc},
		Timeout: time.Minute, CheckRedirect: hc.CheckRedirect}, nil
}

type graphAuth struct {
	dir, alias, generation string
	secrets                secrets.Store
	http                   *http.Client
	mu                     sync.Mutex
	token                  *oauth2.Token
}

func (a *graphAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "graph.microsoft.com" || req.URL.User != nil {
		return nil, beforeSubmission(errors.New("use Outlook credentials only with Microsoft Graph"))
	}
	token, err := a.access(req.Context())
	if err != nil {
		return nil, beforeSubmission(err)
	}
	r := req.Clone(req.Context())
	token.SetAuthHeader(r)
	return a.http.Transport.RoundTrip(r)
}

func (a *graphAuth) current() (grant, error) {
	g, err := loadGrant(a.secrets, a.alias)
	if err == nil && g.Generation != a.generation {
		return grant{}, errors.New("the Outlook login changed; reopen the account")
	}
	return g, err
}

func (a *graphAuth) access(ctx context.Context) (*oauth2.Token, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token.Valid() {
		// Logout and relogin invalidate even an unexpired local access token.
		_, err := a.current()
		return a.token, err
	}
	lock, err := lockAccount(ctx, a.dir, a.alias)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	g, err := a.current()
	if err != nil {
		return nil, err
	}
	conf := g.App.config(g.Write, g.Send)
	ctx = context.WithValue(ctx, oauth2.HTTPClient, a.http)
	t, err := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: g.Refresh}).Token()
	if err != nil {
		return nil, authFailure(ctx, "refresh", err)
	}
	if t.RefreshToken != "" && t.RefreshToken != g.Refresh {
		g.Refresh = t.RefreshToken
		if err := saveSecret(a.secrets, grantKey(a.alias), g); err != nil {
			return nil, err
		}
	}
	if err := checkToken(t, g.Write, g.Send); err != nil {
		return nil, err
	}
	a.token = t
	return t, nil
}

func checkToken(t *oauth2.Token, write, send bool) error {
	if t == nil || t.AccessToken == "" || t.Expiry.IsZero() || !strings.EqualFold(t.Type(), "Bearer") {
		return errors.New("incomplete bearer token from Microsoft")
	}
	// A token response can omit scope when it equals the requested scope
	// (RFC 6749 section 5.1). Otherwise check the actual delegated grant.
	v := t.Extra("scope")
	if v == nil {
		return nil
	}
	scope, _ := v.(string)
	granted := map[string]bool{}
	for _, s := range strings.Fields(scope) {
		granted[strings.TrimPrefix(strings.ToLower(s), "https://graph.microsoft.com/")] = true
	}
	if !granted["user.read"] || (!granted["mail.read"] && !granted["mail.readwrite"]) || (write && !granted["mail.readwrite"]) || (send && !granted["mail.send"]) {
		return errors.New("missing consent for the requested Outlook permissions; log in again")
	}
	return nil
}

// Provider error bodies can include private details. Report only known
// actionable categories, never the received body or OAuth error description.
func authFailure(ctx context.Context, step string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var e *oauth2.RetrieveError
	if errors.As(err, &e) {
		switch e.ErrorCode {
		case "invalid_grant", "interaction_required", "expired_token":
			return errors.New("the Microsoft authorization expired or was revoked; log in again")
		case "access_denied", "authorization_declined":
			return errors.New("the Microsoft authorization was declined")
		}
	}
	return fmt.Errorf("mailbox authorization failed during %s", step)
}
