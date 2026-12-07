package google

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

func TestParseClientFile(t *testing.T) {
	for _, in := range []string{`{"client_id":"id","client_secret":"s"}`, `{"installed":{"client_id":"id","client_secret":"s"}}`} {
		c, err := ParseClientFile([]byte(in))
		if err != nil || c.ClientID != "id" || c.ClientSecret != "s" {
			t.Errorf("%s: %+v %v", in, c, err)
		}
	}
	if c, err := ParseClientFile([]byte(`{"client_id":"id"}`)); err != nil || c.ClientSecret != "" {
		t.Errorf("gog flat = %+v %v", c, err)
	}
	if _, err := ParseClientFile([]byte(`{}`)); err == nil {
		t.Error("empty file accepted")
	}
	s, err := GogClientSecret(func(svc, acct string) (string, error) {
		if svc != "gogcli" || acct != "client/default/client-secret" {
			t.Errorf("read %s/%s", svc, acct)
		}
		return "GOCSPX-x\n", nil
	})
	if err != nil || s != "GOCSPX-x" {
		t.Errorf("gog secret = %q %v", s, err)
	}
}

func TestSetupImportsGogClient(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(path, []byte(`{"client_id":"123.apps.googleusercontent.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sec := secrets.NewMemory()
	var out strings.Builder
	err := Setup(SetupOptions{Path: path, Secrets: sec, Out: &out, GogSecret: func() (string, error) { return "GOCSPX-s", nil }})
	if err != nil {
		t.Fatal(err)
	}
	c, err := LoadClient(sec)
	if err != nil || c.ClientID != "123.apps.googleusercontent.com" || c.ClientSecret != "GOCSPX-s" {
		t.Errorf("client = %+v %v", c, err)
	}
	if strings.Contains(out.String(), "GOCSPX") {
		t.Error("secret printed")
	}
	if err := Setup(SetupOptions{Path: path, Secrets: sec, Out: &out}); err == nil {
		t.Error("setup without a secret succeeded")
	}
}

func TestRefreshLifetime(t *testing.T) {
	tok := (&oauth2.Token{}).WithExtra(map[string]any{"refresh_token_expires_in": float64(604799)})
	if d := RefreshLifetime(tok); d != 604799*time.Second {
		t.Errorf("lifetime = %v", d)
	}
	if d := RefreshLifetime(&oauth2.Token{}); d != 0 {
		t.Errorf("unlimited = %v", d)
	}
}

func TestRateLimited(t *testing.T) {
	now := time.Date(2026, 10, 29, 16, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		err     error
		limited bool
	}{
		{"429", &googleapi.Error{Code: 429}, true},
		{"403 user rate", &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "userRateLimitExceeded"}}}, true},
		{"403 scope", &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "insufficientPermissions"}}}, false},
		{"500", &googleapi.Error{Code: 500}, false},
		{"other", errors.New("boom"), false},
	}
	for _, c := range cases {
		if got, _ := RateLimited(c.err); got != c.limited {
			t.Errorf("%s: limited = %v, want %v", c.name, got, c.limited)
		}
	}
	if d := retryAfter("120", "", now); d != 2*time.Minute {
		t.Errorf("Retry-After seconds: %s", d)
	}
	if d := retryAfter("", "User-rate limit exceeded.  Retry after 2026-10-29T16:15:00.000Z", now); d != 15*time.Minute {
		t.Errorf("Gmail's retry-after text: %s", d)
	}
	if d := retryAfter("", "Quota exceeded", now); d != 0 {
		t.Errorf("no hint: %s", d)
	}
}

func TestAllPages(t *testing.T) {
	type page struct {
		items []int
		next  string
	}
	pages := map[string]page{"": {[]int{1, 2}, "b"}, "b": {[]int{3}, ""}}
	items := func(p page) ([]int, string) { return p.items, p.next }
	got, err := AllPages(context.Background(), nil, func(token string) (page, error) { return pages[token], nil }, items)
	if err != nil || len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Errorf("AllPages = %v %v", got, err)
	}
	boom := errors.New("boom")
	_, err = AllPages(context.Background(), nil, func(token string) (page, error) {
		if token == "b" {
			return page{}, boom
		}
		return pages[token], nil
	}, items)
	if !errors.Is(err, boom) {
		t.Errorf("page 2 error = %v", err)
	}
}
