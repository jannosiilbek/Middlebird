package slack

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	sdk "github.com/slack-go/slack"
	"golang.org/x/oauth2"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (*Connector, string, []workspace) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	index := messaging.IndexPath(root)
	check(t, os.MkdirAll(filepath.Dir(index), 0700))
	store, err := messaging.Open(ctx, index)
	check(t, err)
	check(t, store.Close())
	c := New()
	c.keys = secrets.NewMemory()
	c.dir = filepath.Join(root, "connectors", ID)
	c.online.Store(true)
	lock, _, err := messaging.OpenConnector(ctx, c.dir, &c.net, &c.write, errors.New("locked"))
	check(t, err)
	c.lock = lock
	t.Cleanup(func() {
		if c.net.Store != nil {
			messaging.Release(&c.net, &c.write, c.lock, c.net.Store)
		}
	})
	var ws []workspace
	for _, team := range []string{"T1", "T10"} {
		w := workspace{Team: team, User: "U1", AppID: "A1", Name: "Work " + team, Channels: []string{"C1"}, Token: "fixture-" + team, Scope: "channels:history"}
		w.Scope += ",chat:write" // a prior Slack consent may already include write
		if team == "T10" {
			w.AllowSend = true
		}
		check(t, saveLogin(c.dir, c.keys, w))
		ws = append(ws, w)
	}
	return c, root, ws
}

func event(t *testing.T, c *Connector, w workspace, actor, ch, ts, text string) {
	t.Helper()
	wire := map[string]any{"api_app_id": w.AppID, "team_id": w.Team, "event_id": "E" + ts, "authorizations": []any{map[string]any{"team_id": w.Team, "user_id": actor, "is_bot": false}}, "event": map[string]string{"type": "message", "channel": ch, "channel_type": "channel", "user": "U2", "ts": ts, "text": text}}
	data, err := json.Marshal(wire)
	check(t, err)
	check(t, c.ingest(t.Context(), data))
}

func TestWorkspaceRoutesAndReceipts(t *testing.T) {
	c, root, ws := fixture(t)
	ctx := t.Context()
	ts := "1760000000.000123"
	for _, w := range ws {
		event(t, c, w, w.User, "C1", ts, w.Team+" original")
		event(t, c, w, w.User, "C1", ts, "duplicate must not overwrite")
	}
	event(t, c, ws[0], "U9", "C1", "1760000001.000123", "wrong authorization")
	event(t, c, ws[0], "U1", "C9", "1760000002.000123", "unselected channel")
	for _, w := range ws {
		f := messaging.ArrivalFilter{Account: w.account(), Owner: w.handle()}
		receipt, err := c.net.Store.NextLiveArrival(ctx, 0, 999, f)
		check(t, err)
		if receipt.Conversation != w.account()+"/C1" {
			t.Fatal(receipt)
		}
		_, err = c.net.Store.NextLiveArrival(ctx, receipt.Sequence, 999, f)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("extra receipt: %v", err)
		}
		f.Account = ws[1].account()
		f.Owner = ws[0].handle()
		_, err = c.net.Store.NextLiveArrival(ctx, 0, 999, f)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("cross-workspace receipt: %v", err)
		}
	}
	// Exercise the same HTTP handlers used by the inbox clients, with no Slack traffic.
	ib := inbox.New().UseEmbedder(func(messaging.SpaceConfig) messaging.Embedder { return messaging.HashEmbedder{} })
	check(t, ib.Start(ctx, connector.Env{DataDir: filepath.Join(root, "connectors", "inbox"), Logger: slog.Default()}))
	t.Cleanup(func() { _ = ib.Stop(context.Background()) })
	reg := connector.NewRegistry()
	check(t, reg.Register(ib))
	keys, err := auth.Open(root)
	check(t, err)
	g, err := gateway.New(gateway.Options{Registry: reg, Tokens: keys.Verifier()})
	check(t, err)
	handler, err := g.Handler()
	check(t, err)
	token, _, err := keys.Create("slack-test", []string{"slack:read"})
	check(t, err)
	serve := func(path, tok string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}
	for _, w := range ws {
		status, body := serve("/v1/inbox/conversations?accounts="+w.account(), token)
		if status != 200 || !strings.Contains(body, w.account()+"/C1") {
			t.Fatalf("filtered conversations %d %s", status, body)
		}
		for _, other := range ws {
			if other.Team != w.Team && strings.Contains(body, other.account()+"/C1") {
				t.Fatal("cross-workspace conversation")
			}
		}
	}
	code, body := serve("/v1/inbox/accounts?sources=slack", token)
	if code != 200 || !strings.Contains(body, "slack:T1\"") || !strings.Contains(body, "slack:T10\"") {
		t.Fatalf("accounts %d %s", code, body)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})), MaxRetries: -1}, nil)
	check(t, err)
	defer func() { _ = session.Close() }()
	results, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "inbox_list_conversations", Arguments: map[string]any{"accounts": []string{ws[0].account()}}})
	check(t, err)
	encoded, err := json.Marshal(results.Content)
	check(t, err)
	if results.IsError || !strings.Contains(string(encoded), ws[0].account()+"/C1") || strings.Contains(string(encoded), ws[1].account()+"/C1") {
		t.Fatalf("MCP workspace filter: %s", encoded)
	}
	unrelated, _, err := keys.Create("other", []string{"gmail:read"})
	check(t, err)
	code, _ = serve("/v1/inbox/accounts?sources=slack", unrelated)
	if code != 403 {
		t.Fatalf("unrelated scope got %d", code)
	}
	messaging.Release(&c.net, &c.write, c.lock, c.net.Store)
	c.net.Store = nil
	code, body = serve("/v1/inbox/accounts?sources=slack", token)
	if code != http.StatusOK || !strings.Contains(body, "slack:T1\"") || !strings.Contains(body, "slack:T10\"") {
		t.Fatalf("offline workspace discovery %d %s", code, body)
	}

}

func TestUserReplyAndHistory(t *testing.T) {
	c, _, ws := fixture(t)
	ctx := t.Context()
	w := ws[1]
	ts := "1760000000.000001"
	parent := w.account() + "/C1/" + ts
	var sends int
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		check(t, r.ParseForm())
		token := r.Header.Get("Authorization")
		if token != "Bearer "+w.Token && r.Form.Get("token") != w.Token {
			t.Errorf("wrong workspace token")
		}
		switch r.URL.Path {
		case "/chat.postMessage":
			sends++
			if r.Form.Get("channel") != "C1" || r.Form.Get("thread_ts") != ts {
				t.Errorf("incorrect target")
			}
			_, _ = io.WriteString(rw, `{"ok":true,"channel":"C1","ts":"1760000001.000001"}`)
		case "/conversations.history":
			_, _ = io.WriteString(rw, `{"ok":true,"messages":[{"type":"message","ts":"1760000000.000001","user":"U2","text":"historical"}]}`)
		default:
			t.Errorf("unexpected method %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c.client = func(account workspace) *sdk.Client {
		return sdk.New(account.Token, sdk.OptionAPIURL(srv.URL+"/"), sdk.OptionHTTPClient(srv.Client()))
	}
	check(t, c.page(ctx, w, "C1"))
	f := messaging.ArrivalFilter{Account: w.account(), Owner: w.handle()}
	if _, err := c.net.Store.NextLiveArrival(ctx, 0, 99, f); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("history emitted live event", err)
	}
	event(t, c, w, w.User, "C1", ts, "historical")
	m, err := c.net.Store.GetMessage(ctx, parent)
	check(t, err)
	req := messaging.SendRequest{Conversation: messaging.Conversation{ID: w.account() + "/C1"}, Text: "answer", ReplyTo: &m}
	sent, err := c.send(ctx, req)
	check(t, err)
	if !sent.FromMe || sent.ReplyToID != parent || sent.SenderID != w.handle() {
		t.Fatal(sent)
	}
	req.Conversation.ID = ws[0].account() + "/C1"
	if _, err = c.send(ctx, req); err == nil || sends != 1 {
		t.Fatal("read-only workspace sent", sends, err)
	}
	check(t, c.disable(w))
	if _, err = authorized(ctx, c.dir, c.keys, w.Team); err == nil {
		t.Fatal("revoked workspace remained authorized")
	}
	// Close the live connector before disconnecting. Reopen the index as after a restart.
	messaging.Release(&c.net, &c.write, c.lock, c.net.Store)
	c.net.Store = nil
	check(t, Disconnect(ctx, c.dir, c.keys, w.Team))
	teams, err := teamIDs(c.dir)
	check(t, err)
	if fmt.Sprint(teams) != "[T1]" {
		t.Fatal(teams)
	}
	store, err := messaging.OpenNetwork(ctx, c.dir, ID)
	check(t, err)
	defer func() { _ = store.Close() }()
	if _, err = store.GetMessage(ctx, parent); !errors.Is(err, messaging.ErrNotFound) {
		t.Fatalf("disconnected workspace left messages: %v", err)
	}
}

func TestDesktopOAuthUserOnly(t *testing.T) {
	ctx := t.Context()
	keys := secrets.NewMemory()
	dir := t.TempDir()
	check(t, Configure(keys, "123", "xapp-fixture"))
	var challenge string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check(t, r.ParseForm())
		if r.URL.Path != "/oauth.v2.access" || r.Form.Get("code") != "fixture-code" || r.Form.Get("client_secret") != "" || r.Form.Get("client_id") != "123" || oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) != challenge {
			t.Error("wrong desktop OAuth exchange")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"app_id":"A1","team":{"id":"T2","name":"Second workspace"},"authed_user":{"id":"U5","token_type":"user","scope":"channels:history,groups:history,im:history,mpim:history,chat:write","access_token":"fixture-private"}}`)
	}))
	defer server.Close()
	open := func(raw string) error {
		u, err := url.Parse(raw)
		check(t, err)
		q := u.Query()
		if u.Host != "slack.com" || q.Get("scope") != "" || q.Get("user_scope") == "" || strings.Contains(q.Get("user_scope"), "chat:write") {
			t.Fatal("unexpected Slack OAuth scopes")
		}
		challenge = q.Get("code_challenge")
		for _, state := range []string{"wrong", q.Get("state")} {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, q.Get("redirect_uri")+"?"+url.Values{"state": {state}, "code": {"fixture-code"}}.Encode(), nil)
			check(t, err)
			resp, err := http.DefaultClient.Do(request)
			check(t, err)
			_ = resp.Body.Close()
			if state == "wrong" && resp.StatusCode != http.StatusBadRequest {
				t.Fatal("bad state accepted")
			}
			if state != "wrong" && resp.StatusCode != http.StatusOK {
				t.Fatal("valid callback rejected")
			}
		}
		return nil
	}
	check(t, login(ctx, dir, keys, []string{"D1"}, false, io.Discard, open, "127.0.0.1:0", server.URL+"/"))
	w, err := load(keys, "T2")
	check(t, err)
	if w.writable() || w.User != "U5" {
		t.Fatal("read-only choice or identity lost")
	}
}
