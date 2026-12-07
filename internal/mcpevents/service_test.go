package mcpevents

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type fixture struct {
	*Service
	token, principal, path string
	keys                   secrets.Store
	p                      subscriptionRequest
	clock                  time.Time
	code                   int
	events                 []envelope
	stamps                 []string
	verifies               int
}

func setup(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	ts, err := auth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	token, tok, err := ts.Create("pilot", []string{"telegram:read"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{keys: secrets.NewMemory(), token: token, principal: tok.ID, path: filepath.Join(dir, "fixture.db"), code: 200, clock: time.Now().UTC()}
	f.p.Name = eventName
	f.p.Arguments = filters{Account: "telegram", Conversation: "telegram:group1"}
	f.p.Delivery.Mode = "webhook"
	f.p.Delivery.URL = "https://receiver.example.test/events"
	f.p.Delivery.Secret = "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	f.start(t, ts)
	t.Cleanup(func() { f.index.Close() })
	return f
}

func (f *fixture) start(t *testing.T, ts *auth.Store) {
	t.Helper()
	ctx := t.Context()
	ix, err := messaging.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.Service, err = New(ctx, ix, ts, f.keys, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.now = func() time.Time { return f.clock }
	f.account = func(context.Context, string) (string, error) { return "telegram:owner", nil }
	f.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		id := req.Header.Get("webhook-id")
		stamp := req.Header.Get("webhook-timestamp")
		key, err := decodeSecret(f.p.Delivery.Secret)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(req.Header.Get("webhook-signature"), signature(key, id, stamp, data)) || req.Header.Get("X-MCP-Subscription-Id") == "" {
			t.Error("wrong signature or subscription header")
		}
		var ctl struct{ Challenge string }
		if err := json.Unmarshal(data, &ctl); err != nil {
			t.Fatal(err)
		}
		status, body := f.code, ""
		if ctl.Challenge != "" {
			f.verifies++
			status = 200
			body = string(data)
		} else {
			var event envelope
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
			if event.EventID != id || bytes.Contains(data, []byte("private fixture text")) {
				t.Error("invalid delivery")
			}
			f.events = append(f.events, event)
			f.stamps = append(f.stamps, stamp)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Retry-After": []string{"60"}}}, nil
	})}
}

func (f *fixture) message(t *testing.T, id, conv string, live, self, rollback bool) {
	t.Helper()
	ctx := t.Context()
	err := f.index.Batch(ctx, func(b *messaging.Batch) error {
		m := messaging.Message{ID: conv + "/" + id, ConversationID: conv, SenderID: "telegram:sender", Kind: messaging.KindText, Text: "private fixture text", Timestamp: f.clock.Add(time.Second), FromMe: self}
		if _, err := b.PutMessage(ctx, m, messaging.Group); err != nil {
			return err
		}
		if live {
			if err := b.RecordArrival(ctx, m.ID, "telegram:owner"); err != nil {
				return err
			}
		}
		if rollback {
			return errors.New("injected rollback")
		}
		return nil
	})
	if (err != nil) != rollback {
		t.Fatalf("message %s: %v", id, err)
	}
}

func TestDeliveryRecovery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	conv := f.p.Arguments.Conversation
	sub, err := f.subscribe(ctx, f.principal, f.p)
	if err != nil {
		t.Fatal(err)
	}
	f.message(t, "history", conv, false, false, false)
	f.message(t, "rollback", conv, true, false, true)
	f.message(t, "self", conv, true, true, false)
	f.message(t, "outside", "telegram:other", true, false, false)
	f.message(t, "promoted", conv, false, false, false)
	f.message(t, "promoted", conv, true, false, false)
	f.message(t, "promoted", conv, true, false, false)
	f.code = 429
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 1 || f.events[0].Data.Message != conv+"/promoted" {
		t.Fatalf("unexpected events: %+v", f.events)
	}
	ts := f.tokens
	f.index.Close()
	f.start(t, ts)
	f.clock = f.clock.Add(59 * time.Second)
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 1 {
		t.Fatal("retried before Retry-After")
	}
	f.clock = f.clock.Add(time.Second)
	f.code = 200
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 2 || f.events[0] != f.events[1] || f.stamps[0] == f.stamps[1] {
		t.Fatal("retry identity, body or signing time wrong")
	}
	f.p.Cursor = &sub.Cursor
	if _, err := f.subscribe(ctx, f.principal, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 3 || f.events[2] != f.events[0] {
		t.Fatal("requested replay lost original event")
	}
	if _, err := ts.Revoke(f.principal); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ts.Create("pilot", []string{"telegram:read"}); err != nil {
		t.Fatal(err)
	}
	f.message(t, "revoked", conv, true, false, false)
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 3 {
		t.Fatal("recreated token inherited subscription")
	}
}

func TestWorkerWakesOnCommittedArrival(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	if _, err := f.subscribe(ctx, f.principal, f.p); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{}, 1)
	rt := f.client.Transport
	f.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		select {
		case accepted <- struct{}{}:
		default:
		}
		return resp, err
	})
	go func() { defer close(done); f.Run(ctx) }()
	defer func() { cancel(); <-done }()
	f.message(t, "discard", f.p.Arguments.Conversation, true, false, true)
	f.message(t, "commit", f.p.Arguments.Conversation, true, false, false)
	select {
	case <-accepted:
		if len(f.events) != 1 || !strings.HasSuffix(f.events[0].Data.Message, "/commit") {
			t.Fatal("unexpected committed delivery")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker never delivered committed receipt")
	}
}

func TestSigningKeyRotation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	sub, err := f.subscribe(ctx, f.principal, f.p)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := decodeSecret(f.p.Delivery.Secret)
	f.p.Delivery.Secret = "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if renew, err := f.subscribe(ctx, f.principal, f.p); err != nil || renew.ID != sub.ID {
		t.Fatalf("rotation: %v %v", renew, err)
	}
	rt := f.client.Transport
	overlap := true
	f.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		oldSig := signature(old, req.Header.Get("webhook-id"), req.Header.Get("webhook-timestamp"), body)
		if strings.Contains(req.Header.Get("webhook-signature"), oldSig) != overlap {
			t.Error("wrong old-key overlap")
		}
		return rt.RoundTrip(req)
	})
	f.message(t, "rotation", f.p.Arguments.Conversation, true, false, false)
	if err := f.pass(ctx); err != nil {
		t.Fatal(err)
	}
	overlap = false
	f.clock = f.clock.Add(6 * time.Minute)
	f.message(t, "rotated", f.p.Arguments.Conversation, true, false, false)
	if err := f.pass(ctx); err != nil || len(f.events) != 2 {
		t.Fatal("missing signed delivery")
	}
}

func TestDeliveryLifecycle(t *testing.T) {
	ctx := t.Context()
	for _, code := range []int{410, 413} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			f := setup(t)
			if _, err := f.subscribe(ctx, f.principal, f.p); err != nil {
				t.Fatal(err)
			}
			f.message(t, "stopped", f.p.Arguments.Conversation, true, false, false)
			f.code = code
			if err := f.pass(ctx); err != nil {
				t.Fatal(err)
			}
			f.clock = f.clock.Add(time.Hour)
			if err := f.pass(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := f.subscribe(ctx, f.principal, f.p); err == nil || len(f.events) != 1 {
				t.Fatal("terminal delivery retried or refreshed")
			}
		})
	}
	t.Run("expired replay and owner switch", func(t *testing.T) {
		f := setup(t)
		life := int64(1000)
		f.p.TTL = &life
		sub, err := f.subscribe(ctx, f.principal, f.p)
		if err != nil {
			t.Fatal(err)
		}
		f.message(t, "waiting", f.p.Arguments.Conversation, true, false, false)
		f.clock = f.clock.Add(time.Second)
		if err := f.pass(ctx); err != nil || len(f.events) != 0 {
			t.Fatal("expired subscription delivered")
		}
		f.p.Cursor = &sub.Cursor
		if _, err := f.subscribe(ctx, f.principal, f.p); err != nil {
			t.Fatal(err)
		}
		if err := f.pass(ctx); err != nil || len(f.events) != 1 {
			t.Fatal("lost replay after expiry")
		}
		f.message(t, "different-owner", f.p.Arguments.Conversation, true, false, false)
		f.account = func(context.Context, string) (string, error) { return "telegram:another", nil }
		if err := f.pass(ctx); err != nil || len(f.events) != 1 {
			t.Fatal("delivered after rebinding")
		}
	})
	t.Run("truncated replay", func(t *testing.T) {
		f := setup(t)
		sub, err := f.subscribe(ctx, f.principal, f.p)
		if err != nil {
			t.Fatal(err)
		}
		f.message(t, "old", f.p.Arguments.Conversation, true, false, false)
		f.clock = f.clock.Add(retention + time.Hour)
		f.p.Cursor = &sub.Cursor
		renew, err := f.subscribe(ctx, f.principal, f.p)
		if err != nil || !renew.Truncated || renew.Cursor == sub.Cursor {
			t.Fatalf("history gap: %+v %v", renew, err)
		}
		f.message(t, "new", f.p.Arguments.Conversation, true, false, false)
		// SQLite uses the host clock for receipt time. Move to the fixture's clock.
		err = f.index.Batch(ctx, func(b *messaging.Batch) error {
			_, err := b.Tx().ExecContext(ctx, "UPDATE inbox_arrivals SET observed=? WHERE seq=(SELECT MAX(seq) FROM inbox_arrivals)", f.clock.UnixMilli())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.pass(ctx); err != nil || len(f.events) != 1 || !strings.HasSuffix(f.events[0].Data.Message, "/new") {
			t.Fatal("retained replay incomplete")
		}
	})
	t.Run("cursor owned by another subscription", func(t *testing.T) {
		f := setup(t)
		sub, err := f.subscribe(ctx, f.principal, f.p)
		if err != nil {
			t.Fatal(err)
		}
		f.p.Arguments.Conversation = "telegram:other"
		f.p.Cursor = &sub.Cursor
		if _, err := f.subscribe(ctx, f.principal, f.p); err == nil {
			t.Fatal("accepted foreign cursor")
		}
	})
	t.Run("verification failure", func(t *testing.T) {
		f := setup(t)
		f.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"challenge":"wrong"}`))}, nil
		})}
		if _, err := f.subscribe(ctx, f.principal, f.p); !errors.Is(err, errVerify) {
			t.Fatalf("verification: %v", err)
		}
		var n int
		if err := f.index.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_subscriptions").Scan(&n); err != nil || n != 0 {
			t.Fatal("activated unverified destination")
		}
	})
	t.Run("lost acknowledgement", func(t *testing.T) {
		f := setup(t)
		if _, err := f.subscribe(ctx, f.principal, f.p); err != nil {
			t.Fatal(err)
		}
		f.message(t, "ack-lost", f.p.Arguments.Conversation, true, false, false)
		rt := f.client.Transport
		f.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := rt.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			return nil, io.ErrUnexpectedEOF
		})
		if err := f.pass(ctx); err != nil {
			t.Fatal(err)
		}
		f.client.Transport = rt
		f.clock = f.clock.Add(time.Minute)
		if err := f.pass(ctx); err != nil || len(f.events) != 2 || f.events[0] != f.events[1] {
			t.Fatal("ambiguous response lost event identity")
		}
	})
}

func TestTagFilteredDelivery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	_, credential, err := f.tokens.Create("tag-fixture", []string{"gmail:read"})
	if err != nil {
		t.Fatal(err)
	}
	const account = "gmail:personal"
	mail := email.On(f.index)
	label := func(account, id, name string) {
		t.Helper()
		if err := mail.PutLabel(ctx, account, email.Label{NativeID: id, Name: name, Type: "user"}); err != nil {
			t.Fatal(err)
		}
	}
	label(account, "a", "Arved")
	label(account, "b", "Töö")
	label("gmail:work", "c", "Private")
	f.p.Arguments = filters{Account: account, IncludeTags: tagNames{"  TÖÖ ", "arved"}, ExcludeTags: tagNames{"sPaM"}}
	sub, err := f.subscribe(ctx, credential.ID, f.p)
	if err != nil {
		t.Fatal(err)
	}

	// The catalog changes while the subscription lives. A new tag takes the
	// original name. Renewal and unsubscribe must preserve the initial binding.
	label(account, "b", "Archived")
	label(account, "c", "Töö")
	f.p.Arguments.IncludeTags = tagNames{"Arved", "töö"}
	if r, err := f.subscribe(ctx, credential.ID, f.p); err != nil || r.ID != sub.ID {
		t.Fatalf("renew: %v %v", r, err)
	}

	thread := email.ThreadID(account, "thread")
	arrive := func(id string, tags ...string) string {
		t.Helper()
		m := email.Message{ID: email.MessageID(thread, id), ThreadID: thread, NativeID: id, AccountID: account, From: email.Address{Email: "sender@example.invalid"}, Date: f.clock.Add(time.Second), Labels: tags}
		err := mail.Batch(ctx, func(b *email.Batch) error {
			if _, err := b.PutMessage(ctx, m); err != nil {
				return err
			}
			return b.RecordArrival(ctx, m.ID, "telegram:owner")
		})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	arrive("excluded", "b", "SPAM")
	arrive("reused-name", "c")
	edited := arrive("changed-later", "INBOX")
	if _, err := mail.ModifyLabels(ctx, edited, []string{"a"}, nil); err != nil {
		t.Fatal(err)
	}
	want := arrive("matched", "b")
	if _, err := mail.ModifyLabels(ctx, want, []string{"SPAM"}, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.dispatch(ctx, sub.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.events) != 1 || f.events[0].Data.Message != want {
		t.Fatalf("delivered %+v", f.events)
	}
	if err := f.unsubscribe(ctx, credential.ID, f.p); err != nil {
		t.Fatal(err)
	}
	label(account, "d", "ARVED")
	for _, tc := range []struct{ name, account, tag, problem string }{
		{"ambiguous", account, "arved", "ambiguous"}, {"other account", account, "Private", "unknown"},
		{"blank", account, "  ", "blank"}, {"unsupported", "telegram", "SPAM", "does not support"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			principal := credential.ID
			if tc.account == "telegram" {
				principal = f.principal
			}
			f.p.Arguments = filters{Account: tc.account, ExcludeTags: tagNames{tc.tag}}
			if _, err := f.subscribe(ctx, principal, f.p); err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestEventGroupScopeAcrossNetworks(t *testing.T) {
	for _, network := range []string{"whatsapp", "messenger", "telegram", "imessage", "linkedin"} {
		t.Run(network, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			_, tok, err := f.tokens.Create("group", []string{network + ":read"})
			if err != nil {
				t.Fatal(err)
			}
			owner := network + ":owner"
			f.account = func(context.Context, string) (string, error) { return owner, nil }
			group := network + ":chosen"
			f.p.Arguments = filters{Account: network, Conversation: group}
			sub, err := f.subscribe(ctx, tok.ID, f.p)
			if err != nil {
				t.Fatal(err)
			}
			for _, conv := range []string{network + ":other", group} {
				err = f.index.Batch(ctx, func(b *messaging.Batch) error {
					m := messaging.Message{ID: conv + "/1", ConversationID: conv, SenderID: network + ":sender", Kind: messaging.KindText, Timestamp: f.clock.Add(time.Second)}
					if _, err := b.PutMessage(ctx, m, messaging.Group); err != nil {
						return err
					}
					return b.RecordArrival(ctx, m.ID, owner)
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := f.dispatch(ctx, sub.ID); err != nil {
				t.Fatal(err)
			}
			if len(f.events) != 1 || f.events[0].Data.Conversation != group {
				t.Fatalf("wrong group delivery: %+v", f.events)
			}
		})
	}
}

func TestProtocolHTTP(t *testing.T) {
	f := setup(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "test"}, nil)
	if err := f.Register(srv); err != nil {
		t.Fatal(err)
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	endpoint := httptest.NewServer(sdkauth.RequireBearerToken(f.tokens.Verifier(), &sdkauth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h))
	defer endpoint.Close()
	call := func(method string, params any) (map[string]any, error) {
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.URL, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+f.token)
		req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		if method == "server/discover" {
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", method)
		}
		resp, err := endpoint.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var rpc struct {
			Result map[string]any
			Error  *struct{ Message string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
			t.Fatalf("%s HTTP %d: %s", method, resp.StatusCode, err)
		}
		if rpc.Error != nil {
			return nil, errors.New(rpc.Error.Message)
		}
		return rpc.Result, nil
	}
	r, err := call("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "test", "version": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r["capabilities"].(map[string]any)["events"]; !ok {
		t.Fatal("missing discovery capability")
	}
	r, err = call("server/discover", map[string]any{"_meta": map[string]any{
		mcp.MetaKeyProtocolVersion: "2026-07-28", mcp.MetaKeyClientInfo: map[string]string{"name": "fixture", "version": "1"}, mcp.MetaKeyClientCapabilities: map[string]any{},
	}})
	if err != nil || r["resultType"] != "complete" {
		t.Fatalf("modern discovery: %v %v", r, err)
	}
	if _, ok := r["capabilities"].(map[string]any)["events"]; !ok {
		t.Fatal("missing modern events capability")
	}
	r, err = call("events/list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r["events"].([]any)) != 1 {
		t.Fatal("missing definition")
	}
	props := r["events"].([]any)[0].(map[string]any)["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, key := range []string{"include_any_tags", "exclude_any_tags"} {
		if props[key].(map[string]any)["type"] != "array" {
			t.Fatalf("wrong schema: %s", key)
		}
		for _, invalid := range []string{"[]", "null", `[" "]`} {
			raw, _ := json.Marshal(f.p)
			var params map[string]any
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Fatal(err)
			}
			params["arguments"].(map[string]any)[key] = json.RawMessage(invalid)
			if _, err := call("events/subscribe", params); err == nil {
				t.Fatalf("accepted %s=%s", key, invalid)
			}
		}
	}
	r, err = call("events/subscribe", f.p)
	if err != nil {
		t.Fatal(err)
	}
	id := r["id"]
	if id == "" || id == nil || f.verifies != 1 {
		t.Fatal("subscription/verification missing")
	}
	r, err = call("events/subscribe", f.p)
	if err != nil || r["id"] != id || f.verifies != 1 {
		t.Fatalf("renewal: %v %v", r, err)
	}
	for range 2 {
		if _, err = call("events/unsubscribe", f.p); err != nil {
			t.Fatal(err)
		}
	}
	f.p.Arguments.Account = "whatsapp"
	f.p.Arguments.Conversation = ""
	if _, err = call("events/subscribe", f.p); err == nil || f.verifies != 1 {
		t.Fatal("unauthorized callback contacted")
	}
	f.token, _, err = f.tokens.Create("outlook-fixture", []string{"outlook:read"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = call("events/list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	outlookEvents := r["events"].([]any)
	if len(outlookEvents) != 1 || outlookEvents[0].(map[string]any)["name"] != eventName {
		t.Fatalf("Outlook definitions: %+v", outlookEvents)
	}
	f.p.Arguments = filters{Account: "outlook:work"}
	if _, err := call("events/subscribe", f.p); err != nil {
		t.Fatal(err)
	}
	for _, disallowed := range []filters{
		{Account: "gmail:work"},
		{Account: "outlook"},
		{Account: "outlook:work", Conversation: "outlook:other/t"},
		{Account: "outlook:work", IncludeTags: tagNames{"INBOX"}},
		{Account: "outlook:work", ArrivalRules: messaging.ArrivalRules{SenderDomain: "example.org"}},
	} {
		f.p.Arguments = disallowed
		if _, err := call("events/subscribe", f.p); err == nil {
			t.Errorf("accepted %+v", disallowed)
		}
	}
	f.p.Name = tagEventName
	f.p.Arguments = filters{Account: "outlook:work", IncludeTags: tagNames{"INBOX"}}
	if _, err := call("events/subscribe", f.p); err == nil {
		t.Error("accepted Outlook tag-added subscription")
	}
	f.p.Name = eventName
	f.token, _, err = f.tokens.Create("gmail-fixture", []string{"gmail:read"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = call("events/list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	defs := r["events"].([]any)
	if len(defs) != 2 || defs[1].(map[string]any)["name"] != tagEventName {
		t.Fatalf("gmail definitions %+v", defs)
	}
	props = defs[0].(map[string]any)["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, key := range []string{"sender_domain", "subject_contains", "has_attachment", "attachment_type"} {
		if props[key] == nil {
			t.Errorf("missing %s", key)
		}
	}
	f.p.Name = tagEventName
	f.p.Arguments = filters{Account: "gmail:work"}
	if _, err = call("events/subscribe", f.p); err == nil {
		t.Fatal("accepted unbounded tag additions")
	}
	f.p.Arguments.IncludeTags = tagNames{"STARRED"}
	if _, err = call("events/subscribe", f.p); err != nil {
		t.Fatal(err)
	}
}

func TestCallbackBoundaries(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://user@example.org", "https://example.org/#x"} {
		if callbackURL(raw) {
			t.Error(raw)
		}
	}
	for _, addr := range []string{"127.0.0.1", "::1", "169.254.169.254", "::ffff:10.0.0.1", "100.64.1.1", "fc00::1", "2002::1", "64:ff9b::1", "198.18.0.1"} {
		if public(netip.MustParseAddr(addr)) {
			t.Error(addr)
		}
	}
	if !public(netip.MustParseAddr("1.1.1.1")) {
		t.Error("public address rejected")
	}
}
