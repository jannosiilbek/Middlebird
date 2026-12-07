package gateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Both bridge tests run the production stdio transport on subprocess pipes.
func stdioProxyCommand(ctx context.Context, endpoint, token string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStdioProxyProcess$")
	cmd.Env = append(os.Environ(), "MIDDLEBIRD_TEST_PROXY_ENDPOINT="+endpoint, "MIDDLEBIRD_TEST_PROXY_TOKEN="+token)
	return cmd
}

func TestStdioProxyProcess(t *testing.T) {
	endpoint := os.Getenv("MIDDLEBIRD_TEST_PROXY_ENDPOINT")
	if endpoint == "" {
		return
	}
	err := gateway.RunStdioProxy(t.Context(), gateway.ProxyOptions{
		Endpoint: endpoint, Token: os.Getenv("MIDDLEBIRD_TEST_PROXY_TOKEN"), Refresh: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
}

type conversationNetwork struct{ messaging.Network }

func (conversationNetwork) Name() string { return "whatsapp" }

func (conversationNetwork) Messages(_ context.Context, req messaging.MessagesRequest) (messaging.MessagesResult, error) {
	return messaging.MessagesResult{Conversation: messaging.ConversationInfo{ID: req.ConversationID}}, nil
}

type scopedChat struct {
	conversationNetwork
	online atomic.Bool
}

func (n *scopedChat) ReplyReady(context.Context) bool               { return n.online.Load() }
func (n *scopedChat) AttachmentDownloadsReady(context.Context) bool { return n.online.Load() }

func TestScopedMCPGuidance(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	n := &scopedChat{}
	n.online.Store(true)
	messaging.Networks.Register(n)
	t.Cleanup(func() { messaging.Networks.Unregister(n) })
	for _, tc := range []struct {
		key, endpoint string
		scopes        []string
		want, absent  []string
	}{
		{"read", "/mcp", []string{"whatsapp:read"}, []string{"inbox_get_messages", "inbox_search", "inbox_get_attachment"}, []string{"contacts_list_contacts", "inbox_reply", "email_send_message"}},
		{"restricted", "/mcp/inbox", []string{"whatsapp:read", "contacts:read"}, []string{"inbox_get_messages", "inbox_get_attachment"}, []string{"contacts_list_contacts", "inbox_reply"}},
		{"send", "/mcp", []string{"whatsapp:send"}, []string{"inbox_reply"}, []string{"inbox_get_messages", "inbox_get_attachment", "email_send_message"}},
		{"outlook", "/mcp", []string{"outlook:read"}, []string{"inbox_search"}, []string{"inbox_get_attachment", "email_search_threads", "inbox_reply"}},
		{"mixed", "/mcp", []string{"outlook:read", "whatsapp:read", "whatsapp:send"}, []string{"inbox_get_attachment", "inbox_reply"}, nil},
		{"offline", "/mcp", []string{"inbox:read", "inbox:send"}, []string{"inbox_get_messages"}, []string{"inbox_reply", "inbox_get_attachment"}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			n.online.Store(tc.key != "offline")
			token, _, err := tokens.Create(tc.key, tc.scopes)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			upstream, err := connectHTTP(t, url+tc.endpoint, token)
			if err != nil {
				t.Fatal(err)
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
			stdio, err := client.Connect(ctx, &mcp.CommandTransport{Command: stdioProxyCommand(ctx, url+tc.endpoint, token)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stdio.Close() }()
			for _, s := range []*mcp.ClientSession{upstream, stdio} {
				guide := s.InitializeResult().Instructions
				tools, err := s.ListTools(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				present := map[string]bool{}
				for _, tool := range tools.Tools {
					present[tool.Name] = true
				}
				for _, name := range tc.want {
					if !present[name] {
						t.Errorf("missing tool %s", name)
					}
				}
				for _, name := range tc.absent {
					if present[name] || strings.Contains(guide, name) {
						t.Errorf("unexpected %s in catalog or guidance: %s", name, guide)
					}
				}
				for _, line := range strings.Split(guide, "\n- ")[1:] {
					name, _, _ := strings.Cut(line, ":")
					if !present[name] {
						t.Errorf("unavailable recommendation %s", name)
					}
				}
				if present["inbox_get_messages"] && !strings.Contains(guide, "by name, email or handle") {
					t.Errorf("missing direct person lookup: %s", guide)
				}
				if present["inbox_reply"] && !strings.Contains(guide, "inbox_reply") {
					t.Error("missing reply guidance")
				}
			}
		})
	}
}

func TestStdioResourceTemplates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	messaging.Networks.Register(conversationNetwork{})
	t.Cleanup(func() { messaging.Networks.Unregister(conversationNetwork{}) })
	url, tokens, _ := startDaemon(t)
	token, _, err := tokens.Create("template-test", []string{"echo:read", "whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := url + "/mcp"
	direct, err := connectHTTP(t, endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "template-test", Version: "1"}, nil)
	proxy, err := client.Connect(ctx, &mcp.CommandTransport{Command: stdioProxyCommand(ctx, endpoint, token)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	checkDiscovery := func(want int) {
		t.Helper()
		expected, err := direct.ListResourceTemplates(ctx, nil)
		if err != nil || len(expected.ResourceTemplates) != want {
			t.Fatalf("direct template list: %+v, %v", expected, err)
		}
		for deadline := time.Now().Add(3 * time.Second); ; {
			got, err := proxy.ListResourceTemplates(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if reflect.DeepEqual(got.ResourceTemplates, expected.ResourceTemplates) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("proxied template list: %+v, want %+v", got.ResourceTemplates, expected.ResourceTemplates)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	const id = "whatsapp:fixture@example.invalid/subpart"
	uri := messaging.ConversationURIPrefix + id
	checkRead := func(allowed bool) {
		t.Helper()
		for _, session := range []*mcp.ClientSession{direct, proxy} {
			r, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
			if !allowed {
				if err == nil || !strings.Contains(err.Error(), "permission denied") {
					t.Fatalf("read after scope loss: %+v, %v", r, err)
				}
				continue
			}
			if err != nil || len(r.Contents) != 1 || r.Contents[0].URI != uri ||
				r.Contents[0].MIMEType != "application/json" || !strings.Contains(r.Contents[0].Text, id) {
				t.Fatalf("concrete conversation read: %+v, %v", r, err)
			}
		}
	}
	checkDiscovery(1)
	checkRead(true)
	// The template stays visible under another network scope, but reads
	// must check the current grant for the requested conversation.
	if _, err := tokens.SetScopes("template-test", []string{"telegram:read"}, []string{"whatsapp:read"}); err != nil {
		t.Fatal(err)
	}
	checkRead(false)
	if _, err := tokens.SetScopes("template-test", nil, []string{"telegram:read"}); err != nil {
		t.Fatal(err)
	}
	checkDiscovery(0)
	if _, err := tokens.SetScopes("template-test", []string{"whatsapp:read"}, nil); err != nil {
		t.Fatal(err)
	}
	checkDiscovery(1)
	checkRead(true)
}

// connectMirrorFixture serves an SDK fixture over authenticated loopback HTTP
// and connects a client to its stdio mirror.
func connectMirrorFixture(t *testing.T, upstream *mcp.Server) *mcp.ClientSession {
	t.Helper()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return upstream }, &mcp.StreamableHTTPOptions{Stateless: true})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			http.Error(w, "missing fixture bearer", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: stdioProxyCommand(ctx, server.URL, "fixture-token")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestMirrorOptionalCatalogs(t *testing.T) {
	for _, capability := range []string{"tools", "resources"} {
		t.Run(capability, func(t *testing.T) {
			caps := &mcp.ServerCapabilities{}
			if capability == "tools" {
				caps.Tools = &mcp.ToolCapabilities{}
			} else {
				caps.Resources = &mcp.ResourceCapabilities{}
			}
			upstream := mcp.NewServer(&mcp.Implementation{Name: "optional", Version: "1"}, &mcp.ServerOptions{Capabilities: caps})
			upstream.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					if (capability == "tools" && strings.HasPrefix(method, "resources/")) || (capability == "resources" && method == "tools/list") {
						t.Errorf("discovered unadvertised capability with %s", method)
						return nil, errors.New("unavailable")
					}
					return next(ctx, method, req)
				}
			})
			cs := connectMirrorFixture(t, upstream)
			got := cs.InitializeResult().Capabilities
			if (got.Tools != nil) != (caps.Tools != nil) || (got.Resources != nil) != (caps.Resources != nil) {
				t.Errorf("mirrored capabilities = %+v, want %+v", got, caps)
			}
		})
	}
}

func TestMirrorKeepsLastCompleteCatalogOnFailure(t *testing.T) {
	upstream := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Resources: &mcp.ResourceCapabilities{}}})
	tool := &mcp.Tool{Name: "fixture", InputSchema: map[string]any{"type": "object"}}
	upstream.AddTool(tool, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	})
	var fail atomic.Bool
	failed := make(chan struct{}, 1)
	upstream.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "resources/templates/list" && fail.Load() {
				select {
				case failed <- struct{}{}:
				default:
				}
				return nil, errors.New("synthetic catalog outage")
			}
			return next(ctx, method, req)
		}
	})
	cs := connectMirrorFixture(t, upstream)
	count := func() int {
		t.Helper()
		got, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(got.Tools)
	}
	if count() != 1 {
		t.Fatal("missing initial tool")
	}
	fail.Store(true)
	upstream.RemoveTools(tool.Name)
	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe transient catalog error")
	}
	if count() != 1 {
		t.Fatal("published partial catalog after list failure")
	}
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "fixture", Arguments: map[string]any{}}); err == nil && !res.IsError {
		t.Fatal("stale declaration bypassed upstream removal")
	}
	fail.Store(false)
	for deadline := time.Now().Add(2 * time.Second); count() != 0; {
		if time.Now().After(deadline) {
			t.Fatal("did not recover from transient error")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
