package inbox

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func TestPreviewMCPAndREST(t *testing.T) {
	c := start(t)
	withFakeNetwork(t)
	ctx := t.Context()
	const conv = "whatsapp:group"
	const id = conv + "/live"
	if err := c.store.Batch(ctx, func(b *messaging.Batch) error {
		if _, err := b.PutMessage(ctx, messaging.Message{ID: id, ConversationID: conv, SenderID: "whatsapp:other", Timestamp: time.Now(), Kind: messaging.KindText}, messaging.Group); err != nil {
			return err
		}
		return b.RecordArrival(ctx, id, "whatsapp:me@s.whatsapp.net")
	}); err != nil {
		t.Fatal(err)
	}
	reg := connector.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	ts, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := ts.Create("reader", []string{"whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Tokens: ts.Verifier(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp/inbox", HTTPClient: oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "inbox_preview_event_filter", Arguments: map[string]any{"account": "whatsapp", "conversation_id": conv}})
	if err == nil && res.IsError {
		t.Fatal(res.Content[0].(*mcp.TextContent).Text)
	}
	if err != nil || res.IsError {
		t.Fatalf("MCP preview %v %v", res, err)
	}
	var m messaging.ReceiptPreview
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &m); err != nil || m.Matched != 1 || len(m.Examples) != 1 || m.Examples[0] != id {
		t.Fatalf("MCP %+v %v", m, err)
	}
	for _, tc := range []struct {
		query   string
		status  int
		matches int
	}{{"account=whatsapp&conversation_id=whatsapp%3Agroup", http.StatusOK, 1}, {"account=whatsapp&conversation_id=whatsapp%3Aother", http.StatusOK, 0}, {"account=gmail%3Awork", http.StatusForbidden, 0}, {"account=whatsapp&has_attachment=false", http.StatusBadRequest, 0}} {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/inbox/events/preview?"+tc.query, nil)
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		var got messaging.ReceiptPreview
		e = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if e != nil || resp.StatusCode != tc.status || got.Matched != tc.matches {
			t.Fatalf("REST %s: %d %+v %v", tc.query, resp.StatusCode, got, e)
		}
	}
}
