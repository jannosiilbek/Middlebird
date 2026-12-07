package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/gateway"
)

// Run the production StdioTransport on real subprocess pipes, isolated from the
// test runner's own stdin/stdout. Only the loopback fixture accepts this bearer.
func TestEventProxyProcess(t *testing.T) {
	endpoint := os.Getenv("MIDDLEBIRD_TEST_EVENT_PROXY")
	if endpoint == "" {
		return
	}
	if err := gateway.RunStdioProxy(t.Context(), gateway.ProxyOptions{Endpoint: endpoint, Token: "fixture-token"}); err != nil {
		t.Fatal(err)
	}
}

func TestStdioEventBridge(t *testing.T) {
	for _, name := range []string{"inbox.message.created", "inbox.message.tag_added"} {
		t.Run(name, func(t *testing.T) { testStdioEventBridge(t, true, name) })
	}
	t.Run("disabled", func(t *testing.T) { testStdioEventBridge(t, false, "inbox.message.created") })
}

func testStdioEventBridge(t *testing.T, initiallyEnabled bool, name string) {
	var enabled, rejectDiscovery atomic.Bool
	enabled.Store(initiallyEnabled)
	capability := map[string]any{"fixtureOption": true}
	definition := map[string]any{"name": name}
	filter := map[string]any{"account": "fixture", "include_any_tags": []any{"fixture-tag"}}
	if name == "inbox.message.created" {
		filter["sender_domain"] = "example.org"
		filter["has_attachment"] = false
	}
	delivery := map[string]any{"mode": "webhook", "url": "https://receiver.invalid/test", "secret": "fixture-only"}
	subscribe := map[string]any{"name": name, "arguments": filter, "delivery": delivery, "cursor": "c:3", "ttlMs": nil}
	unsubscribe := map[string]any{"name": name, "arguments": filter, "delivery": map[string]any{"mode": "webhook", "url": "https://receiver.invalid/test"}}
	saved := map[string]any{"id": "fixture-sub", "cursor": "c:4", "refreshBefore": nil}
	failure := map[string]any{"code": float64(-32015), "message": "Callback verification failed", "data": map[string]any{"reason": "challenge_failed"}}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("missing proxy bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var rpc struct {
			ID     any
			Method string
			Params map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Error(err)
			return
		}
		if rpc.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": rpc.ID}
		caps := map[string]any{"tools": map[string]any{}, "resources": map[string]any{}}
		if enabled.Load() {
			caps["events"] = capability
		}
		if rpc.Method == "events/list" && enabled.Load() {
			meta, _ := rpc.Params["_meta"].(map[string]any)
			info, _ := meta["io.modelcontextprotocol/clientInfo"].(map[string]any)
			if info["name"] != "middlebird-stdio-proxy" || meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
				t.Error("wrong identity or protocol version on authenticated HTTP hop")
			}
		}
		delete(rpc.Params, "_meta")
		switch rpc.Method {
		case "initialize":
			reply["result"] = map[string]any{"protocolVersion": "2025-11-25", "serverInfo": map[string]string{"name": "fixture", "version": "1"}, "capabilities": caps}
		case "server/discover":
			if rejectDiscovery.Load() {
				reply["error"] = failure
				break
			}
			reply["result"] = map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": caps, "_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "fixture", "version": "1"}}}
		case "tools/list":
			reply["result"] = map[string]any{"tools": []any{}}
		case "resources/list":
			reply["result"] = map[string]any{"resources": []any{}}
		case "events/list":
			if !enabled.Load() {
				reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
				break
			}
			if rpc.Params["cursor"] != "page-two" {
				t.Error("list cursor lost")
			}
			reply["result"] = map[string]any{"events": []any{definition}, "nextCursor": "page-three"}
		case "events/subscribe":
			if rpc.Params["cursor"] == "reject" {
				reply["error"] = failure
				break
			}
			if !reflect.DeepEqual(rpc.Params, subscribe) {
				t.Error("subscription arguments, delivery or null TTL changed")
			}
			reply["result"] = saved
		case "events/unsubscribe":
			if !reflect.DeepEqual(rpc.Params, unsubscribe) {
				t.Error("unsubscribe identity changed")
			}
			reply["result"] = map[string]any{}
		default:
			if rpc.Method == "events/unsupported" {
				t.Error("unregistered event method reached the daemon")
			}
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		// Middlebird can return SSE on legacy HTTP and JSON on the modern transport.
		if rpc.Method == "initialize" {
			data, err := json.Marshal(reply)
			if err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, err = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			if err != nil {
				t.Error(err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Error(err)
		}
	}))
	defer fixture.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEventProxyProcess$")
	cmd.Env = append(os.Environ(), "MIDDLEBIRD_TEST_EVENT_PROXY="+fixture.URL)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		input.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	enc, dec := json.NewEncoder(input), json.NewDecoder(output)
	type response struct {
		Result map[string]any
		Error  map[string]any
	}
	call := func(method string, params any) response {
		t.Helper()
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var reply response
		if err := dec.Decode(&reply); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return reply
	}
	info := map[string]any{"name": "downstream-fixture", "version": "1"}
	legacy := map[string]any{"protocolVersion": "2025-11-25", "clientInfo": info, "capabilities": map[string]any{}}
	modern := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": info, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}
	checkCaps := func(reply response, want bool) {
		t.Helper()
		caps, ok := reply.Result["capabilities"].(map[string]any)
		if !ok || caps["tools"] == nil || caps["resources"] == nil {
			t.Fatalf("missing proxy capabilities: %+v", reply)
		}
		value, present := caps["events"]
		if present != want || (want && !reflect.DeepEqual(value, capability)) {
			t.Fatalf("event capability = %v, present = %v, want present = %v", value, present, want)
		}
	}
	init := call("initialize", legacy)
	checkCaps(init, initiallyEnabled)
	if init.Result["protocolVersion"] != "2025-11-25" || init.Result["resultType"] != nil {
		t.Fatal("legacy negotiation changed")
	}
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		t.Fatal(err)
	}
	discover := call("server/discover", modern)
	checkCaps(discover, initiallyEnabled)
	if discover.Result["resultType"] != "complete" || discover.Result["supportedVersions"] == nil {
		t.Fatal("modern negotiation changed")
	}
	if !initiallyEnabled {
		if got := call("events/list", map[string]any{}); got.Error["code"] != float64(-32601) {
			t.Fatalf("disabled list: %+v", got)
		}
		if got := call("tools/list", map[string]any{}); got.Result["tools"] == nil {
			t.Fatalf("disabled tools list: %+v", got)
		}
		return
	}
	if got := call("events/list", map[string]any{"cursor": "page-two", "_meta": modern["_meta"]}); !reflect.DeepEqual(got.Result, map[string]any{"events": []any{definition}, "nextCursor": "page-three"}) {
		t.Fatalf("list: %+v", got)
	}
	if got := call("events/subscribe", subscribe); !reflect.DeepEqual(got.Result, saved) {
		t.Fatalf("subscribe: %+v", got)
	}
	if got := call("events/unsubscribe", unsubscribe); !reflect.DeepEqual(got.Result, map[string]any{}) {
		t.Fatalf("unsubscribe: %+v", got)
	}
	if got := call("events/subscribe", map[string]any{"cursor": "reject"}); !reflect.DeepEqual(got.Error, failure) {
		t.Fatalf("upstream error: %+v", got)
	}
	enabled.Store(false)
	checkCaps(call("server/discover", modern), false)
	if got := call("events/list", map[string]any{}); got.Error["code"] != float64(-32601) {
		t.Fatalf("disabled list: %+v", got)
	}
	enabled.Store(true)
	rejectDiscovery.Store(true)
	checkCaps(call("server/discover", modern), false)
	if got := call("events/unsupported", map[string]any{}); got.Error["code"] != float64(-32601) {
		t.Fatalf("unknown event method: %+v", got)
	}

}
