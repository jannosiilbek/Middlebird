package outlook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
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

type fixtureEmbedder struct{}

func (fixtureEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 2}
	}
	return vectors, nil
}

func TestDisconnectPurgesOnlySelectedMailboxEmbeddings(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	path := messaging.IndexPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	index, err := messaging.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	store := email.On(index)
	dir := connector.DataDir(root, ID)
	grants := secrets.NewMemory()
	aliases := []string{"work_a", "workxa"}
	for _, alias := range aliases {
		a := Account{Alias: alias, Owner: alias, Email: alias + "@example.org"}
		if err := saveSecret(grants, grantKey(alias), grant{Account: a, App: publicApp{testClientID, "common"}, Generation: alias, Refresh: "synthetic"}); err != nil {
			t.Fatal(err)
		}
		mailbox := a.indexAccount()
		if err := store.PutAccount(ctx, mailbox); err != nil {
			t.Fatal(err)
		}
		thread := email.ThreadID(mailbox.ID, "thread")
		msg := email.Message{ID: email.MessageID(thread, "message"), ThreadID: thread, NativeID: "native", AccountID: mailbox.ID, From: email.Address{Email: "from@example.test"}, Body: "fixture mail " + alias, Date: time.Now().Add(-time.Hour), Labels: []string{email.LabelInbox}}
		if _, err := store.PutMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	sem, err := messaging.NewSemantic(ctx, index, messaging.DefaultSpaces(), nil, func(messaging.SpaceConfig) messaging.Embedder { return fixtureEmbedder{} })
	if err != nil {
		t.Fatal(err)
	}
	if err := sem.Update(ctx, "email-meaning"); err != nil {
		t.Fatal(err)
	}
	count := func(alias string) int {
		t.Helper()
		var n int
		if err := index.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM space_items WHERE conversation_id=?", email.ThreadID(email.AccountID(ID, alias), "thread")).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(aliases[0]) != 1 || count(aliases[1]) != 1 {
		t.Fatal("both fixture messages must be semantically indexed before logout")
	}
	if err := Disconnect(ctx, dir, grants, aliases[0]); err != nil {
		t.Fatal(err)
	}
	if count(aliases[0]) != 0 || count(aliases[1]) != 1 {
		t.Fatal("logout failed to remove exactly the selected account's semantic data")
	}
}
