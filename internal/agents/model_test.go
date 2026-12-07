package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// claudeServer is a fake Claude API: it records each request and answers
// with the next of queue, then with status and body.
type claudeServer struct {
	status int
	body   string
	queue  []string
	req    map[string]any
	reqs   []map[string]any
	header http.Header
}

func (s *claudeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer sk-test" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`)
		return
	}
	b, _ := io.ReadAll(r.Body)
	s.req, s.header = nil, r.Header
	_ = json.Unmarshal(b, &s.req)
	s.reqs = append(s.reqs, s.req)
	status, body := s.status, s.body
	if len(s.queue) > 0 {
		status, body = http.StatusOK, s.queue[0]
		s.queue = s.queue[1:]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func message(stop, content, usage string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"` + stop + `","content":` + content + `,"usage":` + usage + `}`
}

func (s *claudeServer) answer(stop, content, usage string) {
	s.status, s.body, s.reqs = http.StatusOK, message(stop, content, usage), nil
}

const smallUsage = `{"input_tokens":10,"output_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`

// TestClaude runs conversations against a fake Claude API: what the loop
// asks for, how replies and results go back, what they cost and how
// failures map to the agents' errors.
func TestClaude(t *testing.T) {
	fake := &claudeServer{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sec := secrets.NewMemory()
	c := &Claude{Secrets: sec, Options: []option.RequestOption{option.WithBaseURL(srv.URL), option.WithMaxRetries(0)}}
	ctx := t.Context()
	schema := map[string]any{"type": "object"}
	converse := func(model string, tools []Tool, schema map[string]any) (*Run, Answer, error) {
		r := NewRun(&api.Ops{}, c, openStore(t), toolAgent{}, nil)
		r.Model, r.tools = model, tools
		a, err := r.Converse(ctx, Ask{Case: map[string]string{"case": "x"}, Schema: schema})
		return r, a, err
	}

	// No key, or one the API rejects, is a precondition.
	if ok, _ := c.Ready(""); ok {
		t.Fatal("ready without a key")
	}
	if _, _, err := converse(DefaultModel, nil, schema); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("no key: %v", err)
	}
	_ = sec.Set(APIKeySecret, "sk-bad")
	if _, _, err := converse(DefaultModel, nil, schema); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("bad key: %v", err)
	}
	_ = sec.Set(APIKeySecret, "sk-test\n")

	// One structured answer: server-side fallbacks, effort high, adaptive
	// thinking summarized, the system prefix cached for an hour and no
	// automatic cache without tools.
	fake.answer("end_turn", `[{"type":"text","text":"{\"ok\":true}"}]`,
		`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":1000000,"cache_creation_input_tokens":0}`)
	r, ans, err := converse(DefaultModel, nil, schema)
	if err != nil {
		t.Fatal(err)
	}
	if u := r.Usage(); ans.Text != `{"ok":true}` || u.Calls != 1 || !near(u.CostUSD, 4+2+0.2) {
		t.Fatalf("answer %+v, usage %+v", ans, u)
	}
	if !strings.Contains(fake.header.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") || fake.req["fallbacks"] != "default" {
		t.Fatalf("betas %q, fallbacks %v", fake.header.Get("Anthropic-Beta"), fake.req["fallbacks"])
	}
	sys := fake.req["system"].([]any)
	if len(sys) != 3 || sys[0].(map[string]any)["cache_control"] != nil || jsonOf(sys[2].(map[string]any)["cache_control"]) != `{"ttl":"1h","type":"ephemeral"}` {
		t.Fatalf("system = %v", sys)
	}
	oc := fake.req["output_config"].(map[string]any)
	if oc["effort"] != "high" || fake.req["max_tokens"] != float64(DefaultMaxTokens) || oc["format"].(map[string]any)["type"] != "json_schema" {
		t.Fatalf("output_config = %v", oc)
	}
	if got := jsonOf(fake.req["thinking"]); got != `{"display":"summarized","type":"adaptive"}` {
		t.Fatalf("thinking = %s", got)
	}
	for _, k := range []string{"tool_choice", "cache_control", "tools"} {
		if v, ok := fake.req[k]; ok && v != nil && jsonOf(v) != "[]" {
			t.Errorf("%s is set: %v", k, v)
		}
	}

	// A tool loop: the tools go as the operations' schemas, the
	// conversation's tail is cached automatically, the model's reply goes
	// back as it came (its reasoning too), and the results follow it; the
	// chat keeps the reasoning as a step.
	tools := []Tool{{Name: "inbox_search", Description: "Search messages.", ReadOnly: true, Input: map[string]any{
		"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []any{"query"}, "additionalProperties": false,
	}}}
	fake.answer("end_turn", `[{"type":"text","text":"Done."}]`, smallUsage)
	fake.queue = []string{message("tool_use", `[{"type":"thinking","thinking":"look it up","signature":"sig"},{"type":"text","text":"Searching."},
		{"type":"tool_use","id":"tu_1","name":"inbox_search","input":{"query":"slides"}}]`, smallUsage)}
	r, ans, err = converse(DefaultModel, tools, nil)
	if err != nil || ans.Text != "Done." || len(fake.reqs) != 2 {
		t.Fatalf("loop = %+v, %v after %d requests", ans, err, len(fake.reqs))
	}
	first := fake.reqs[0]
	if got := jsonOf(first["tools"]); got != `[{"description":"Search messages.","input_schema":{"additionalProperties":false,"properties":{"query":{"type":"string"}},"required":["query"],"type":"object"},"name":"inbox_search"}]` {
		t.Fatalf("tools = %s", got)
	}
	if jsonOf(first["cache_control"]) != `{"type":"ephemeral"}` {
		t.Fatalf("cache_control = %v", first["cache_control"])
	}
	if jsonOf(first["context_management"]) != `{"edits":[{"type":"clear_tool_uses_20250919"}]}` || !strings.Contains(fake.header.Get("Anthropic-Beta"), "context-management-2025-06-27") {
		t.Fatalf("context_management = %v, betas %q", first["context_management"], fake.header.Get("Anthropic-Beta"))
	}
	msgs := fake.reqs[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %v", msgs)
	}
	if got := jsonOf(msgs[1]); got != `{"content":[{"signature":"sig","thinking":"look it up","type":"thinking"},{"text":"Searching.","type":"text"},{"id":"tu_1","input":{"query":"slides"},"name":"inbox_search","type":"tool_use"}],"role":"assistant"}` {
		t.Fatalf("the reply went back as %s", got)
	}
	res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if res["type"] != "tool_result" || res["tool_use_id"] != "tu_1" || res["is_error"] != true {
		t.Fatalf("results went as %s", jsonOf(msgs[2]))
	}
	ch, _ := r.store.Chat(ctx, ans.Chat)
	if kinds := stepKinds(ch); !slices.Equal(kinds, []string{StepUser, StepReply, StepThinking, StepText, StepCall, StepReply, StepText}) || ch.Steps[2].Text != "look it up" || ch.Steps[4].Status != CallFailed {
		t.Fatalf("steps = %v: %+v", kinds, ch.Steps)
	}
	// The chat rebuilds the conversation as the model had it.
	h, err := r.store.History(ctx, ans.Chat)
	if err != nil || len(h) != 4 || jsonOf(h[1]) != jsonOf(msgs[1]) {
		t.Fatalf("history = %s, %v", jsonOf(h), err)
	}

	// Many tools: the ones that change something load on demand through
	// tool search.
	var many []Tool
	for i := range deferAbove + 1 {
		many = append(many, Tool{Name: fmt.Sprint("t", i), Input: map[string]any{"type": "object"}, ReadOnly: i > 0})
	}
	fake.answer("end_turn", `[{"type":"text","text":"Ok."}]`, smallUsage)
	r = NewRun(&api.Ops{}, c, openStore(t), toolAgent{}, nil)
	r.tools, r.Effort = many, "max"
	if _, err := r.Converse(ctx, Ask{Case: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	sent := fake.req["tools"].([]any)
	if len(sent) != deferAbove+2 || sent[0].(map[string]any)["type"] != "tool_search_tool_bm25_20251119" ||
		sent[1].(map[string]any)["defer_loading"] != true || sent[2].(map[string]any)["defer_loading"] != nil || fake.req["output_config"].(map[string]any)["effort"] != "max" {
		t.Fatalf("tools = %v, output_config = %v", sent[:3], fake.req["output_config"])
	}

	// Each attempt costs at its own model's prices, hour-long cache writes
	// at twice the input price; a decline before any output only in a
	// category the API bills.
	for category, declined := range map[string]float64{`"bio"`: 4, `"cyber"`: 0, `null`: 0} {
		fake.answer("end_turn", `[{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-4-8"},"trigger":{"type":"refusal","category":`+category+`}},{"type":"text","text":"{}"}]`,
			`{"input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":1000000,"cache_creation_input_tokens":1000000,"iterations":[
				{"type":"message","model":"claude-opus-5-5","input_tokens":1000000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},
				{"type":"fallback_message","model":"claude-opus-4-8","input_tokens":1000000,"output_tokens":100000,"cache_read_input_tokens":1000000,"cache_creation_input_tokens":1000000,
				 "cache_creation":{"ephemeral_1h_input_tokens":500000,"ephemeral_5m_input_tokens":500000}}]}`)
		r, _, err := converse(DefaultModel, nil, schema)
		if u := r.Usage(); err != nil || !near(u.CostUSD, declined+(5+2.5+0.5+3.125+5)) || u.InputTokens != 2000000 || u.CacheWriteTokens != 1000000 {
			t.Fatalf("fallback after a %s decline: usage %+v, %v", category, u, err)
		}
	}
	// Haiku 5.5 bills a prompt over 100K tokens at five times its prices.
	for in, cost := range map[int64]float64{100_000: 0.01 + 0.0005, 100_001: 0.0500005 + 0.0025} {
		fake.answer("end_turn", `[{"type":"text","text":"{}"}]`, fmt.Sprintf(`{"input_tokens":%d,"output_tokens":1000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`, in))
		fake.body = strings.Replace(fake.body, `"model":"claude-opus-5-5"`, `"model":"claude-haiku-5-5"`, 1)
		if r, _, err := converse("claude-haiku-5-5", nil, nil); err != nil || !near(r.Usage().CostUSD, cost) {
			t.Fatalf("haiku with %d input tokens: usage %+v, %v", in, r.Usage(), err)
		}
	}
	// Haiku has no fallback model.
	if _, ok := fake.req["fallbacks"]; ok || strings.Contains(fake.header.Get("Anthropic-Beta"), "fallback") {
		t.Fatalf("haiku fallbacks %v, betas %q", fake.req["fallbacks"], fake.header.Get("Anthropic-Beta"))
	}

	// Stop reasons and API errors map to the agents' errors. A refusal
	// before any output is billed only in some categories.
	for category, billed := range map[string]bool{"reasoning_extraction": true, "general_harms": false} {
		fake.answer("refusal", `[]`, `{"input_tokens":1000000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`)
		fake.body = strings.Replace(fake.body, `"stop_reason":"refusal"`, `"stop_reason":"refusal","stop_details":{"type":"refusal","category":`+strconv.Quote(category)+`}`, 1)
		if r, _, err := converse(DefaultModel, nil, schema); !errors.Is(err, ErrRefused) || r.Usage().InputTokens != 1000000 || (r.Usage().CostUSD > 0) != billed {
			t.Fatalf("%s refusal: %v, %+v", category, err, r.Usage())
		}
	}
	fake.answer("max_tokens", `[{"type":"text","text":"{"}]`, `{"input_tokens":5,"output_tokens":16000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`)
	if _, _, err := converse(DefaultModel, nil, schema); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeded %d tokens", DefaultMaxTokens)) {
		t.Fatalf("max tokens: %v", err)
	}
	no := "the API says no"
	for _, tc := range []struct {
		status    int
		msg, want string
		kind      api.Kind
	}{
		{http.StatusBadRequest, no, "the Claude API rejected the request (400): the API says no", api.KindPrecondition},
		{http.StatusPaymentRequired, no, "the Claude API rejected the request (402): the API says no", api.KindPrecondition},
		{http.StatusNotFound, no, "the Claude API rejected the request (404): the API says no", api.KindPrecondition},
		{http.StatusRequestEntityTooLarge, no, "the Claude API rejected this request: the API says no", api.KindInternal},
		// An over-long prompt and a blocked answer are this request's own
		// failures, though 400s.
		{http.StatusBadRequest, "prompt is too long: 210000 tokens > 200000 maximum",
			"the Claude API rejected this request: prompt is too long: 210000 tokens", api.KindInternal},
		{http.StatusBadRequest, "Output blocked by content filtering policy",
			"the Claude API rejected this request: Output blocked by content filtering policy", api.KindInternal},
		{http.StatusTooManyRequests, no, "Claude API: the API says no (429)", api.KindUnavailable},
		{529, no, "Claude API: the API says no (529)", api.KindUnavailable},
		{http.StatusForbidden, no, "the Claude API rejected the key (403)", api.KindPrecondition},
	} {
		fake.status, fake.body = tc.status, `{"type":"error","error":{"type":"some_error","message":"`+tc.msg+`"}}`
		if _, _, err := converse(DefaultModel, nil, schema); api.KindOf(err) != tc.kind || err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("status %d %q: %v (kind %s)", tc.status, tc.msg, err, api.KindOf(err))
		}
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
