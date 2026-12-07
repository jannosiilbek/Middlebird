package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// rest calls the REST API and decodes the JSON answer.
func rest(t *testing.T, method, url, token, body string, hdr ...string) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	if hdr != nil && hdr[0] == "Host" {
		req.Host = hdr[1]
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s %s: answer is not JSON: %s", method, url, b)
		}
	}
	return resp.StatusCode, m, resp.Header
}

func errorOf(m map[string]any) (code, msg string) {
	e, _ := m["error"].(map[string]any)
	code, _ = e["code"].(string)
	msg, _ = e["message"].(string)
	return code, msg
}

func TestHeadlessRoutes(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	for _, path := range []string{"/", "/inbox", "/login?code=example", "/assets/index.js"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s returned %d, want 404", path, resp.StatusCode)
		}
	}
	token, _, err := tokens.Create("headless-test", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	status, _, _ := rest(t, http.MethodGet, url+"/v1/echo?text=hello", "", "", "Cookie", "middlebird_session="+token)
	if status != http.StatusUnauthorized {
		t.Errorf("REST request with only a session cookie returned %d, want 401", status)
	}
}

func TestRESTCalls(t *testing.T) {
	url, tokens, dir := startDaemon(t)
	tok, _, err := tokens.Create("rest-client", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}

	status, out, _ := rest(t, "GET", url+"/v1/echo?text=h%C3%A9llo", tok, "")
	if status != 200 || out["text"] != "héllo" || out["characters"] != float64(5) {
		t.Errorf("GET /v1/echo = %d %v", status, out)
	}
	status, out, _ = rest(t, "GET", url+"/v1/echo/time?timezone=Europe/Tallinn", tok, "")
	if status != 200 || out["timezone"] != "Europe/Tallinn" {
		t.Errorf("GET /v1/echo/time = %d %v", status, out)
	}

	for _, c := range []struct {
		method, path, body string
		status             int
		code, msg          string
	}{
		{"GET", "/v1/echo/time?timezone=Nowhere/Land", "", 400, "invalid_argument", "IANA"},
		{"GET", "/v1/echo/time?zone=UTC", "", 400, "invalid_argument", `unexpected additional properties ["zone"]`},
		{"GET", "/v1/echo/time?timezone=UTC&timezone=CET", "", 400, "invalid_argument", "2 times"},
		{"GET", "/v1/echo", "", 400, "invalid_argument", `validating "arguments"`},
		{"POST", "/v1/echo", `{"text":"x"}`, 404, "not_found", "no operation at POST /v1/echo"},
		{"POST", "/v1/contacts/links", `[1]`, 400, "invalid_argument", "JSON object"},
		{"POST", "/v1/contacts/links?action=split", `{}`, 400, "invalid_argument", "JSON body"},
		{"GET", "/v1/todo/tasks", "", 403, "permission_denied", `lacks scope "todo:read"`},
		{"GET", "/v1/nothing", "", 404, "not_found", "openapi.json"},
	} {
		status, out, _ := rest(t, c.method, url+c.path, tok, c.body)
		code, msg := errorOf(out)
		if status != c.status || code != c.code || !strings.Contains(msg, c.msg) {
			t.Errorf("%s %s = %d %s %q, want %d %s ~%q", c.method, c.path, status, code, msg, c.status, c.code, c.msg)
		}
	}

	if status, _, hdr := rest(t, "GET", url+"/v1/echo/time", "", ""); status != 401 || !strings.Contains(hdr.Get("WWW-Authenticate"), "Bearer") {
		t.Errorf("no token = %d %v", status, hdr)
	}
	if status, _, _ := rest(t, "GET", url+"/v1/echo/time", tok, "", "Host", "evil.example:7777"); status != 403 {
		t.Errorf("rebound Host = %d, want 403", status)
	}

	// The audit log records REST calls like MCP ones, with their transport.
	b, err := os.ReadFile(filepath.Join(dir, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var first audit.Entry
	if err := json.Unmarshal(bytes.SplitN(b, []byte("\n"), 2)[0], &first); err != nil {
		t.Fatal(err)
	}
	if first.Client != "rest-client" || first.Transport != "http" || first.Method != "GET /v1/echo" || first.Tool != "echo" || first.Outcome != "ok" {
		t.Errorf("first audit entry = %+v", first)
	}
}

func TestRESTCORS(t *testing.T) {
	url := startDaemonWith(t, gateway.Options{CORSOrigins: []string{"http://localhost:5173"}})
	preflight := func(origin string) (int, http.Header) {
		status, _, hdr := rest(t, "OPTIONS", url+"/v1/echo", "", "", "Origin", origin, "Access-Control-Request-Method", "POST")
		return status, hdr
	}
	if status, hdr := preflight("http://localhost:5173"); status != 204 || hdr.Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		!strings.Contains(hdr.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("allowed preflight = %d %v", status, hdr)
	}
	if status, hdr := preflight("https://evil.example"); status != 403 || hdr.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("other origin preflight = %d %v", status, hdr)
	}
}

func TestOpenAPI(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	tok, _, _ := tokens.Create("rest-client", []string{"echo:read"})
	status, doc, _ := rest(t, "GET", url+"/v1/openapi.json", tok, "")
	if status != 200 || doc["openapi"] != "3.1.0" {
		t.Fatalf("openapi.json = %d %v", status, doc["openapi"])
	}
	paths, _ := doc["paths"].(map[string]any)
	if got := slices.Sorted(maps.Keys(paths)); !slices.Equal(got, []string{"/v1/echo", "/v1/echo/time"}) {
		t.Errorf("echo:read token sees paths %v", got)
	}
	time := paths["/v1/echo/time"].(map[string]any)["get"].(map[string]any)
	if time["operationId"] != "echo_server_time" || len(time["parameters"].([]any)) != 1 {
		t.Errorf("GET /v1/echo/time = %v", time)
	}
	echo := paths["/v1/echo"].(map[string]any)["get"].(map[string]any)
	if echo["operationId"] != "echo" || echo["requestBody"] != nil || len(echo["parameters"].([]any)) != 1 {
		t.Errorf("GET /v1/echo = %v", echo)
	}
}

// TestTransportsAgree calls every operation over MCP and over the REST API
// with the same input and requires the same answer: the same output (by
// fields; times differ) or the same error message, classified (not internal).
func TestTransportsAgree(t *testing.T) {
	url, tokens, _ := startDaemon(t)
	tok, _, _ := tokens.Create("all", []string{"*"})
	cs, err := connectHTTP(t, url+"/mcp", tok)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: newRegistry(t), Version: "test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	ops := g.Operations()
	if len(ops) < 40 {
		t.Fatalf("only %d operations", len(ops))
	}
	for _, op := range ops {
		t.Run(op.Name, func(t *testing.T) {
			args := map[string]any{}
			path := op.Path()
			for _, p := range op.PathParams() {
				args[p] = "x:1"
				path = strings.ReplaceAll(path, "{"+p+"}", "x:1")
			}
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: op.Name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			body := ""
			if m := op.Method(); m == "POST" || m == "PATCH" {
				body = "{}"
			}
			status, out, _ := rest(t, op.Method(), url+path, tok, body)
			if res.IsError {
				code, msg := errorOf(out)
				if api.Kind(code) == api.KindInternal {
					t.Errorf("unclassified error %q", msg)
				}
				if want := res.Content[0].(*mcp.TextContent).Text; msg != want || status != api.Kind(code).Status() || status == 200 {
					t.Errorf("REST = %d %s %q, MCP error %q", status, code, msg, want)
				}
				return
			}
			var mcpOut map[string]any
			b, _ := json.Marshal(res.StructuredContent)
			_ = json.Unmarshal(b, &mcpOut)
			if status != 200 || !slices.Equal(slices.Sorted(maps.Keys(out)), slices.Sorted(maps.Keys(mcpOut))) {
				t.Errorf("REST = %d %v, MCP %v", status, out, mcpOut)
			}
		})
	}
}
