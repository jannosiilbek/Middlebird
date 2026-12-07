package google

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	gt "google.golang.org/api/tasks/v1"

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
	const token = "continue+/="
	for _, tc := range []struct {
		name          string
		continuations []int
	}{
		{"all pages", []int{http.StatusOK}},
		{"second page fails", []int{http.StatusNotFound}},
		{"second page retries", []int{http.StatusServiceUnavailable, http.StatusOK}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			wantCalls := 1 + len(tc.continuations)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := int(calls.Add(1))
				if call > wantCalls {
					t.Errorf("unexpected request %d", call)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				q := r.URL.Query()
				if q.Get("maxResults") != "17" || q.Get("showDeleted") != "true" {
					t.Errorf("list parameters changed: %s", r.URL.RawQuery)
				}
				w.Header().Set("Content-Type", "application/json")
				if call == 1 {
					if q.Has("pageToken") {
						t.Errorf("first request has a page token: %v", q["pageToken"])
					}
					_, _ = io.WriteString(w, `{"items":[{"id":"a"}],"nextPageToken":"continue+/="}`)
					return
				}
				if !slices.Equal(q["pageToken"], []string{token}) {
					t.Errorf("request %d page token = %v, want %q", call, q["pageToken"], token)
				}
				w.WriteHeader(tc.continuations[call-2])
				_, _ = io.WriteString(w, `{"items":[{"id":"b"}]}`)
			}))
			defer srv.Close()
			ctx := t.Context()
			svc, err := gt.NewService(ctx, option.WithEndpoint(srv.URL+"/"), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			req := svc.Tasks.List("list").MaxResults(17).ShowDeleted(true).Context(ctx)
			got, err := AllPages(ctx, nil, req.Do, func(r *gt.Tasks) ([]*gt.Task, string) { return r.Items, r.NextPageToken })
			if n := int(calls.Load()); n != wantCalls {
				t.Errorf("request count = %d, want %d", n, wantCalls)
			}
			if tc.continuations[len(tc.continuations)-1] != http.StatusOK {
				if !IsNotFound(err) || got != nil {
					t.Errorf("partial list on failure: %v, %v", got, err)
				}
			} else if err != nil || len(got) != 2 || got[0].Id != "a" || got[1].Id != "b" {
				t.Errorf("AllPages = %v, %v", got, err)
			}
		})
	}
}
