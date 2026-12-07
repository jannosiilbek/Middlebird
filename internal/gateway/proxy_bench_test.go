package gateway_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type measuredResponse struct {
	http.ResponseWriter
	bytes *atomic.Int64
}

func (w measuredResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w measuredResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes.Add(int64(n))
	return n, err
}

// BenchmarkStdioMirrorIdle measures authenticated upstream requests and response
// body bytes in two-second idle windows. The real proxy uses subprocess pipes
// and a 50 ms base refresh so a window covers 40 base intervals.
func BenchmarkStdioMirrorIdle(b *testing.B) {
	reg, err := connectors.Registry(nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	tokens, err := auth.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	token, _, err := tokens.Create("benchmark", []string{"echo:read", "whatsapp:read", "contacts:read", "calendar:read", "todo:read"})
	if err != nil {
		b.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Tokens: tokens.Verifier(), Version: "test", Logger: quiet})
	if err != nil {
		b.Fatal(err)
	}
	handler, err := g.Handler()
	if err != nil {
		b.Fatal(err)
	}
	var requests, bytes atomic.Int64
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests.Add(1)
		}
		handler.ServeHTTP(measuredResponse{w, &bytes}, r)
	}))
	b.Cleanup(httpServer.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "benchmark", Version: "1"}, nil)
	cs, err := client.Connect(b.Context(), &mcp.CommandTransport{Command: stdioProxyCommand(b.Context(), httpServer.URL+"/mcp", token)}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer cs.Close()
	catalog, err := cs.ListTools(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}
	res, err := cs.CallTool(b.Context(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "fixture"}})
	if err != nil || res.IsError {
		b.Fatalf("scoped call failed: %+v, %v", res, err)
	}
	time.Sleep(time.Second)
	b.ResetTimer()
	startRequests, startBytes := requests.Load(), bytes.Load()
	for range b.N {
		time.Sleep(2 * time.Second)
	}
	b.StopTimer()
	b.ReportMetric(float64(requests.Load()-startRequests)/float64(b.N), "POSTs/window")
	b.ReportMetric(float64(bytes.Load()-startBytes)/float64(b.N), "body-B/window")
	b.ReportMetric(float64(len(catalog.Tools)), "scoped-tools")
}
