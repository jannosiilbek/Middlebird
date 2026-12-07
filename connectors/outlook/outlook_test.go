package outlook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"golang.org/x/oauth2"
)

func TestStartupRegistersMailboxAndResumesBothFolders(t *testing.T) {
	dir := t.TempDir()
	s := secrets.NewMemory()
	a := Account{Alias: "work", Owner: "test-owner", Email: "owner@example.org"}
	if err := os.MkdirAll(accountDir(dir, a.Alias), 0700); err != nil {
		t.Fatal(err)
	}
	g := grant{Account: a, App: publicApp{testClientID, "common"}, Generation: "test-generation", Refresh: "test-refresh"}
	if err := saveSecret(s, grantKey(a.Alias), g); err != nil {
		t.Fatal(err)
	}
	var baselines, resumes atomic.Int32
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "login.microsoftonline.com" && r.FormValue("grant_type") == "refresh_token":
			return oauthResponse(`{"access_token":"test-access","expires_in":3600,"scope":"User.Read Mail.Read"}`), nil
		case r.URL.Host == "graph.microsoft.com" && strings.HasSuffix(r.URL.Path, "/messages/delta"):
			if r.Header.Get("Authorization") != "Bearer test-access" {
				return nil, errors.New("missing delegated access token")
			}
			if r.URL.Query().Get("$deltatoken") == "restart" {
				resumes.Add(1)
			} else {
				baselines.Add(1)
			}
			link := "https://graph.microsoft.com" + r.URL.Path + "?$deltatoken=restart"
			return oauthResponse(fmt.Sprintf(`{"value":[],"@odata.deltaLink":%q}`, link)), nil
		default:
			return nil, fmt.Errorf("unexpected synthetic route %s", r.URL.Path)
		}
	})})
	for attempt := range 2 {
		if attempt == 1 {
			g.Email = "renamed@example.org"
			if err := saveSecret(s, grantKey(a.Alias), g); err != nil {
				t.Fatal(err)
			}
		}
		func() {
			c := New()
			if err := c.Start(ctx, connector.Env{DataDir: dir, Secrets: s}); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := c.Stop(ctx); err != nil {
					t.Error(err)
				}
			}()
			if err := Disconnect(ctx, dir, s, a.Alias); !errors.Is(err, errBusy) {
				t.Fatalf("disconnect with live worker = %v", err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				status, err := c.network().AccountIdentity(ctx, "outlook:work")
				if err != nil {
					t.Fatal(err)
				}
				if status.SyncComplete {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("sync failed: %+v", status)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	if baselines.Load() != 2 || resumes.Load() != 2 {
		t.Fatalf("initial requests = %d, resumed = %d", baselines.Load(), resumes.Load())
	}
	if err := Disconnect(ctx, dir, s, a.Alias); err != nil {
		t.Fatal(err)
	}
	if got, err := Accounts(dir, s); err != nil || len(got) != 0 {
		t.Fatalf("accounts after disconnect = %v, %v", got, err)
	}
}
