package outlook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mailtools "github.com/jannosiilbek/Middlebird/connectors/email"
	"github.com/jannosiilbek/Middlebird/connectors/gmail"
	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

const fixtureThread = "outlook:work/fixture-thread"
const fixtureMessage = fixtureThread + "/fixture-message"

func operationsFixture(t *testing.T, h http.HandlerFunc) *Connector {
	t.Helper()
	graph := httptest.NewTLSServer(h)
	t.Cleanup(graph.Close)
	cli := newGraphClient(graph.Client())
	cli.baseURL = graph.URL
	c := New()
	var err error
	c.store, err = email.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	a := Account{Alias: "work", Owner: "fixture-owner", Email: "owner@example.test", Send: true, Write: true}
	c.boxes = map[string]*mailbox{"work": {account: a, client: cli, status: messaging.AccountStatus{ID: "outlook:work", Alias: a.Alias, Handle: messaging.EmailHandle(ID, a.Email), State: "ok"}}}
	if err := c.store.PutAccount(t.Context(), email.Account{ID: "outlook:work", Network: ID, Alias: a.Alias, Address: a.Email}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.PutMessage(t.Context(), email.Message{ID: fixtureMessage, ThreadID: fixtureThread, AccountID: "outlook:work", NativeID: "native-id", Body: "Synthetic text", From: email.Address{Email: "sender@example.test"}, ReplyTo: []email.Address{{Email: "desk@example.test"}, {Email: "team@example.test"}}, Subject: "Fixture", Date: time.Now(), Labels: []string{email.LabelInbox, email.LabelUnread}, Unread: true}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOutlookInboxAndCompose(t *testing.T) {
	var replies, sends, changes atomic.Int32
	c := operationsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1.0/me/messages/native-id/reply":
			replies.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["comment"] != "Fixture reply" {
				t.Errorf("reply must leave recipient selection to Graph: %v, %v", body, err)
			}
			w.WriteHeader(http.StatusAccepted)
		case "POST /v1.0/me/sendMail":
			sends.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case "PATCH /v1.0/me/messages/native-id":
			changes.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected Graph request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx := t.Context()
	net := c.network()
	messaging.Networks.Register(net)
	t.Cleanup(func() { messaging.Networks.Unregister(net) })
	reg := connector.NewRegistry()
	for _, conn := range []connector.Connector{inbox.New(), c, mailtools.New(gmail.New(), c)} {
		if err := reg.Register(conn); err != nil {
			t.Fatal(err)
		}
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	session, closeSession, err := g.Connect(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeSession)
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("%s error: %v", name, res.Content)
		}
		obj, ok := res.StructuredContent.(map[string]any)
		if !ok {
			t.Fatalf("%s result: %#v", name, res.StructuredContent)
		}
		return obj
	}
	page := call("inbox_get_messages", map[string]any{"conversation_id": fixtureThread})
	rows := page["messages"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["text"] != "Synthetic text" {
		t.Fatalf("messages: %v", page)
	}
	mail := rows[0].(map[string]any)["email"].(map[string]any)
	targets := mail["reply_to"].([]any)
	if len(targets) != 2 || targets[0] != "desk@example.test" || targets[1] != "team@example.test" {
		t.Fatalf("effective reply recipients: %v", mail)
	}
	args := map[string]any{"conversation_id": fixtureThread, "text": "Fixture reply", "idempotency_key": "reply-key"}
	if got := call("inbox_reply", args); got["accepted"] != true || got["message"] != nil {
		t.Fatalf("reply: %v", got)
	}
	if got := call("inbox_reply", args); got["duplicate"] != true || replies.Load() != 1 {
		t.Fatalf("repeat reply: %v", got)
	}
	compose := map[string]any{"account": "outlook:work", "to": []string{"recipient@example.test"}, "subject": "Fixture", "text": "Synthetic mail", "idempotency_key": "compose-key"}
	if got := call("email_send_message", compose); got["accepted"] != true || got["message"] != nil {
		t.Fatalf("send: %v", got)
	}
	if got := call("email_send_message", compose); got["duplicate"] != true || sends.Load() != 1 {
		t.Fatalf("repeat send: %v", got)
	}
	call("email_update_messages", map[string]any{"ids": []string{fixtureMessage}, "read": true})
	m, err := c.store.GetMessage(ctx, fixtureMessage)
	if err != nil || m.Unread {
		t.Fatalf("read flag %v: %v", m.Unread, err)
	}
	call("inbox_update_conversations", map[string]any{"ids": []string{fixtureThread}, "read": false})
	m, err = c.store.GetMessage(ctx, fixtureMessage)
	if err != nil || !m.Unread || changes.Load() != 2 {
		t.Fatalf("unread flag %v, changes %d: %v", m.Unread, changes.Load(), err)
	}
	// Exercise typed target errors through the same invoker as the transports.
	// TestSharedMailHTTPPermissionsAndReadTargets also checks HTTP and MCP.
	expectError := func(scopes, name string, input any, kind api.Kind) {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range g.Operations() {
			if op.Name == name {
				_, _, err := (&api.Invoker{Logger: slog.New(slog.DiscardHandler)}).Invoke(ctx, api.Call{
					Op: &op, Owner: "email", Caller: api.Caller{Scopes: strings.Fields(scopes)}, Args: data,
					Transport: api.TransportMCP, Method: "tools/call",
				})
				if api.KindOf(err) != kind {
					t.Errorf("%s as %s: got %v, want %s", name, scopes, err, kind)
				}
				return
			}
		}
		t.Fatalf("missing tool %s", name)
	}
	expectError("email:send", "email_send_message", compose, api.KindDenied)
	for _, account := range []string{"", "work", "owner@example.test", "gmail:work"} {
		expectError("outlook:send", "email_send_message", map[string]any{"account": account, "to": []string{"a@example.test"}, "text": "fixture"}, api.KindDenied)
	}
	for field, value := range map[string]any{"signature": true, "from": "owner@example.test", "attachments": []any{map[string]string{"path": "/fixture"}}, "forward_message_id": fixtureMessage} {
		in := maps.Clone(compose)
		in[field] = value
		expectError("outlook:send", "email_send_message", in, api.KindInvalid)
	}
	for _, scope := range []string{"gmail:write", "email:write"} {
		expectError(scope, "email_update_messages", map[string]any{"ids": []string{fixtureMessage}, "read": true}, api.KindDenied)
	}
	expectError("outlook:write", "email_update_messages", map[string]any{"ids": []string{"gmail:work/t"}, "read": true}, api.KindDenied)
	for _, id := range []string{"gmail:work/t", "outlook:another/t", "outlook:work/no-such-message/m"} {
		want := api.KindInvalid
		if id == "outlook:work/no-such-message/m" {
			want = api.KindNotFound
		}
		expectError("outlook:write", "email_update_messages", map[string]any{"ids": []string{fixtureMessage, id}, "read": true}, want)
	}
	for field, value := range map[string]any{"archived": false, "starred": false, "trashed": false, "spam": false, "add_labels": []string{"INBOX"}, "remove_labels": []string{"INBOX"}} {
		expectError("outlook:write", "email_update_messages", map[string]any{"ids": []string{fixtureMessage}, "read": true, field: value}, api.KindInvalid)
	}
	if sends.Load() != 1 || changes.Load() != 2 {
		t.Fatalf("invalid requests reached Graph: sends=%d changes=%d", sends.Load(), changes.Load())
	}
	expectError("gmail:send outlook:read", "email_send_message", compose, api.KindDenied)
	if sends.Load() != 1 {
		t.Fatal("a denied send reached Graph")
	}
}

func TestOutlookSendUncertainAndRejected(t *testing.T) {
	var requests atomic.Int32
	var status atomic.Int32
	status.Store(500)
	c := operationsFixture(t, func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(int(status.Load())) })
	ctx := t.Context()
	in := email.SendMessageInput{ComposeInput: email.ComposeInput{Account: "outlook:work", To: []string{"other@example.test"}, Text: "fixture", Subject: "Subject"}, IdempotencyKey: "uncertain"}
	_, err := c.SubmitMail(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "uncertain") {
		t.Fatalf("ambiguous response: %v", err)
	}
	_, err = c.SubmitMail(ctx, in)
	if api.KindOf(err) != api.KindConflict || requests.Load() != 1 {
		t.Fatalf("uncertain request replayed: %v", err)
	}
	in.IdempotencyKey = "rejected"
	status.Store(403)
	if _, err = c.SubmitMail(ctx, in); err == nil {
		t.Fatal("403 accepted")
	}
	status.Store(202)
	if _, err = c.SubmitMail(ctx, in); err != nil {
		t.Fatal(err)
	}
	in.Text = "different payload"
	_, err = c.SubmitMail(ctx, in)
	if api.KindOf(err) != api.KindConflict || requests.Load() != 3 {
		t.Fatalf("reused key dispatched: %v (calls %d)", err, requests.Load())
	}
}

func TestOutlookMailboxBoundaries(t *testing.T) {
	c := operationsFixture(t, func(_ http.ResponseWriter, _ *http.Request) { t.Error("unexpected Graph call") })
	ctx := context.Background()
	c.boxes["work"].account.Send = false
	c.boxes["work"].account.Write = false
	n := c.network()
	result, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: fixtureThread})
	if err != nil || len(result.Messages) != 1 {
		t.Fatalf("read-only account: %+v %v", result, err)
	}
	_, err = n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/fixture-thread"})
	if api.KindOf(err) != api.KindInvalid {
		t.Fatalf("foreign read: %v", err)
	}
	_, err = n.Reply(ctx, messaging.ReplyRequest{ConversationID: fixtureThread, Text: "x"})
	if api.KindOf(err) != api.KindDenied {
		t.Fatalf("read-only reply: %v", err)
	}
	_, _, err = c.SetMailRead(ctx, []string{fixtureMessage, "outlook:other/thread/message"}, true)
	if api.KindOf(err) != api.KindInvalid {
		t.Fatalf("foreign message: %v", err)
	}
	_, _, err = c.SetMailRead(ctx, []string{fixtureMessage}, true)
	if api.KindOf(err) != api.KindDenied {
		t.Fatalf("read-only write: %v", err)
	}
}

func TestOutlookSendKeySurvivesConcurrentCallsAndRestart(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	a := Account{Owner: "fixture-user", Alias: "work"}
	c := New()
	var err error
	c.store, err = email.Open(ctx, dir, ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.store.Close() }()
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := c.submit(ctx, a, "my-key", "same request", func() error {
			close(started)
			<-release
			return nil
		})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first dispatch did not start: %v", err)
	}
	noDispatch := func() error { t.Error("duplicate request reached provider"); return nil }
	_, err = c.submit(ctx, a, "my-key", "same request", noDispatch)
	close(release)
	if firstErr := <-done; firstErr != nil {
		t.Fatal(firstErr)
	}
	if api.KindOf(err) != api.KindConflict {
		t.Fatalf("concurrent dispatch: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatal(err)
	}
	c.store, err = email.Open(ctx, dir, ID)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := c.submit(ctx, a, "my-key", "same request", noDispatch)
	if err != nil || !dup {
		t.Fatalf("after restart: duplicate %v, %v", dup, err)
	}
}

func TestComposeRetryAfterRefreshFailure(t *testing.T) {
	c := operationsFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected fixture request") })
	acct := c.boxes["work"].account
	s := secrets.NewMemory()
	dir := t.TempDir()
	if err := saveSecret(s, grantKey(acct.Alias), grant{Account: acct, App: publicApp{testClientID, "common"}, Generation: "test", Refresh: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	var refreshes, sends int
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: authTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "login.microsoftonline.com/common/oauth2/v2.0/token":
			refreshes++
			if refreshes == 1 {
				return nil, errors.New("synthetic refresh outage")
			}
			return oauthResponse(`{"access_token":"synthetic","expires_in":3600,"scope":"User.Read Mail.ReadWrite Mail.Send"}`), nil
		case "graph.microsoft.com/v1.0/me/sendMail":
			sends++
			resp := oauthResponse("")
			resp.StatusCode = http.StatusAccepted
			return resp, nil
		}
		return nil, errors.New("unexpected synthetic route")
	})})
	client, err := AuthorizedClient(ctx, dir, s, acct)
	if err != nil {
		t.Fatal(err)
	}
	c.boxes["work"].client = newGraphClient(client)
	in := email.SendMessageInput{ComposeInput: email.ComposeInput{Account: "outlook:work", To: []string{"fixture@example.test"}, Subject: "Test", Text: "Synthetic"}, IdempotencyKey: "refresh"}
	if _, err = c.SubmitMail(ctx, in); !errors.Is(err, errNotSubmitted) || sends != 0 {
		t.Fatalf("first attempt reached Graph or returned ambiguous status: sends=%d err=%v", sends, err)
	}
	for i := range 2 {
		out, err := c.SubmitMail(ctx, in)
		if err != nil || out != (i == 1) || sends != 1 {
			t.Fatalf("retry %d: %+v sends=%d err=%v", i, out, sends, err)
		}
	}
}

func TestSharedMailHTTPPermissionsAndReadTargets(t *testing.T) {
	ctx := t.Context()
	var patches atomic.Int32
	c := operationsFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("unexpected Graph method: %s", r.Method)
		}
		patches.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	second := fixtureThread + "/second"
	_, err := c.store.PutMessage(ctx, email.Message{ID: second, ThreadID: fixtureThread, AccountID: "outlook:work", NativeID: "native-second", From: email.Address{Email: "sender@example.test"}, Subject: "Fixture", Date: time.Now(), Labels: []string{email.LabelInbox, email.LabelUnread}, Unread: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := connector.NewRegistry()
	domain := mailtools.New(gmail.New(), c) // Gmail is intentionally not started or registered.
	if st := domain.Health(ctx); st.Status != connector.StatusOK || !strings.Contains(st.Detail, "outlook") {
		t.Fatalf("Outlook-only domain health: %+v", st)
	}
	if err := reg.Register(domain); err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	domainToken, _, err := tokens.Create("domain", []string{"email:write", "email:send"})
	if err != nil {
		t.Fatal(err)
	}
	outlookToken, _, err := tokens.Create("outlook", []string{"outlook:write", "outlook:send"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Tokens: tokens.Verifier(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	// Exercise the authenticated private MCP endpoint as well as the REST
	// binder. The same token sees only the two Outlook-capable operations.
	client := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: outlookToken}))
	mc := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "test"}, nil)
	ss, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp/email", HTTPClient: client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	tools, err := ss.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 2 {
		t.Fatalf("outlook tool list = %+v, %v", tools, err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "email_update_messages" && tool.Name != "email_send_message" {
			t.Fatalf("unexpected tool %s", tool.Name)
		}
	}
	// The same bearer grants both operations. Discovery must also respect
	// the mailbox's current consent without reconnecting the client.
	for _, tc := range []struct {
		send, write bool
		want        string
	}{
		{true, false, "email_send_message"},
		{false, true, "email_update_messages"},
	} {
		c.boxes["work"].account.Send, c.boxes["work"].account.Write = tc.send, tc.write
		list, err := ss.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != tc.want {
			t.Fatalf("mailbox consent: want %s, got %+v, %v", tc.want, list, err)
		}
	}
	c.boxes["work"].account.Send, c.boxes["work"].account.Write = true, true
	cases := []struct {
		name string
		args map[string]any
	}{
		{"email_send_message", map[string]any{"account": "gmail:work", "text": "fixture"}},
		{"email_send_message", map[string]any{"account": "outlook:work", "signature": true}},
		{"email_update_messages", map[string]any{"ids": []string{fixtureMessage, "gmail:work/t"}, "read": true}},
	}
	for _, tc := range cases {
		res, err := ss.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Fatalf("%s: expected tool error: %v, %v", tc.name, res, err)
		}
	}
	rest := func(token, method string, input map[string]any, want int) map[string]any {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+"/v1/email/messages", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var result map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d %v; want %d", method, resp.StatusCode, result, want)
		}
		return result
	}
	rest(domainToken, "PATCH", map[string]any{"ids": []string{fixtureMessage}, "read": true}, 403)
	rest(domainToken, "POST", map[string]any{"account": "outlook:work", "text": "x"}, 403)
	rest(outlookToken, "PATCH", map[string]any{"ids": []string{"gmail:work/t"}, "read": true}, 403)
	rest(outlookToken, "PATCH", map[string]any{"ids": []string{fixtureMessage, "gmail:work/t"}, "read": true}, 400)
	rest(outlookToken, "PATCH", map[string]any{"ids": []string{fixtureMessage}, "read": true, "archived": false}, 400)
	if patches.Load() != 0 {
		t.Fatal("rejected input changed an indexed item")
	}
	result := rest(outlookToken, "PATCH", map[string]any{"ids": []string{fixtureMessage}, "read": true}, 200)
	if len(result["failed"].([]any)) != 0 || patches.Load() != 1 {
		t.Fatalf("single-message update: %v", result)
	}
	m, err := c.store.GetMessage(ctx, second)
	if err != nil || !m.Unread {
		t.Fatalf("unselected sibling changed: %v", err)
	}
	result = rest(outlookToken, "PATCH", map[string]any{"ids": []string{fixtureThread}, "read": true}, 200)
	if len(result["failed"].([]any)) != 0 || patches.Load() != 3 {
		t.Fatalf("thread update: %v", result)
	}
	m, err = c.store.GetMessage(ctx, second)
	if err != nil || m.Unread {
		t.Fatalf("thread member was not updated: %v", err)
	}
}
