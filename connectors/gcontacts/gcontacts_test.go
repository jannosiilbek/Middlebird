package gcontacts

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	people "google.golang.org/api/people/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

func newTest(t *testing.T, fake *Fake, scopes []string) (*Connector, *messaging.Store) {
	t.Helper()
	ctx := context.Background()
	sec := secrets.NewMemory()
	_ = sec.Set(google.SecretClient, `{"client_id":"id","client_secret":"s"}`)
	_ = sec.Set(google.SecretTokenPfx+"work", `{"refresh_token":"r"}`)
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@work.example", LoginAt: time.Now(), Scopes: scopes}})
	_ = sec.Set(google.SecretAccounts, string(b))
	s, err := messaging.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := New()
	c.log, c.secrets, c.store = slog.New(slog.DiscardHandler), sec, s
	c.poll, c.every = 20*time.Millisecond, 20*time.Millisecond
	c.newAPI = func(context.Context, google.Account, *http.Client, *connector.Pacer) (api, error) { return fake, nil }
	c.startLoop()
	t.Cleanup(func() { _ = c.Stop(ctx); _ = s.Close() })
	return c, s
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func state(c *Connector) (string, string) {
	sts := c.Status(context.Background())
	if len(sts) == 0 {
		return "", ""
	}
	return sts[0].State, sts[0].Detail
}

func TestSync(t *testing.T) {
	ctx := context.Background()
	fake := NewFake("me@example.com")
	fake.contacts = []*people.Person{person("people/c1", "Mari Example", "+1 202 555 0144", ""), person("people/c2", "Nobody", "", "")}
	fake.other = []*people.Person{person("otherContacts/c9", "Ann", "", "ann@example.org")}
	var failing atomic.Bool
	fake.Fault = func(string) error {
		if failing.Load() {
			return googlefake.Error(googlefake.Unreachable, "boom")
		}
		return nil
	}
	fake.contacts[0].Photos = []*people.Photo{{Url: "https://photos/default", Default: true}, {Url: "https://photos/mari"}}
	fake.contacts[1].Photos = []*people.Photo{{Url: "https://photos/letter", Default: true}}
	c, s := newTest(t, fake, nil)
	c.get = func(_ context.Context, url string) ([]byte, error) { return []byte(url), nil }
	waitFor(t, "sync", func() bool { st, _ := state(c); return st == sources.AccountOK })
	if got, err := c.Photo(ctx, "gcontacts:work/people/c1"); err != nil || string(got) != "https://photos/mari" {
		t.Errorf("photo = %q, %v", got, err)
	}
	if _, err := c.Photo(ctx, "gcontacts:work/otherContacts/c9"); !errors.Is(err, messaging.ErrNotFound) {
		t.Errorf("no photo = %v", err)
	}
	n, err := s.CardCounts(ctx)
	if err != nil || n["gcontacts:work"] != 2 {
		t.Fatalf("cards = %v, %v", n, err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	ms, err := s.FindPeople(ctx, messaging.PeopleQuery{Text: "ann@example.org"})
	if err != nil || len(ms) != 1 || ms[0].Name != "Ann" || ms[0].Handles[0].ID != "gcontacts:work/otherContacts/c9" {
		t.Errorf("other contact = %+v, %v", ms, err)
	}
	accts, _ := s.ContactAccounts(ctx)
	if len(accts) != 1 || accts[0].Name != "me@work.example" {
		t.Errorf("accounts = %+v", accts)
	}
	// A failed read keeps the cards.
	failing.Store(true)
	waitFor(t, "error", func() bool { st, _ := state(c); return st == sources.AccountError })
	if n, _ := s.CardCounts(ctx); n["gcontacts:work"] != 2 {
		t.Errorf("after a failed read = %v", n)
	}
}

func TestScopes(t *testing.T) {
	// A login from before contacts were requested is reported without a call.
	c, _ := newTest(t, NewFake("me@example.com"), []string{google.ScopeGmail})
	waitFor(t, "not granted", func() bool { st, _ := state(c); return st == sources.AccountAuthError })
	if _, d := state(c); !strings.Contains(d, "middlebird gmail login --alias work") {
		t.Errorf("detail = %q", d)
	}
	// Other contacts refused: contacts still sync.
	fake := NewFake("me@example.com")
	fake.contacts = []*people.Person{person("people/c1", "Mari Example", "+1 202 555 0144", "")}
	fake.Fault = func(op string) error {
		if op == "OtherContacts" {
			return googlefake.Error(googlefake.ScopeMissing, "other contacts")
		}
		return nil
	}
	c2, _ := newTest(t, fake, nil)
	waitFor(t, "sync", func() bool { st, _ := state(c2); return st == sources.AccountOK })
	if _, d := state(c2); !strings.Contains(d, "Other contacts") {
		t.Errorf("detail = %q", d)
	}
}
