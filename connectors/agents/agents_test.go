package agents

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/reply"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

type stubAgent struct{}

func (stubAgent) Info() agents.Info {
	return agents.Info{Name: "stub", Title: "Stub", Watch: time.Minute, Model: agents.DefaultModel}
}
func (stubAgent) Pending(context.Context, *agents.Run) (bool, error) { return false, nil }
func (stubAgent) Run(context.Context, *agents.Run) (agents.Report, error) {
	return agents.Report{}, nil
}

func TestRulesAndAgents(t *testing.T) {
	ctx := t.Context()
	c := New(stubAgent{})
	env := connector.Env{DataDir: connector.DataDir(t.TempDir(), ID), Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler), Ops: &api.Ops{}}
	if err := c.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(ctx) }()

	ag, _, err := c.listAgents(ctx, ListAgentsInput{})
	if err != nil || len(ag.Agents) != 1 || ag.Agents[0].Ready || ag.Agents[0].WatchSeconds != 60 || !ag.Agents[0].Enabled {
		t.Fatalf("agents = %+v, %v", ag, err)
	}
	if h := c.Health(ctx); h.Status != connector.StatusDegraded {
		t.Fatalf("health = %+v", h)
	}
	if _, _, err := c.startRun(ctx, AgentRef{Agent: "stub"}); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("start without key: %v", err)
	}

	add := func(title string) RuleInfo {
		t.Helper()
		out, _, err := c.createRule(ctx, CreateRuleInput{AgentRef: AgentRef{Agent: "stub"}, Title: title, Text: " text "})
		if err != nil {
			t.Fatal(err)
		}
		return out.Rule
	}
	a, b := add("A"), add("B")
	if a.Text != "text" || b.Position != 1 {
		t.Fatalf("rules %+v %+v", a, b)
	}
	zero := 0
	if _, _, err := c.updateRule(ctx, UpdateRuleInput{RuleRef: RuleRef{AgentRef: AgentRef{Agent: "stub"}, RuleID: b.ID}, Position: &zero}); err != nil {
		t.Fatal(err)
	}
	rs, _, _ := c.listRules(ctx, ListRulesInput{AgentRef: AgentRef{Agent: "stub"}})
	if len(rs.Rules) != 2 || rs.Rules[0].ID != b.ID {
		t.Fatalf("order = %+v", rs.Rules)
	}
	empty := " "
	if _, _, err := c.updateRule(ctx, UpdateRuleInput{RuleRef: RuleRef{AgentRef: AgentRef{Agent: "stub"}, RuleID: a.ID}, Text: &empty}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("empty text: %v", err)
	}
	if _, _, err := c.deleteRule(ctx, RuleRef{AgentRef: AgentRef{Agent: "other"}, RuleID: a.ID}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("delete under another agent: %v", err)
	}
	off, model := false, "gpt-5"
	if _, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "stub"}, Model: &model}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("not a Claude model: %v", err)
	}
	out, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "stub"}, Enabled: &off})
	if err != nil || out.Agent.Enabled || out.Agent.Rules != 2 {
		t.Fatalf("paused = %+v, %v", out.Agent, err)
	}
}

type stubAssistant struct{}

func (stubAssistant) Info() agents.Info {
	return agents.Info{Name: "writer", Title: "Writer", Model: agents.DefaultModel, Instructions: "Be brief.",
		Guides:      []agents.Guide{{Name: "reply", Title: "Replies", About: "Replies.", Default: "Short."}},
		Corrections: []agents.Correction{{Kind: "edited", About: "the user changed what you wrote."}}}
}
func (stubAssistant) Tools(*agents.Run, agents.Case) []agents.LocalTool {
	return []agents.LocalTool{{Name: reply.ToolName, Input: map[string]any{"type": "object"}, Run: func(_ context.Context, in json.RawMessage) (any, error) {
		var d reply.Draft
		err := json.Unmarshal(in, &d)
		return d, err
	}}}
}

func TestInstructionsAndKinds(t *testing.T) {
	ctx := t.Context()
	c := New(stubAgent{}, stubAssistant{})
	env := connector.Env{DataDir: connector.DataDir(t.TempDir(), ID), Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler), Ops: &api.Ops{}}
	if err := c.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(ctx) }()

	ag, _, _ := c.listAgents(ctx, ListAgentsInput{})
	if w := ag.Agents[1]; w.Kind != agents.KindOnRequest || w.Instructions != "Be brief." || w.Custom || w.WatchSeconds != 0 || ag.Agents[0].Kind != agents.KindBackground {
		t.Fatalf("agents = %+v", ag.Agents)
	}
	update := func(name, text string) (AgentInfo, error) {
		out, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: name}, Instructions: &text})
		return out.Agent, err
	}
	if w, err := update("writer", " Be warm. "); err != nil || w.Instructions != "Be warm." || !w.Custom {
		t.Fatalf("custom = %+v, %v", w, err)
	}
	for _, reset := range []string{"", "Be brief."} {
		if w, err := update("writer", reset); err != nil || w.Instructions != "Be brief." || w.Custom {
			t.Fatalf("reset with %q = %+v, %v", reset, w, err)
		}
	}
	if _, err := update("stub", "x"); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("instructions for an agent without: %v", err)
	}
	if _, _, err := c.ask(ctx, AskInput{Text: "hi", ConversationID: "c"}); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("ask without key: %v", err)
	}
	// A guide's instructions are the user's own until they match the
	// default again; an unknown guide or one without instructions is refused.
	guide := func(name, text string) (AgentInfo, error) {
		out, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "writer"}, Guide: name, Instructions: &text})
		return out.Agent, err
	}
	if w, err := guide("reply", " Sign as J. "); err != nil || len(w.Guides) != 1 || w.Guides[0].Instructions != "Sign as J." || !w.Guides[0].Custom || w.Instructions != "Be brief." {
		t.Fatalf("guide = %+v, %v", w, err)
	}
	if w, err := guide("reply", "Short."); err != nil || w.Guides[0].Instructions != "Short." || w.Guides[0].Custom {
		t.Fatalf("guide reset = %+v, %v", w, err)
	}
	if _, err := guide("nope", "x"); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("an unknown guide: %v", err)
	}
	if _, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "writer"}, Guide: "reply"}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("a guide without instructions: %v", err)
	}
	// Effort is one of the API's levels; "" resets it.
	for effort, want := range map[string]string{"max": "max", "": agents.DefaultEffort} {
		out, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "writer"}, Effort: &effort})
		if err != nil || out.Agent.Effort != want {
			t.Fatalf("effort %q = %+v, %v", effort, out.Agent, err)
		}
	}
	if bad := "huge"; func() bool {
		_, _, err := c.updateAgent(ctx, UpdateAgentInput{AgentRef: AgentRef{Agent: "writer"}, Effort: &bad})
		return api.KindOf(err) != api.KindInvalid
	}() {
		t.Fatal("an effort the API has not")
	}

	// Clients record corrections of the kinds the agent lists; one per
	// kind and subject.
	all, _, err := c.listAgents(ctx, ListAgentsInput{})
	if i := slices.IndexFunc(all.Agents, func(a AgentInfo) bool { return a.Name == "writer" }); err != nil || i < 0 ||
		len(all.Agents[i].Corrections) != 1 || all.Agents[i].Corrections[0].Kind != "edited" {
		t.Fatalf("agents = %+v, %v", all.Agents, err)
	}
	add := func(title, detail string) (ExampleInfo, error) {
		out, _, err := c.createExample(ctx, CreateExampleInput{AgentRef: AgentRef{Agent: "writer"}, Kind: "edited", Subject: "c", Title: title, Detail: json.RawMessage(detail)})
		return out.Example, err
	}
	if _, _, err := c.createExample(ctx, CreateExampleInput{AgentRef: AgentRef{Agent: "writer"}, Kind: "liked", Title: "T"}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("a kind the agent does not list: %v", err)
	}
	if _, err := add("First", `{"saved":1}`); err != nil {
		t.Fatal(err)
	}
	if x, err := add("Second", `{"saved":2}`); err != nil || x.Kind != "edited" || x.ID == "" {
		t.Fatalf("example = %+v, %v", x, err)
	}
	if _, err := add("Bad", `{`); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("bad detail: %v", err)
	}
	xs, _, _ := c.listExamples(ctx, ListExamplesInput{AgentRef: AgentRef{Agent: "writer"}})
	if len(xs.Examples) != 1 || xs.Examples[0].Title != "Second" {
		t.Fatalf("examples = %+v", xs.Examples)
	}
}

// script replies as scripted, turn by turn.
type script struct {
	replies []agents.Reply
	n       int
}

func (m *script) Ready(string) (bool, string) { return true, "" }
func (m *script) Next(context.Context, agents.Turn) (agents.Reply, agents.Usage, error) {
	m.n++
	return m.replies[m.n-1], agents.Usage{Calls: 1, InputTokens: 100}, nil
}

// An ask answers with the work for the screen and the chat step by step;
// its held calls run or are skipped once, as the caller.
func TestAskAndChats(t *testing.T) {
	ctx := t.Context()
	m := &script{replies: []agents.Reply{
		{Text: "Writing.", Calls: []agents.Call{
			{ID: "c1", Name: reply.ToolName, Input: json.RawMessage(`{"text":"Tere!"}`)},
			{ID: "w1", Name: "echo_send", Input: json.RawMessage(`{"text":"sent?"}`)}}},
		{Text: "Wrote it; send it when you like."},
	}}
	ops := &api.Ops{}
	var ran []string
	send := api.New(api.Spec{Name: "echo_send", Route: "POST /v1/echo/send", Title: "Send", Description: "Sends.", Effect: api.Write(false, false), Scope: "echo:write"},
		func(context.Context, struct{}) (struct{}, string, error) { return struct{}{}, "", nil })
	c := New(stubAgent{}, stubAssistant{}).UseModel(agents.Simulated(m))
	env := connector.Env{DataDir: connector.DataDir(t.TempDir(), ID), Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler), Ops: ops}
	ops.Bind(func(_ context.Context, caller api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		ran = append(ran, caller.Name+" "+name+" "+string(args))
		return json.RawMessage(`{"ok":true}`), nil
	}, []api.Operation{send})
	if err := c.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(ctx) }()

	out, _, err := c.ask(ctx, AskInput{Text: "Answer Avery", ChatID: "ch_client_1234"})
	if err != nil || out.Answer != "Wrote it; send it when you like." || out.Draft == nil || out.Draft.Text != "Tere!" || out.Task != nil || out.Chat.ID != "ch_client_1234" || out.Run.Status != agents.StatusOK {
		t.Fatalf("ask = %+v, %v", out, err)
	}
	var kinds []string
	for _, s := range out.Chat.Steps {
		kinds = append(kinds, s.Kind)
	}
	if strings.Join(kinds, " ") != "user reply text call call reply text" || !out.Chat.Steps[4].Held || out.Chat.Steps[4].Status != agents.CallPending || len(ran) != 0 {
		t.Fatalf("steps = %v %+v, ran %v", kinds, out.Chat.Steps, ran)
	}

	list, _, err := c.listChats(ctx, ListChatsInput{AgentRef: AgentRef{Agent: "writer"}})
	if err != nil || len(list.Chats) != 1 || list.Chats[0].Asks != 1 || list.Chats[0].Calls != 2 || list.Chats[0].Pending != 1 || list.Chats[0].Title != "Answer Avery" {
		t.Fatalf("chats = %+v, %v", list, err)
	}
	if _, _, err := c.listChats(ctx, ListChatsInput{AgentRef: AgentRef{Agent: "writer"}, TaskID: "t", EventID: "e"}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("two subjects: %v", err)
	}
	run, _, err := c.getRun(ctx, GetRunInput{AgentRef: AgentRef{Agent: "writer"}, RunID: out.Run.ID})
	if err != nil || len(run.Chats) != 1 || run.Chats[0].ID != "ch_client_1234" {
		t.Fatalf("run = %+v, %v", run, err)
	}

	// The held call runs once, as the caller, with the user's edit.
	who := api.WithCaller(ctx, api.Caller{Name: "test-client", Scopes: []string{"*"}})
	ans, _, err := c.answerCall(who, AnswerCallInput{ChatRef: ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_client_1234"}, CallID: "w1", Run: true, Input: json.RawMessage(`{"text":"sent!"}`)})
	if err != nil || ans.Call.Status != agents.CallRan || ans.Call.Outcome != `{"ok":true}` || len(ran) != 1 || ran[0] != `test-client echo_send {"text":"sent!"}` {
		t.Fatalf("answer = %+v, %v, ran %v", ans, err, ran)
	}
	if _, _, err := c.answerCall(who, AnswerCallInput{ChatRef: ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_client_1234"}, CallID: "w1"}); api.KindOf(err) != api.KindConflict {
		t.Fatalf("answer again: %v", err)
	}
	if _, _, err := c.answerCall(who, AnswerCallInput{ChatRef: ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_client_1234"}, CallID: "c1"}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("answer a call that was not held: %v", err)
	}
	if _, _, err := c.getChat(ctx, ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_nope_nope"}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("no chat: %v", err)
	}
	if del, _, err := c.deleteChat(ctx, ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_client_1234"}); err != nil || !del.Deleted {
		t.Fatalf("delete = %+v, %v", del, err)
	}
	if del, _, err := c.deleteChat(ctx, ChatRef{AgentRef: AgentRef{Agent: "writer"}, ChatID: "ch_client_1234"}); err != nil || del.Deleted {
		t.Fatalf("delete again = %+v, %v", del, err)
	}
}
