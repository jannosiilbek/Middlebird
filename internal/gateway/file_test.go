package gateway_test

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// photoNetwork is a running network whose one message has a photo.
type photoNetwork struct{ messaging.Network }

func (photoNetwork) Name() string { return "whatsapp" }
func (photoNetwork) Attachment(_ context.Context, q messaging.AttachmentRequest) (api.File, error) {
	if q.MessageID != "whatsapp:c1/m1" {
		return api.File{}, api.NotFound("no such message")
	}
	return api.NewFile("photo.jpg", "image/jpeg", []byte{0xff, 0xd8, 0xff})
}

// TestFileOutput checks that an operation returning a file is the file
// itself over HTTP and image content over MCP.
func TestFileOutput(t *testing.T) {
	messaging.Networks.Register(photoNetwork{})
	t.Cleanup(func() { messaging.Networks.Unregister(photoNetwork{}) })
	url, tokens, _ := startDaemon(t)
	tok, _, err := tokens.Create("files", []string{"whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, url+"/v1/inbox/messages/whatsapp:c1%2Fm1/attachment", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" || string(body) != "\xff\xd8\xff" ||
		resp.Header.Get("Content-Disposition") != `inline; filename=photo.jpg` || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("GET attachment = %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if status, out, _ := rest(t, "GET", url+"/v1/inbox/messages/whatsapp:c1%2Fnope/attachment", tok, ""); status != 404 {
		t.Errorf("missing attachment = %d %v", status, out)
	}

	cs, err := connectHTTP(t, url+"/mcp", tok)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	ctx := context.Background()
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := tool.OutputSchema.(map[string]any); tool.Name == "inbox_get_attachment" && (s == nil || s["properties"].(map[string]any)["data"] != nil) {
			t.Errorf("file tool output schema = %v; want the file's description without its bytes", tool.OutputSchema)
		}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "inbox_get_attachment", Arguments: map[string]any{"message_id": "whatsapp:c1/m1"}})
	if err != nil || res.IsError || len(res.Content) != 2 {
		t.Fatalf("call = %+v, %v", res, err)
	}
	if img, ok := res.Content[1].(*mcp.ImageContent); !ok || img.MIMEType != "image/jpeg" || string(img.Data) != "\xff\xd8\xff" {
		t.Errorf("content = %#v", res.Content[1])
	}
}
