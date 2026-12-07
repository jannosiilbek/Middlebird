package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/connectors/echo"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/mcpevents"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var quiet = slog.New(slog.DiscardHandler)

func newRegistry(t *testing.T) *connector.Registry {
	t.Helper()
	reg, err := connectors.Registry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestInProcessEcho(t *testing.T) {
	ctx := context.Background()
	g, err := gateway.New(gateway.Options{Registry: newRegistry(t), Version: "test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", echo.ID} {
		cs, closeFn, err := g.Connect(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "héllo"}})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("echo failed: %+v", res.Content)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != "héllo" {
			t.Errorf("text content = %q", got)
		}
		var out echo.TextOutput
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, &out); err != nil || out.Text != "héllo" || out.Characters != 5 {
			t.Errorf("structured content = %s (%v)", b, err)
		}

		// Invalid input is rejected by schema validation as a tool error.
		res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}})
		if err == nil && !res.IsError {
			t.Error("echo without text should fail")
		}

		// Tool errors are actionable.
		res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo_server_time", Arguments: map[string]any{"timezone": "Mars/Base"}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "IANA") {
			t.Errorf("bad timezone result = %+v", res.Content)
		}

		rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: echo.InfoURI})
		if err != nil {
			t.Fatal(err)
		}
		if rr.Contents[0].MIMEType != "application/json" || !json.Valid([]byte(rr.Contents[0].Text)) {
			t.Errorf("info resource = %+v", rr.Contents[0])
		}
		closeFn()
	}
}

// startDaemon serves the gateway over HTTP with a real token store and audit
// log, and returns its URL, the store and the data dir.
func startDaemon(t *testing.T) (string, *auth.Store, string) {
	t.Helper()
	return startDaemonOpts(t, gateway.Options{})
}

// startDaemonWith is startDaemon with extra options, for tests that need
// no tokens.
func startDaemonWith(t *testing.T, opts gateway.Options) string {
	t.Helper()
	url, _, _ := startDaemonOpts(t, opts)
	return url
}

// startDaemonOpts serves a gateway over all built-in connectors (not
// started) with a fresh token store and audit log in a temporary data dir.
func startDaemonOpts(t *testing.T, opts gateway.Options) (string, *auth.Store, string) {
	t.Helper()
	dir := t.TempDir()
	tokens, err := auth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	al, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = al.Close() })
	opts.Registry, opts.Tokens, opts.Credentials, opts.Audit, opts.Version, opts.Logger = newRegistry(t), tokens.Verifier(), tokens, al, "test", quiet
	g, err := gateway.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	h, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL, tokens, dir
}

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connectHTTP(t *testing.T, endpoint, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: bearerRT{token}},
		MaxRetries: -1,
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = cs.Close() })
	}
	return cs, err
}

func TestHTTPEventDiscoveryRoutes(t *testing.T) {
	index, err := messaging.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	tokens, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	events, err := mcpevents.New(t.Context(), index, tokens, secrets.NewMemory(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, credentials, _ := startDaemonOpts(t, gateway.Options{InboxEvents: events})
	token, _, err := credentials.Create("fixture", []string{"inbox:read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/mcp", "/mcp/inbox", "/mcp/echo"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "\"capabilities\"") || strings.Contains(string(body), "\"events\"") != (path != "/mcp/echo") {
			t.Fatalf("%s discovery returned %s", path, body)
		}
	}
}

func TestHTTPRequiresToken(t *testing.T) {
	url, _, _ := startDaemon(t)
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

	for _, tc := range []struct{ path, header string }{
		{"/mcp", ""},
		{"/mcp", "Bearer gat_wrong"},
		{"/mcp/echo", ""},
	} {
		req, _ := http.NewRequest(http.MethodPost, url+tc.path, strings.NewReader(init))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with %q: status %d, want 401", tc.path, tc.header, resp.StatusCode)
		}
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: missing WWW-Authenticate header", tc.path)
		}
	}

	resp, err := http.Get(url + "/mcp/nope")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown connector: status %d, want 404", resp.StatusCode)
	}
}

func TestHTTPWithToken(t *testing.T) {
	url, tokens, dir := startDaemon(t)
	ctx := context.Background()

	good, _, err := tokens.Create("good", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := connectHTTP(t, url+"/mcp", good)
	if err != nil {
		t.Fatal(err)
	}
	if got := cs.InitializeResult().ServerInfo.Name; got != gateway.Name {
		t.Errorf("server name = %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("echo failed: %+v", res.Content)
	}

	// A token without the echo scope sees no echo tools and cannot call them.
	other, _, err := tokens.Create("other", []string{"whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	cs2, err := connectHTTP(t, url+"/mcp/echo", other)
	if err != nil {
		t.Fatal(err)
	}
	lt, err := cs2.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(lt.Tools) != 0 {
		t.Errorf("unscoped token sees %d tools", len(lt.Tools))
	}
	res, err = cs2.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi", "api_key": "s3cret"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "echo:read") {
		t.Errorf("unscoped call result = %+v", res.Content)
	}
	if _, err := cs2.ReadResource(ctx, &mcp.ReadResourceParams{URI: echo.InfoURI}); err == nil {
		t.Error("unscoped resource read succeeded")
	}

	// Revocation takes effect without restarting the server.
	if _, err := tokens.Revoke("good"); err != nil {
		t.Fatal(err)
	}
	if _, err := connectHTTP(t, url+"/mcp", good); err == nil {
		t.Error("revoked token accepted")
	}

	// Audit log: one ok call by "good", then a denied call (with its secret
	// argument redacted) and a denied read by "other".
	f, err := os.Open(filepath.Join(dir, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var entries []audit.Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.Contains(sc.Text(), "s3cret") {
			t.Error("secret argument written to audit log")
		}
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	want := []struct{ client, outcome string }{{"good", "ok"}, {"other", "denied"}, {"other", "denied"}}
	if len(entries) != len(want) {
		t.Fatalf("audit entries = %+v", entries)
	}
	for i, w := range want {
		if entries[i].Client != w.client || entries[i].Outcome != w.outcome || entries[i].Connector != echo.ID {
			t.Errorf("entry %d = %+v, want client %s outcome %s", i, entries[i], w.client, w.outcome)
		}
	}
}

func TestStdioProxy(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	secret, _, err := tokens.Create("proxy", []string{"echo:*"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientT, serverT := mcp.NewInMemoryTransports()
	errc := make(chan error, 1)
	go func() {
		errc <- gateway.RunStdioProxy(ctx, gateway.ProxyOptions{Endpoint: url + "/mcp", Token: secret, Version: "test", Transport: serverT})
	}()

	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	if cs.InitializeResult().Instructions == "" {
		t.Error("proxy dropped server instructions")
	}
	lt, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(lt.Tools) != 2 || lt.Tools[0].OutputSchema == nil {
		t.Fatalf("proxied tools = %+v", lt.Tools)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "via proxy"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || res.StructuredContent == nil {
		t.Errorf("proxied call = %+v", res)
	}
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: echo.InfoURI}); err != nil {
		t.Error(err)
	}
}

// TestStdioProxyFollowsDaemon checks that a long-running proxy client sees
// a token's changed scopes, announced with listChanged and only once.
func TestStdioProxyFollowsDaemon(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	secret, _, err := tokens.Create("proxy", []string{"echo:read", "whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientT, serverT := mcp.NewInMemoryTransports()
	go func() {
		_ = gateway.RunStdioProxy(ctx, gateway.ProxyOptions{Endpoint: url + "/mcp", Token: secret, Version: "test", Transport: serverT, Refresh: 20 * time.Millisecond})
	}()
	changed := make(chan struct{}, 10)
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
	})
	cs, err := c.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	count := func() int {
		lt, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(lt.Tools)
	}
	before := count()

	// Unchanged lists must not be announced.
	time.Sleep(100 * time.Millisecond)
	if len(changed) != 0 {
		t.Fatalf("listChanged sent %d times without a change", len(changed))
	}
	if _, err := tokens.SetScopes("proxy", nil, []string{"whatsapp:read"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("no listChanged after the token lost a scope")
	}
	if n := count(); n == 0 || n >= before {
		t.Errorf("after removing whatsapp:read the proxy lists %d tools, had %d", n, before)
	}
	if _, err := tokens.SetScopes("proxy", []string{"whatsapp:read"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("no listChanged after the scope came back")
	}
	// The proxy adds the tools back one at a time, and the SDK announces
	// changes that come within 10 ms of each other once: a slow run of adds
	// is announced in parts, the whole list by the last.
	deadline := time.Now().Add(2 * time.Second)
	for n := count(); n != before; n = count() {
		if time.Now().After(deadline) {
			t.Fatalf("after restoring whatsapp:read the proxy lists %d tools, want %d", n, before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTemplateScopes(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	ctx := context.Background()
	secret, _, err := tokens.Create("echo-only", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := connectHTTP(t, url+"/mcp", secret)
	if err != nil {
		t.Fatal(err)
	}
	lt, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(lt.ResourceTemplates) != 0 {
		t.Errorf("echo-only token sees %d resource templates", len(lt.ResourceTemplates))
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.HasPrefix(tool.Name, "inbox") {
			t.Errorf("echo-only token sees %s", tool.Name)
		}
	}
	conv := "middlebird://inbox/conversations/whatsapp:1@s.whatsapp.net"
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: conv})
	if err == nil || !strings.Contains(err.Error(), "whatsapp:read") {
		t.Errorf("template read without scope: %v", err)
	}

	// A network's read scope reaches only that network's conversations.
	tg, _, err := tokens.Create("tg", []string{"telegram:read"})
	if err != nil {
		t.Fatal(err)
	}
	cs3, err := connectHTTP(t, url+"/mcp", tg)
	if err != nil {
		t.Fatal(err)
	}
	if lt, err := cs3.ListResourceTemplates(ctx, nil); err != nil || len(lt.ResourceTemplates) != 1 {
		t.Errorf("telegram token templates = %+v, %v", lt, err)
	}
	if _, err := cs3.ReadResource(ctx, &mcp.ReadResourceParams{URI: conv}); err == nil {
		t.Error("telegram token read a WhatsApp conversation")
	}

	// With the scope, an unstarted connector fails cleanly instead of crashing.
	wa, _, err := tokens.Create("wa", []string{"whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	cs2, err := connectHTTP(t, url+"/mcp/inbox", wa)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs2.CallTool(ctx, &mcp.CallToolParams{Name: "inbox_get_messages", Arguments: map[string]any{"conversation_id": "whatsapp:1@s.whatsapp.net"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "not running") {
		t.Errorf("unstarted connector result = %+v", res.Content)
	}
}

func TestSendNeedsSendScope(t *testing.T) {
	n := &scopedChat{}
	n.online.Store(true)
	messaging.Networks.Register(n)
	t.Cleanup(func() { messaging.Networks.Unregister(n) })
	url, tokens, _ := startDaemon(t)
	ctx := context.Background()
	readOnly, _, _ := tokens.Create("reader", []string{"whatsapp:read", "telegram:read"})
	cs, err := connectHTTP(t, url+"/mcp", readOnly)
	if err != nil {
		t.Fatal(err)
	}
	lt, _ := cs.ListTools(ctx, nil)
	for _, tool := range lt.Tools {
		if tool.Name == "inbox_reply" {
			t.Errorf("read-only token sees %s", tool.Name)
		}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "inbox_reply", Arguments: map[string]any{"conversation_id": "telegram:user1", "text": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "telegram:send") {
		t.Errorf("send without scope = %+v", res.Content)
	}

	sender, _, _ := tokens.Create("sender", []string{"whatsapp:send"})
	cs2, err := connectHTTP(t, url+"/mcp", sender)
	if err != nil {
		t.Fatal(err)
	}
	lt, _ = cs2.ListTools(ctx, nil)
	var names []string
	for _, tool := range lt.Tools {
		names = append(names, tool.Name)
	}
	// inbox_reply answers on any network the token may send on.
	if !slices.Equal(names, []string{"inbox_reply"}) {
		t.Errorf("send-only token tools = %v", names)
	}
}

func TestHealthz(t *testing.T) {
	url, _, _ := startDaemon(t)
	resp, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var rep gateway.HealthReport
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	// Nothing is started, so every connector is down and the gateway
	// degraded, but the process answers 200.
	if resp.StatusCode != http.StatusOK || rep.Status != "degraded" || rep.Connectors["echo"] != connector.StatusDown {
		t.Errorf("healthz: %d %+v", resp.StatusCode, rep)
	}
}
