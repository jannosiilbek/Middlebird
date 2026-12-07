package sim

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/clock"
)

// model is a model of a world that runs the assistant, with answers.
func model(t *testing.T, as ...Answer) *Model {
	t.Helper()
	w, err := ParseWorld([]byte("people: {ann: {name: Ann Example}}\nagents: [assistant]"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(w, clock.NewManual(w.Now))
	if err := m.Add(as...); err != nil {
		t.Fatal(err)
	}
	return m
}

func ask(m *Model, agent, in string, schema map[string]any) (string, error) {
	rep, _, err := m.Next(context.Background(), agents.Turn{Agent: agent, Messages: []agents.Message{{Text: in}}, Schema: schema})
	return rep.Text, err
}

// final is a one-request answer: the final text, with no tool call.
func final(text string) []Turn { return []Turn{{Final: text}} }

var textSchema = map[string]any{"type": "object", "required": []any{"text"}, "properties": map[string]any{"text": map[string]any{"type": "string"}}}

func TestModelMatches(t *testing.T) {
	m := model(t,
		Answer{Agent: "assistant", Turns: final(`{"text":"anyone"}`)},
		Answer{Agent: "assistant", When: map[string]any{"person.name": "Ann Example"}, Turns: final(`{"text":"ann"}`)},
		Answer{Agent: "assistant", When: map[string]any{"messages.-1.text": map[string]any{"contains": "FRIDAY"}}, Turns: final(`{"text":"friday"}`), Times: 1},
	)
	for _, tc := range []struct{ in, want string }{
		{`{"person":{"name":"Bob"}}`, `{"text":"anyone"}`},
		{`{"person":{"name":"Ann Example"}}`, `{"text":"ann"}`},
		{`{"messages":[{"text":"x"},{"text":"see you friday"}]}`, `{"text":"friday"}`},
		{`{"messages":[{"text":"see you friday"}]}`, `{"text":"anyone"}`}, // Times: 1 is used up
	} {
		if got, err := ask(m, "assistant", tc.in, textSchema); err != nil || got != tc.want {
			t.Errorf("%s: %s, %v; want %s", tc.in, got, err, tc.want)
		}
	}
}

func TestModelExtendsAndTemplates(t *testing.T) {
	m := model(t,
		Answer{Name: "base", Agent: "assistant", Template: true, Turns: []Turn{
			call("note", map[string]any{"text": "Hi {{.in.person.name}}", "items": []any{map[string]any{"kind": "reply", "urgency": 1}}}),
			{Final: "Done."},
		}},
		Answer{Extends: "base", Turns: []Turn{call("", map[string]any{"items": []any{map[string]any{"kind": "act"}, map[string]any{"urgency": 2}}})}},
	)
	text, _, err := converse(m, `{"person":{"name":"Ann"}}`)
	got := string(m.Calls()[0].Calls[0].Input)
	want := `{"items":[{"kind":"act","urgency":1},{"kind":"reply","urgency":2}],"text":"Hi Ann"}`
	if err != nil || text != "Done." || got != want {
		t.Errorf("got %s then %q, %v; want %s", got, text, err, want)
	}
	if err := m.Add(Answer{Extends: "nope", Turns: final("x")}); err == nil {
		t.Error("extending an unknown answer worked")
	}
}

func TestModelRejectsWholeBatch(t *testing.T) {
	m := model(t, Answer{Agent: "assistant", Turns: final("original")})
	body := `[
		{"agent":"assistant","turns":[{"final":"replacement"}]},
		{"extends":"missing","turns":[{"final":"unreachable"}]}
	]`
	req := httptest.NewRequest(http.MethodPost, ControlPrefix+"llm", strings.NewReader(body))
	res := httptest.NewRecorder()
	(&Sim{Model: m}).Handler(Access{}).ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "not scripted") {
		t.Fatalf("rejected batch: got %d %s", res.Code, res.Body)
	}
	if got, err := ask(m, "assistant", "{}", nil); err != nil || got != "original" {
		t.Fatalf("after rejected batch got %q, %v; want original", got, err)
	}
}

func TestModelTemplates(t *testing.T) {
	m := model(t, Answer{Agent: "assistant", Turns: final(`{{.in.conversation.name}} {{(index .in.attentions 0).id}} {{json .in.decide}}`)})
	got, err := ask(m, "assistant", `{"conversation":{"name":"Ann"},"attentions":[{"id":"at_1"}],"decide":["m1","m2"]}`, nil)
	if want := `Ann at_1 ["m1","m2"]`; err != nil || got != want {
		t.Errorf("got %s, %v; want %s", got, err, want)
	}
	if _, err := ask(m, "assistant", `{"conversation":{"name":"Ann"}}`, nil); err == nil {
		t.Error("a template over a missing key rendered")
	}
}

func TestModelViolations(t *testing.T) {
	m := model(t,
		Answer{Agent: "assistant", When: map[string]any{"bad": true}, Turns: final(`{"text":1}`)},
		Answer{Agent: "assistant", When: map[string]any{"down": true}, Error: "overloaded"},
	)
	for _, tc := range []struct {
		agent, in string
		violation bool
	}{
		{"assistant", `{"other":true}`, true}, // unscripted
		{"attention", `{}`, true},             // not a world agent
		{"assistant", `{"bad":true}`, true},   // does not fit the schema
		{"assistant", `{"down":true}`, false}, // a scripted error
	} {
		if _, err := ask(m, tc.agent, tc.in, textSchema); err == nil {
			t.Errorf("%s %s answered", tc.agent, tc.in)
		}
	}
	calls := m.Calls()
	for i, want := range []bool{true, true, true, false} {
		if calls[i].Violation != want {
			t.Errorf("call %d violation = %t, want %t (%s)", i+1, calls[i].Violation, want, calls[i].Error)
		}
	}
	if _, err := ask(m, "assistant", `{"other":true}`, nil); !errors.Is(err, ErrUnscripted) {
		t.Errorf("unscripted err = %v", err)
	}
}

func TestModelReady(t *testing.T) {
	w, _ := ParseWorld([]byte("{}"))
	if ok, _ := NewModel(w, clock.NewManual(w.Now)).Ready(""); ok {
		t.Error("a world without agents has a ready model")
	}
	m := model(t)
	for agent, want := range map[string]bool{"": true, "assistant": true, "attention": false} {
		if ok, why := m.Ready(agent); ok != want {
			t.Errorf("ready for %q = %t (%s)", agent, ok, why)
		}
	}
}

func TestMerge(t *testing.T) {
	base := map[string]any{"a": 1, "list": []any{map[string]any{"x": 1, "y": 1}}, "keep": "k"}
	over := map[string]any{"a": 2, "list": []any{map[string]any{"x": 2}, map[string]any{"y": 3}}}
	got, _ := json.Marshal(merge(base, over))
	if want := `{"a":2,"keep":"k","list":[{"x":2,"y":1},{"x":1,"y":3}]}`; string(got) != want {
		t.Errorf("merge = %s, want %s", got, want)
	}
}

func TestModelFailures(t *testing.T) {
	for kind, want := range map[string]error{"refused": agents.ErrRefused, "invalid_json": agents.ErrInvalidJSON} {
		m := model(t, Answer{Agent: "assistant", Fail: kind})
		if _, err := ask(m, "assistant", `{}`, textSchema); !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", kind, err, want)
		}
		if c := m.Calls()[0]; c.Violation {
			t.Errorf("%s: a scripted failure is a violation", kind)
		}
	}
	m := model(t, Answer{Agent: "assistant", Error: "overloaded"})
	if _, err := ask(m, "assistant", `{}`, textSchema); err == nil || !strings.Contains(err.Error(), "Claude API: overloaded") {
		t.Errorf("an error alone is not unavailable: %v", err)
	}
	if err := (&Answer{Agent: "assistant", Fail: "boom"}).check(); err == nil {
		t.Error("an unknown failure was accepted")
	}
}

func TestMatches(t *testing.T) {
	in := map[string]any{"n": 1.0, "s": "1", "flag": true, "none": nil, "list": []any{"Ann Example", "Bob"}}
	for _, tc := range []struct {
		when map[string]any
		want bool
	}{
		{map[string]any{"n": 1}, true},
		{map[string]any{"n": "1"}, false},
		{map[string]any{"s": 1}, false},
		{map[string]any{"flag": "true"}, false},
		{map[string]any{"none": "<nil>"}, false},
		{map[string]any{"none": map[string]any{"absent": true}}, true},
		{map[string]any{"missing": map[string]any{"absent": true}}, true},
		{map[string]any{"s": map[string]any{"absent": true}}, false},
		{map[string]any{"list": map[string]any{"contains": "ann example"}}, true},
	} {
		if got := Matches(in, tc.when); got != tc.want {
			t.Errorf("Matches(%v) = %t, want %t", tc.when, got, tc.want)
		}
	}
}

func TestRenderJSONAndUnused(t *testing.T) {
	m := model(t,
		Answer{Name: "ids", Agent: "assistant", Turns: final(`{{json .in.ids}} {{index .in.ids 1}}`)},
		Answer{Name: "never", Agent: "assistant", When: map[string]any{"x": 1}, Turns: final(`{"text":"no"}`)},
		Answer{Name: "twice", Agent: "assistant", When: map[string]any{"y": 1}, Turns: final(`{"text":"y"}`), Times: 2},
	)
	got, err := ask(m, "assistant", `{"ids":["a","b"]}`, nil)
	if err != nil || got != `["a","b"] b` {
		t.Errorf("rendered %s, %v", got, err)
	}
	if _, err := ask(m, "assistant", `{"y":1}`, textSchema); err != nil {
		t.Fatal(err)
	}
	if u := m.Unused(); len(u) != 2 || !strings.HasPrefix(u[0], "never ") || !strings.HasPrefix(u[1], "twice ") {
		t.Errorf("unused = %q", u)
	}
	v, err := m.render(map[string]any{"ids": `{{json .in.ids}}`}, map[string]any{"ids": []any{"a"}})
	if b, _ := json.Marshal(v); err != nil || string(b) != `{"ids":["a"]}` {
		t.Errorf("a whole {{json}} string renders %s, %v", b, err)
	}
}

func TestDemoWorld(t *testing.T) {
	w, err := LoadWorld(filepath.Join("..", "..", "e2e", "worlds", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range append(slices.Clone(ChatNetworks), "gmail:work") {
		if !slices.ContainsFunc(w.Conversations, func(c *Conversation) bool { return c.On == on }) {
			t.Errorf("the demo world has no conversation on %s", on)
		}
	}
}

// tools are what a loop offers in these tests.
var tools = []agents.Tool{
	{Name: "inbox_search", Input: map[string]any{"type": "object", "required": []any{"query"}, "additionalProperties": false,
		"properties": map[string]any{"query": map[string]any{"type": "string"}}}},
	{Name: "note", Input: map[string]any{"type": "object", "properties": map[string]any{"ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}}},
}

// converse runs a tool loop with m the way agents.Run.Converse does,
// every call answered "ok", and returns the final text and the number of
// requests.
func converse(m *Model, in string) (string, int, error) {
	t := agents.Turn{Agent: "assistant", Tools: tools, Messages: []agents.Message{{Text: in}}}
	for n := 1; n <= agents.MaxReplies; n++ {
		rep, _, err := m.Next(context.Background(), t)
		if err != nil || len(rep.Calls) == 0 {
			return rep.Text, n, err
		}
		var rs []agents.Result
		for _, c := range rep.Calls {
			rs = append(rs, agents.Result{CallID: c.ID, Output: "ok"})
		}
		t.Messages = append(t.Messages, agents.Message{Reply: &rep}, agents.Message{Results: rs})
	}
	return "", agents.MaxReplies, agents.ErrTurnLimit
}

func call(name string, input map[string]any) Turn {
	return Turn{Calls: []ToolCall{{Name: name, Input: input}}}
}

func TestModelLoop(t *testing.T) {
	m := model(t, Answer{Agent: "assistant", Times: 1, Turns: []Turn{
		call("inbox_search", map[string]any{"query": "{{.in.person.name}}"}),
		call("note", map[string]any{"ids": "{{json .in.batch}}"}),
		{Final: "Noted {{.in.person.name}}."},
	}})
	in := `{"person":{"name":"Ann Example"},"batch":["m1","m2"]}`
	text, n, err := converse(m, in)
	if err != nil || text != "Noted Ann Example." || n != 3 {
		t.Fatalf("loop = %q after %d requests, %v", text, n, err)
	}
	calls := m.Calls()
	if len(calls) != 3 || len(m.Unused()) != 0 {
		t.Fatalf("calls %+v, unused %v", calls, m.Unused())
	}
	for i, c := range calls {
		if c.Loop != 1 || c.Turn != i+1 || c.Answer != "#1" || string(c.Input) != in || (i > 0) != (len(c.Results) == 1) {
			t.Errorf("call %d = %+v", i+1, c)
		}
	}
	if string(calls[0].Calls[0].Input) != `{"query":"Ann Example"}` || string(calls[1].Calls[0].Input) != `{"ids":["m1","m2"]}` || string(calls[2].Output) != `"Noted Ann Example."` {
		t.Errorf("replies = %s, %s, %s", calls[0].Calls[0].Input, calls[1].Calls[0].Input, calls[2].Output)
	}

	// The loop used the answer's one time.
	if _, _, err := converse(m, in); !errors.Is(err, ErrUnscripted) {
		t.Errorf("a second loop: %v", err)
	}
}

func TestModelLoopStaysOnItsAnswer(t *testing.T) {
	m := model(t,
		Answer{Name: "older", Agent: "assistant", Turns: []Turn{{Final: "older"}}},
		Answer{Name: "newer", Agent: "assistant", Times: 1, Turns: []Turn{call("note", nil), {Final: "newer"}}},
	)
	// The newer answer takes the loop and keeps its turn 2, though it is
	// used up and the older one matches.
	for _, want := range []string{"newer", "older"} {
		if text, _, err := converse(m, `{}`); err != nil || text != want {
			t.Fatalf("loop = %q, %v; want %s", text, err, want)
		}
	}
	if u := m.Unused(); len(u) != 0 {
		t.Fatalf("unused = %v", u)
	}
}

func TestModelLoopCutShort(t *testing.T) {
	m := model(t, Answer{Agent: "assistant", Turns: []Turn{call("note", nil), call("note", nil), {Final: "done"}}})
	turn := agents.Turn{Agent: "assistant", Tools: tools, Messages: []agents.Message{{Text: `{}`}}}
	if rep, _, err := m.Next(context.Background(), turn); err != nil || len(rep.Calls) != 1 || rep.Calls[0].Input == nil {
		t.Fatalf("turn 1 = %+v, %v", rep, err)
	}
	if u := m.Unused(); len(u) != 1 || !strings.Contains(u[0], "the loop of request 1 stopped after turn 1 of 3") {
		t.Fatalf("unused = %v", u)
	}
}

func TestModelLoopViolations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		turns []Turn
		want  string
	}{
		{"past the last turn", []Turn{call("note", nil)}, "scripts 1 turns, and the agent asked for turn 2"},
		{"a tool not offered", []Turn{call("nope", nil), {Final: "x"}}, "calls nope, which the request does not offer"},
		{"input that does not fit", []Turn{call("inbox_search", map[string]any{"query": 1}), {Final: "x"}}, "the input of inbox_search does not fit its schema"},
	} {
		m := model(t, Answer{Agent: "assistant", Turns: tc.turns})
		_, _, err := converse(m, `{}`)
		calls := m.Calls()
		if err == nil || !strings.Contains(err.Error(), tc.want) || !calls[len(calls)-1].Violation {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// A final answer must fit the request's schema, and a loop only goes
	// on from the simulated model's own replies.
	m := model(t, Answer{Agent: "assistant", Turns: []Turn{{Final: "not JSON"}}})
	if _, err := ask(m, "assistant", `{}`, textSchema); err == nil || !strings.Contains(err.Error(), "does not fit the request's schema") {
		t.Errorf("final against a schema: %v", err)
	}
	foreign := agents.Turn{Agent: "assistant", Messages: []agents.Message{{Text: `{}`}, {Reply: &agents.Reply{Calls: []agents.Call{{ID: "elsewhere", Name: "note"}}}}, {}}}
	if _, _, err := m.Next(context.Background(), foreign); err == nil || !errors.As(err, new(violation)) {
		t.Errorf("a foreign reply: %v", err)
	}
}

func TestModelTurnsCheck(t *testing.T) {
	for _, a := range []Answer{
		{Agent: "assistant"},
		{Agent: "assistant", Turns: []Turn{{}}},
		{Agent: "assistant", Turns: []Turn{{Final: "x", Calls: []ToolCall{{Name: "note"}}}}},
		{Agent: "assistant", Turns: []Turn{{Final: "x"}, {Final: "y"}}},
		{Agent: "assistant", Turns: []Turn{{Calls: []ToolCall{{}}}}},
	} {
		if err := NewModel(&World{Agents: []string{"assistant"}}, nil).Add(a); err == nil {
			t.Errorf("%+v was scripted", a)
		}
	}
}

func TestMergeTurns(t *testing.T) {
	base := []Turn{
		{Calls: []ToolCall{{Name: "create", Input: map[string]any{"kind": "reply", "title": "base"}}}},
		{Final: "done"},
	}
	got := mergeTurns(base, []Turn{{Calls: []ToolCall{{Input: map[string]any{"title": "over"}}, {Name: "note"}}}})
	b, _ := json.Marshal(got)
	if want := `[{"calls":[{"name":"create","input":{"kind":"reply","title":"over"}},{"name":"note","input":{"kind":"reply","title":"base"}}]},{"final":"done"}]`; string(b) != want {
		t.Errorf("merged =\n%s\nwant\n%s", b, want)
	}
	if got := mergeTurns(base, []Turn{{Final: "nothing to do"}}); len(got) != 1 || got[0].Final != "nothing to do" {
		t.Errorf("a final over calls = %+v", got)
	}
	if got := mergeTurns(base, nil); len(got) != 2 {
		t.Errorf("nothing over = %+v", got)
	}
}
