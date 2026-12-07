package outlook

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"golang.org/x/oauth2"
)

const testClientID = "abc12345-1111-2222-3333-444444444444"

type authTransport func(*http.Request) (*http.Response, error)

func (f authTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func oauthResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestOutlookDelegatedLoginRefreshAndLogout(t *testing.T) {
	dir := t.TempDir()
	store := secrets.NewMemory()
	if err := Configure(store, testClientID, ""); err != nil {
		t.Fatal(err)
	}
	scope := "offline_access User.Read Mail.Read"
	owner := "stable-user"
	var refreshes, reads atomic.Int32
	block, started := make(chan struct{}), make(chan struct{})
	transport := authTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected scheme")
		}
		switch r.URL.Host + r.URL.Path {
		case "login.microsoftonline.com/common/oauth2/v2.0/devicecode":
			if got := r.FormValue("scope"); got != scope {
				t.Errorf("device scopes = %q, want %q", got, scope)
			}
			return oauthResponse(`{"device_code":"test-device","user_code":"TEST","verification_uri":"https://microsoft.com/devicelogin","expires_in":120,"interval":1}`), nil
		case "login.microsoftonline.com/common/oauth2/v2.0/token":
			if r.FormValue("client_id") != testClientID || r.FormValue("client_secret") != "" || r.Header.Get("Authorization") != "" {
				return nil, fmt.Errorf("unexpected client authentication")
			}
			switch r.FormValue("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if r.FormValue("device_code") != "test-device" {
					return nil, fmt.Errorf("unexpected device code")
				}
				return oauthResponse(fmt.Sprintf(`{"access_token":"initial","refresh_token":"refresh0","expires_in":3600,"scope":%q}`, scope)), nil
			case "refresh_token":
				n := refreshes.Add(1)
				if r.FormValue("refresh_token") != fmt.Sprintf("refresh%d", n-1) {
					return nil, fmt.Errorf("a stale refresh token was used")
				}
				if n == 3 {
					close(started)
					<-block
				}
				return oauthResponse(fmt.Sprintf(`{"access_token":"token%d","refresh_token":"refresh%d","expires_in":3600,"token_type":"Bearer","scope":"User.Read Mail.Read"}`, n, n)), nil
			}
		case "graph.microsoft.com/v1.0/me":
			if r.Header.Get("Authorization") != "Bearer initial" || r.URL.Query().Get("$select") != "id,mail,userPrincipalName" {
				return nil, fmt.Errorf("unexpected profile request")
			}
			return oauthResponse(fmt.Sprintf(`{"id":%q,"mail":null,"userPrincipalName":"jane+suite@example.org"}`, owner)), nil
		case "graph.microsoft.com/v1.0/me/messages":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token") {
				return nil, fmt.Errorf("missing access token")
			}
			reads.Add(1)
			return oauthResponse("{}"), nil
		}
		return nil, fmt.Errorf("unexpected HTTP destination or grant")
	})
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: transport})
	var out bytes.Buffer
	if err := Login(ctx, dir, store, "test", false, false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "test-device") || strings.Contains(out.String(), "refresh") {
		t.Fatal("terminal exposed an OAuth credential")
	}
	accounts, err := Accounts(dir, store)
	want := Account{Alias: "test", Owner: owner, Email: "jane+suite@example.org"}
	if err != nil || !slices.Equal(accounts, []Account{want}) {
		t.Fatalf("accounts = %+v, %v", accounts, err)
	}
	client := func() *http.Client {
		hc, err := AuthorizedClient(ctx, dir, store, want)
		if err != nil {
			t.Fatal(err)
		}
		return hc
	}
	read := func(hc *http.Client, host string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/v1.0/me/messages", nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	hc := client()
	if err := read(hc, "unrelated.invalid"); err == nil || refreshes.Load() != 0 {
		t.Fatal("credential was used outside Graph")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := read(hc, "graph.microsoft.com"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if reads.Load() != 8 || refreshes.Load() != 1 {
		t.Fatalf("concurrent reads = %d, refreshes = %d", reads.Load(), refreshes.Load())
	}
	if err := read(client(), "graph.microsoft.com"); err != nil || refreshes.Load() != 2 {
		t.Fatalf("refresh from persisted rotated grant = %v", err)
	}

	// Simulate a different worker refreshing while the CLI logs out.
	refreshClient := client()
	done := make(chan error, 1)
	go func() { done <- read(refreshClient, "graph.microsoft.com") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start")
	}
	loggedOut := make(chan error, 1)
	go func() { loggedOut <- Logout(dir, store, "test") }()
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-loggedOut; err != nil {
		t.Fatal(err)
	}
	if got, err := Accounts(dir, store); err != nil || len(got) != 0 {
		t.Fatalf("grant resurrected after logout: %+v, %v", got, err)
	}
	if err := read(hc, "graph.microsoft.com"); err == nil {
		t.Fatal("cached client used after logout")
	}
	owner = "another-user"
	if err := Login(ctx, dir, store, "test", false, false, io.Discard); err == nil {
		t.Fatal("another user could reuse the alias after logout")
	}
	owner = want.Owner
	scope = "offline_access User.Read Mail.ReadWrite Mail.Send"
	if err := Login(ctx, dir, store, "test", true, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := read(hc, "graph.microsoft.com"); err == nil {
		t.Fatal("stale worker adopted a replacement login")
	}
	accounts, err = Accounts(dir, store)
	if err != nil || len(accounts) != 1 || !accounts[0].Write || !accounts[0].Send {
		t.Fatalf("opt-in grant missing: %+v, %v", accounts, err)
	}
}

func TestOutlookLoginValidation(t *testing.T) {
	store := secrets.NewMemory()
	dir := t.TempDir()
	if err := Configure(store, testClientID, "untrusted.invalid/path"); err == nil {
		t.Error("accepted a non-tenant identifier")
	}
	if err := Login(t.Context(), dir, store, "../escape", false, false, io.Discard); err == nil {
		t.Error("accepted unsafe alias")
	}
	if err := Logout(dir, store, "../escape"); err == nil {
		t.Error("accepted unsafe logout alias")
	}
	tok := (&oauth2.Token{AccessToken: "fixture", Expiry: time.Now().Add(time.Hour)}).WithExtra(map[string]any{"scope": "User.Read Mail.Read"})
	if err := checkToken(tok, true, false); err == nil {
		t.Error("accepted an ungranted write scope")
	}
	if err := checkToken(tok, false, true); err == nil {
		t.Error("accepted an ungranted send scope")
	}
}
