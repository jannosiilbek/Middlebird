package gateway_test

import (
	"context"
	"os"
	"os/exec"
	"reflect"
	"strings"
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
