package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ruleTitles(t *testing.T, s *Store, agent string) []string {
	t.Helper()
	rs, err := s.Rules(t.Context(), agent, false)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i, r := range rs {
		if r.Position != i {
			t.Fatalf("rule %s at position %d, want %d", r.Title, r.Position, i)
		}
		out = append(out, r.Title)
	}
	return out
}

func TestRules(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	a, _ := s.CreateRule(ctx, "attention", "A", "a", true, nil)
	b, _ := s.CreateRule(ctx, "attention", "B", "b", true, nil)
	zero := 0
	if _, err := s.CreateRule(ctx, "attention", "C", "c", false, &zero); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRule(ctx, "other", "X", "x", true, nil); err != nil {
		t.Fatal(err)
	}
	if got := ruleTitles(t, s, "attention"); !slices.Equal(got, []string{"C", "A", "B"}) {
		t.Fatalf("order = %v", got)
	}
	two, text := 2, "a2"
	if _, err := s.UpdateRule(ctx, a.ID, RuleChange{Text: &text, Position: &two}); err != nil {
		t.Fatal(err)
	}
	if got := ruleTitles(t, s, "attention"); !slices.Equal(got, []string{"C", "B", "A"}) {
		t.Fatalf("after move = %v", got)
	}
	if _, err := s.DeleteRule(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if got := ruleTitles(t, s, "attention"); !slices.Equal(got, []string{"C", "A"}) {
		t.Fatalf("after delete = %v", got)
	}
	on, _ := s.Rules(ctx, "attention", true)
	if len(on) != 1 || on[0].Text != "a2" {
		t.Fatalf("enabled rules = %+v", on)
	}
	if _, err := s.Rule(ctx, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted rule: %v", err)
	}
}

func TestExamplesReplaceSameSubject(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	var last Example
	for _, kind := range []string{"edited", "edited", "dismissed"} {
		x, err := s.AddExample(ctx, Example{Agent: "task", Kind: kind, Subject: "c1", Detail: json.RawMessage(`{"x":1}`)})
		if err != nil {
			t.Fatal(err)
		}
		last = x
	}
	xs, _, err := s.Examples(ctx, ExampleQuery{Agent: "task"})
	if err != nil || len(xs) != 2 {
		t.Fatalf("examples = %d, %v", len(xs), err)
	}
	if n, err := s.DeleteExamples(ctx, "other", []string{last.ID}); err != nil || n != 0 {
		t.Fatalf("deleted another agent's: %d, %v", n, err)
	}
	if n, err := s.DeleteExamples(ctx, "task", []string{last.ID, "ex_gone"}); err != nil || n != 1 {
		t.Fatalf("deleted %d, %v", n, err)
	}
}

type fakeModel struct{ ready bool }

func (m fakeModel) Ready(string) (bool, string) { return m.ready, "no key" }
func (m fakeModel) Next(context.Context, Turn) (Reply, Usage, error) {
	return Reply{Text: `{"ok":true}`}, Usage{Calls: 1, InputTokens: 10, CostUSD: 0.5}, nil
}

type fakeAgent struct {
	name          string
	pending, fail atomic.Bool
	runs          atomic.Int32
	done          chan *Run
}

func (a *fakeAgent) Info() Info {
	return Info{Name: cmp.Or(a.name, "fake"), Title: "Fake", Watch: time.Minute, Instructions: "Judge.", Contract: "Judge the case."}
}
func (a *fakeAgent) Pending(context.Context, *Run) (bool, error) { return a.pending.Load(), nil }
func (a *fakeAgent) Run(ctx context.Context, r *Run) (Report, error) {
	a.runs.Add(1)
	defer func() { a.done <- r }()
	if a.fail.Load() {
		return Report{}, errors.New("overloaded")
	}
	if _, err := r.Converse(ctx, Ask{Subject: "case:x", Title: "The case", Case: map[string]string{"x": "y"}, Schema: map[string]any{"type": "object"}, Writes: WritesLocal}); err != nil {
		return Report{}, err
	}
	var out map[string]string
	if err := r.Call(ctx, "echo", map[string]string{"text": "hi"}, &out); err != nil {
		return Report{}, err
	}
	return Report{Counts: map[string]int{"judged": 1}, Summary: out["text"]}, nil
}

func TestRuntime(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	clk := clock.NewManual(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	clock.Use(clk)
	t.Cleanup(func() { clock.Use(clock.System{}) })
	ops := &api.Ops{}
	var gotCaller api.Caller
	var gotRun string
	ops.Bind(func(ctx context.Context, c api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		gotCaller, gotRun = c, api.RunOf(ctx)
		return args, nil
	}, nil)
	a := &fakeAgent{done: make(chan *Run, 16)}
	rt := NewRuntime(s, ops, Simulated(fakeModel{ready: true}), slog.New(slog.DiscardHandler), a)
	if _, err := s.CreateRule(ctx, "fake", "R", "r", true, nil); err != nil {
		t.Fatal(err)
	}

	rec, err := rt.Start(ctx, "fake", TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	r := <-a.done
	if len(r.Rules) != 1 || r.Model != DefaultModel || r.Effort != DefaultEffort || r.Instructions != "Judge." || r.Contract != "Judge the case." {
		t.Fatalf("run = %+v", r)
	}
	rt.wg.Wait()
	got, err := s.GetRun(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusOK || got.Summary != "hi" || got.Counts["judged"] != 1 || got.Usage.InputTokens != 10 || got.Usage.Calls != 1 {
		t.Fatalf("record = %+v", got)
	}
	if gotCaller.Name != "agent:fake" || !slices.Equal(gotCaller.Scopes, []string{"*"}) || gotRun != rec.ID {
		t.Fatalf("call as %+v in run %q", gotCaller, gotRun)
	}
	// A background case is a chat too, step by step.
	cs, _, err := s.Chats(ctx, ChatQuery{Run: rec.ID})
	if err != nil || len(cs) != 1 || cs[0].Agent != "fake" || cs[0].Subject != "case:x" || cs[0].Title != "The case" {
		t.Fatalf("the run's chats = %+v, %v", cs, err)
	}
	ch, _ := s.Chat(ctx, cs[0].ID)
	if kinds := stepKinds(ch); !slices.Equal(kinds, []string{StepUser, StepReply, StepText}) || ch.Steps[1].Usage.InputTokens != 10 || ch.Steps[2].Text != `{"ok":true}` {
		t.Fatalf("steps = %v", kinds)
	}

	// A watched agent runs when it reports pending work, at most once a
	// Watch.
	tick := func(after time.Duration) int32 {
		clk.Advance(after)
		rt.tick(ctx)
		rt.wg.Wait()
		return a.runs.Load()
	}
	a.pending.Store(true)
	if n := tick(0); n != 2 {
		t.Fatalf("%d runs after a tick with pending work", n)
	}
	if last, _, _ := s.LastRun(ctx, "fake"); last.Trigger != TriggerChange {
		t.Fatalf("last trigger = %q", last.Trigger)
	}
	if n := tick(time.Minute / 2); n != 2 {
		t.Fatal("ran again within its watch")
	}

	// After a failed run it waits RetryAfter before it runs on its own
	// again; a manual start does not wait.
	a.fail.Store(true)
	if n := tick(time.Minute); n != 3 {
		t.Fatalf("%d runs", n)
	}
	failed, _, _ := s.LastRun(ctx, "fake")
	if failed.Status != StatusError {
		t.Fatalf("the failed run = %+v", failed)
	}
	a.fail.Store(false)
	for clock.Since(failed.Finished) < RetryAfter-time.Minute {
		if n := tick(time.Minute); n != 3 {
			t.Fatalf("ran %s after the failure", clock.Since(failed.Finished))
		}
	}
	if n := tick(time.Minute); n != 4 {
		t.Fatal("did not run RetryAfter after the failure")
	}
	a.fail.Store(true)
	for range 2 {
		if _, err := rt.Start(ctx, "fake", TriggerManual); err != nil {
			t.Fatalf("a manual start after a failure: %v", err)
		}
		rt.wg.Wait()
	}
	if a.runs.Load() != 6 {
		t.Fatalf("%d runs", a.runs.Load())
	}

	// Without a model nothing starts, and manual starts say why.
	rt.Model = Simulated(fakeModel{})
	if _, err := rt.Start(ctx, "fake", TriggerManual); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("start without key: %v", err)
	}
}

func stepKinds(c Chat) []string {
	var out []string
	for _, s := range c.Steps {
		out = append(out, s.Kind)
	}
	return out
}

// noteTool is fakeAssistant's own tool: it writes a note on screen.
const noteTool = "screen_set_note"

// fakeAssistant is an on-request agent with one guide and one tool of its
// own.
type fakeAssistant struct{ got chan *Run }

func (fakeAssistant) Info() Info {
	return Info{Name: "assistant", Title: "Assistant", Instructions: "Be brief.", Contract: "Help.",
		Guides: []Guide{{Name: "note", Title: "Notes", About: "When it writes a note.", Default: "Short notes."}}}
}

func (d fakeAssistant) Tools(r *Run, c Case) []LocalTool {
	if d.got != nil {
		d.got <- r
	}
	return []LocalTool{{Name: noteTool, Description: "Writes a note.", Input: map[string]any{"type": "object"},
		Run: func(_ context.Context, in json.RawMessage) (any, error) {
			var n struct{ Text string }
			if err := json.Unmarshal(in, &n); err != nil || n.Text == "" {
				return nil, errors.New("the note is empty")
			}
			return n.Text + " (" + c.Text + ")", nil
		}}}
}

func TestAskAndSettings(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	d := fakeAssistant{got: make(chan *Run, 4)}
	bg := &fakeAgent{done: make(chan *Run, 1)}
	m := &toolModel{reply: func(n int, _ Turn) Reply {
		if n%2 == 1 {
			return Reply{Calls: []Call{{ID: fmt.Sprint("n", n), Name: noteTool, Input: json.RawMessage(`{"Text":"Pay rent"}`)}}}
		}
		return Reply{Text: " Here. "}
	}}
	rt := NewRuntime(s, &api.Ops{}, Simulated(m), slog.New(slog.DiscardHandler), bg, d)

	out, rec, err := rt.Ask(ctx, Request{Text: "hi", ChatID: "ch_followme1"})
	if err != nil || out.Answer != "Here." || out.Work[noteTool] != "Pay rent (hi)" || out.Chat.ID != "ch_followme1" || out.Chat.Title != "hi" || out.Chat.Subject != "new:" {
		t.Fatalf("ask = %+v, %v", out, err)
	}
	if kinds := stepKinds(out.Chat); !slices.Equal(kinds, []string{StepUser, StepReply, StepCall, StepReply, StepText}) ||
		out.Chat.Steps[0].Text != "hi" || out.Chat.Steps[2].Status != CallRan || out.Chat.Steps[2].Output != `"Pay rent (hi)"` || out.Chat.Steps[0].RunID != rec.ID {
		t.Fatalf("steps = %v: %+v", kinds, out.Chat.Steps)
	}
	if r := <-d.got; r.Instructions != "Be brief." || r.Effort != DefaultEffort || len(r.Guides) != 1 || r.Guides[0].Instructions != "Short notes." {
		t.Fatalf("defaults = %+v", r)
	}
	got, _ := s.GetRun(ctx, rec.ID)
	if got.Status != StatusOK || got.Trigger != TriggerRequest || got.Usage.Calls != 2 {
		t.Fatalf("record = %+v", got)
	}
	if first := m.turns[0]; !slices.Contains(first.System, "Help.") || !slices.Contains(first.System, "# The user's instructions for notes\n\nFollow these when you do that work.\n\nShort notes.") ||
		!slices.ContainsFunc(first.Tools, func(x Tool) bool { return x.Name == noteTool }) || !strings.Contains(first.Messages[0].Text, `"user_text":"hi"`) {
		t.Fatalf("first request = %+v", first)
	}

	// The user's instructions, guides and effort replace the defaults.
	if err := s.PutSettings(ctx, "assistant", Settings{Enabled: true, Instructions: "Be warm.", Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutGuide(ctx, "assistant", "note", "Long notes."); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.Ask(ctx, Request{Text: "again"}); err != nil {
		t.Fatal(err)
	}
	if r := <-d.got; r.Instructions != "Be warm." || r.Effort != "low" || r.Guides[0].Instructions != "Long notes." {
		t.Fatalf("custom = %+v", r)
	}

	// Each kind runs only its own way; a bad request or a paused agent
	// refuses.
	if _, err := rt.Start(ctx, "assistant", TriggerManual); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("start an on-request agent: %v", err)
	}
	if _, _, err := rt.Ask(ctx, Request{}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("an ask without text: %v", err)
	}
	if _, _, err := rt.Ask(ctx, Request{Text: "x", Current: json.RawMessage(`[1]`)}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("current that is not an object: %v", err)
	}
	if _, _, err := rt.Ask(ctx, Request{Text: "x", ChatID: "ch_nope"}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("no such chat: %v", err)
	}
	if err := s.PutSettings(ctx, "assistant", Settings{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.Ask(ctx, Request{Text: "x"}); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("ask while paused: %v", err)
	}
	if KindOf(d) != KindOnRequest || KindOf(bg) != KindBackground {
		t.Fatal("kinds")
	}
}

func TestAskRecordsChatCreationFailure(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	_, err := s.sh.Write.ExecContext(ctx, `CREATE TRIGGER fail_chat BEFORE INSERT ON chats
		BEGIN SELECT RAISE(FAIL, 'test chat creation failed'); END`)
	if err != nil {
		t.Fatal(err)
	}
	m := &toolModel{}
	rt := NewRuntime(s, &api.Ops{}, Simulated(m), slog.New(slog.DiscardHandler), fakeAssistant{})
	out, rec, err := rt.Ask(ctx, Request{Text: "hello", ChatID: "ch_followme1"})
	if err == nil || !strings.Contains(err.Error(), "test chat creation failed") {
		t.Fatalf("ask error = %v", err)
	}
	if out.Chat.ID != "" || rec.ID != "" || len(m.turns) != 0 {
		t.Fatalf("chat = %q, returned run = %q, model turns = %d", out.Chat.ID, rec.ID, len(m.turns))
	}
	runs, _, listErr := s.Runs(ctx, RunQuery{})
	if listErr != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, listErr)
	}
	r := runs[0]
	if r.Status != StatusError || r.Finished.IsZero() || r.Error != err.Error() || r.Usage.Calls != 0 {
		t.Fatalf("stored run = %+v", r)
	}
}

// A chat continues one conversation with the model: the next ask sends
// the earlier steps as they were, with what became of the held calls.
func TestAskKeepsChat(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	write := Call{ID: "w1", Name: "echo_write", Input: json.RawMessage(`{"text":"send"}`)}
	m := &toolModel{reply: func(n int, _ Turn) Reply {
		if n == 1 {
			return Reply{Calls: []Call{say("r1", "look"), write}}
		}
		return Reply{Text: "Answer " + fmt.Sprint(n)}
	}}
	rt := NewRuntime(s, echoOps(), Simulated(m), slog.New(slog.DiscardHandler), fakeAssistant{})
	out, _, err := rt.Ask(ctx, Request{Text: "Send it"})
	if err != nil || len(out.Held) != 1 || out.Held[0].ID != "w1" || out.Answer != "Answer 2" {
		t.Fatalf("first ask = %+v, %v", out, err)
	}
	c := out.Chat
	if kinds := stepKinds(c); !slices.Equal(kinds, []string{StepUser, StepReply, StepCall, StepCall, StepReply, StepText}) ||
		c.Steps[2].Status != CallRan || c.Steps[3].Status != CallPending || !c.Steps[3].Held || len(c.Held()) != 1 {
		t.Fatalf("chat = %v: %+v", kinds, c.Steps)
	}
	if _, err := s.ClaimCall(ctx, c.ID, "w1", CallRan, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCall(ctx, c.ID, "w1", CallRan, "sent"); err != nil {
		t.Fatal(err)
	}
	out, _, err = rt.Ask(ctx, Request{Text: "Thanks", ChatID: c.ID})
	if err != nil || len(out.Chat.Steps) != 9 || len(out.Chat.Held()) != 0 {
		t.Fatalf("second ask = %+v, %v", out, err)
	}
	next := m.turns[2].Messages
	if len(next) != 5 || next[1].Reply == nil || next[1].Reply.Calls[1].ID != "w1" || next[2].Results[1].Output != heldResult ||
		!strings.Contains(next[4].Text, `"user_text":"Thanks"`) || !strings.Contains(next[4].Text, `"status":"ran"`) || !strings.Contains(next[4].Text, `"output":"sent"`) {
		t.Fatalf("the second ask's conversation = %+v", next)
	}
}

// toolModel answers turn n (from 1) with reply(n, turn), and keeps the
// turns it was asked.
type toolModel struct {
	reply func(n int, t Turn) Reply
	turns []Turn
}

func (m *toolModel) Ready(string) (bool, string) { return true, "" }
func (m *toolModel) Next(_ context.Context, t Turn) (Reply, Usage, error) {
	t.Messages = slices.Clone(t.Messages)
	m.turns = append(m.turns, t)
	return m.reply(len(m.turns), t), Usage{Calls: 1, CostUSD: 0.25}, nil
}

type toolAgent struct{}

func (toolAgent) Info() Info {
	return Info{Name: "looper", Instructions: "Loop.", Contract: "Contract."}
}

type echoIn struct {
	Text string `json:"text" jsonschema:"What to say."`
}

// echoOps serves the read-only echo_say (which answers its input) and
// echo_fail, echo_write, which changes only Middlebird's records, echo_send,
// which changes an outside service, and echo_agent, which agents may not
// call.
func echoOps() *api.Ops {
	op := func(name string, effect api.Effect, noAgent bool) api.Operation {
		route := "GET /v1/echo/" + name
		if !effect.ReadOnly {
			route = "POST /v1/echo/" + name
		}
		return api.New(api.Spec{Name: name, Route: route, Title: name, Description: name + " does it.", Effect: effect, Scope: "echo:read", NoAgent: noAgent},
			func(context.Context, echoIn) (echoIn, string, error) { return echoIn{}, "", nil })
	}
	ops := &api.Ops{}
	ops.Bind(func(_ context.Context, c api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		if name == "echo_fail" {
			return nil, api.Invalid("no such text")
		}
		return args, nil
	}, []api.Operation{op("echo_say", api.Read(false), false), op("echo_fail", api.Read(false), false),
		op("echo_write", api.WriteLocal(false, true), false), op("echo_send", api.Write(false, false), false), op("echo_agent", api.Write(false, false), true)})
	return ops
}

func say(id, text string) Call {
	b, _ := json.Marshal(echoIn{Text: text})
	return Call{ID: id, Name: "echo_say", Input: b}
}

func testRun(t *testing.T, ops *api.Ops, m Responder) *Run {
	return NewRun(ops, Simulated(m), openStore(t), toolAgent{}, nil)
}

func TestConverse(t *testing.T) {
	ctx := t.Context()
	m := &toolModel{reply: func(n int, _ Turn) Reply {
		switch n {
		case 1: // a tool, an unknown one and a failing one
			return Reply{Text: "Looking.", Calls: []Call{say("c1", "hi"), {ID: "c2", Name: "nope"}, {ID: "c3", Name: "echo_fail"}}}
		case 2: // a result too long to read whole
			return Reply{Calls: []Call{say("d1", strings.Repeat("x", MaxResultChars))}}
		}
		return Reply{Text: " Done. "}
	}}
	r := testRun(t, echoOps(), m)
	got, err := r.Converse(ctx, Ask{Subject: "s", Title: "T", Case: map[string]string{"case": "x"}})
	if err != nil || got.Text != "Done." || got.Held != nil || got.Chat == "" {
		t.Fatalf("converse = %+v, %v", got, err)
	}
	if len(m.turns) != 3 || r.Usage().Calls != 3 {
		t.Fatalf("%d turns, usage %+v", len(m.turns), r.Usage())
	}
	first := m.turns[0]
	if first.Agent != "looper" || first.Model != DefaultModel || first.Effort != DefaultEffort || !slices.Equal(first.System, []string{strings.TrimSpace(base), "Loop.", "Contract."}) ||
		len(first.Messages) != 1 || !strings.Contains(first.Messages[0].Text, `"case":"x"`) || !strings.Contains(first.Messages[0].Text, `"now":"`) {
		t.Fatalf("first turn = %+v", first)
	}
	var names []string
	for _, x := range first.Tools {
		names = append(names, x.Name)
	}
	if !slices.Equal(names, []string{"echo_say", "echo_fail", "echo_write", "echo_send"}) || first.Tools[0].Description != "echo_say does it." ||
		first.Tools[0].Input["type"] != "object" || first.Tools[0].Input["properties"] == nil {
		t.Fatalf("tools = %+v", first.Tools)
	}
	results := m.turns[1].Messages[2].Results
	if m.turns[1].Messages[1].Reply.Text != "Looking." || len(results) != 3 ||
		results[0] != (Result{CallID: "c1", Output: `{"text":"hi"}`}) ||
		results[1].CallID != "c2" || !results[1].IsError ||
		results[2].CallID != "c3" || !results[2].IsError || !strings.Contains(results[2].Output, "no such text") {
		t.Fatalf("results = %+v", results)
	}
	if x := m.turns[2].Messages[4].Results[0]; x.IsError || !strings.HasSuffix(x.Output, fmt.Sprintf(" (clipped at %d characters; ask for less)", MaxResultChars)) {
		t.Errorf("the long result is not clipped: %d characters", len(x.Output))
	}

	// Every step is in the chat.
	ch, err := r.store.Chat(ctx, got.Chat)
	if err != nil {
		t.Fatal(err)
	}
	if kinds := stepKinds(ch); !slices.Equal(kinds, []string{StepUser, StepReply, StepText, StepCall, StepCall, StepCall, StepReply, StepCall, StepReply, StepText}) ||
		ch.Steps[3].Status != CallRan || ch.Steps[4].Status != CallFailed || ch.Steps[5].Status != CallFailed || ch.Title != "T" || ch.Subject != "s" {
		t.Fatalf("steps = %v: %+v", kinds, ch.Steps)
	}

	// The last allowed reply may call no tool; calling tools in it fails the
	// conversation, and the chat keeps why.
	m = &toolModel{reply: func(n int, _ Turn) Reply { return Reply{Calls: []Call{say(fmt.Sprint("c", n), "again")}} }}
	r = testRun(t, echoOps(), m)
	got, err = r.Converse(ctx, Ask{Case: map[string]string{}})
	if !errors.Is(err, ErrTurnLimit) || len(m.turns) != MaxReplies {
		t.Fatalf("turn limit: %v after %d turns", err, len(m.turns))
	}
	if ch, _ = r.store.Chat(ctx, got.Chat); ch.Steps[len(ch.Steps)-1].Kind != StepError {
		t.Fatalf("the failed chat ends with %+v", ch.Steps[len(ch.Steps)-1])
	}
	if _, err := r.Converse(ctx, Ask{Case: "not an object"}); err == nil {
		t.Fatal("a case that is not an object")
	}
}

// The write policy: on request every write waits for the user; in the
// background only Middlebird's own records change. With a schema the answer
// must be JSON.
func TestConverseWrites(t *testing.T) {
	ctx := t.Context()
	calls := []Call{say("r1", "look"), {ID: "w1", Name: "echo_write", Input: json.RawMessage(`{"text":"note"}`)}, {ID: "s1", Name: "echo_send", Input: json.RawMessage(`{"text":"send"}`)}}
	answer := `{"reply":"I will send it once you run it."}`
	ops := echoOps()
	var mu sync.Mutex
	var ran []string
	ops.Bind(func(_ context.Context, _ api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		ran = append(ran, name)
		mu.Unlock()
		return args, nil
	}, ops.Operations())
	schema := map[string]any{"type": "object"}
	for _, tc := range []struct {
		writes Writes
		ran    []string
		held   int
		w1, s1 string
		status []string
	}{
		{WritesHold, []string{"echo_say"}, 2, heldResult, heldResult, []string{CallRan, CallPending, CallPending}},
		{WritesLocal, []string{"echo_say", "echo_write"}, 0, `{"text":"note"}`, refusedResult, []string{CallRan, CallRan, CallRefused}},
	} {
		ran = nil
		m := &toolModel{reply: func(n int, _ Turn) Reply {
			if n == 1 {
				return Reply{Calls: calls}
			}
			return Reply{Text: answer}
		}}
		r := testRun(t, ops, m)
		got, err := r.Converse(ctx, Ask{Case: map[string]string{}, Schema: schema, Writes: tc.writes})
		if err != nil || got.Text != answer || len(got.Held) != tc.held {
			t.Fatalf("writes %d: converse = %+v, %v", tc.writes, got, err)
		}
		slices.Sort(ran)
		if !slices.Equal(ran, tc.ran) {
			t.Fatalf("writes %d: ran %v", tc.writes, ran)
		}
		res := m.turns[1].Messages[2].Results
		if res[1].Output != tc.w1 || !strings.Contains(res[2].Output, tc.s1) || res[2].IsError != (tc.writes == WritesLocal) {
			t.Fatalf("writes %d: results = %+v", tc.writes, res)
		}
		for _, turn := range m.turns {
			if turn.Schema == nil {
				t.Fatal("a turn without the schema")
			}
		}
		ch, _ := r.store.Chat(ctx, got.Chat)
		var status []string
		for _, s := range ch.Steps {
			if s.Kind == StepCall {
				status = append(status, s.Status)
			}
		}
		if !slices.Equal(status, tc.status) {
			t.Fatalf("writes %d: statuses %v", tc.writes, status)
		}
	}
	m := &toolModel{reply: func(int, Turn) Reply { return Reply{Text: "not json"} }}
	if _, err := testRun(t, ops, m).Converse(ctx, Ask{Case: map[string]string{}, Schema: schema}); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("an answer that is not JSON: %v", err)
	}
	if tools := toolsOf(&api.Ops{}, "any"); len(tools) != 0 {
		t.Fatalf("before the gateway binds: %+v", tools)
	}
}

func TestSystem(t *testing.T) {
	at := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	r := &Run{
		Instructions: " Be brief.\n",
		Guides:       []GuideText{{Name: "reply", Title: "Replies", Instructions: "Short.\n"}, {Name: "task", Title: "Tasks", Instructions: " "}},
		Contract:     "\nThe contract.\n",
		Rules:        []Rule{{Title: "A", Text: "a"}, {Title: "B", Text: "b\n"}},
		Corrections:  (&learner{}).Info().Corrections,
		Examples:     []Example{{Kind: "edited", Title: "T", Detail: json.RawMessage(`{"x":1}`), At: at}, {Kind: "dismissed", At: at}},
	}
	want := []string{
		strings.TrimSpace(base),
		"Be brief.",
		"# The user's instructions for replies\n\nFollow these when you do that work.\n\nShort.",
		"The contract.",
		"# The user's rules\n\nFollow these in order; a later rule refines an earlier one.\n\n## A\n\na\n\n## B\n\nb\n",
		"# The user's recent corrections\n\nWhat the user corrected in your earlier work, newest first. Handle similar cases the way the user did.\n\n" +
			"The kinds:\n- `edited`: the user changed what you wrote.\n- `dismissed`: the user dismissed it.\n\n" +
			"The corrections:\n- 2026-10-30 edited: T {\"x\":1}\n- 2026-10-30 dismissed\n",
	}
	if got := r.System(); !slices.Equal(got, want) {
		t.Fatalf("system =\n%q\nwant\n%q", got, want)
	}
	if got := (&Run{Contract: "The contract."}).System(); !slices.Equal(got, []string{strings.TrimSpace(base), "The contract."}) {
		t.Fatalf("without instructions = %q", got)
	}
}

// learner learns from the user's corrections.
type learner struct{ fakeAgent }

func (*learner) Info() Info {
	return Info{Name: "learner", Corrections: []Correction{{Kind: "edited", About: "the user changed what you wrote."}, {Kind: "dismissed", About: "the user dismissed it."}}}
}

func TestExamplesOnlyForLearners(t *testing.T) {
	ctx, s := t.Context(), openStore(t)
	d, l := &fakeAgent{name: "writer"}, &learner{}
	rt := NewRuntime(s, &api.Ops{}, Simulated(fakeModel{ready: true}), slog.New(slog.DiscardHandler), d, l)
	for _, agent := range []string{"writer", "learner"} {
		if _, err := s.AddExample(ctx, Example{Agent: agent, Kind: "edited", Subject: "c", Detail: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		a    Agent
		want int
	}{{d, 0}, {l, 1}} {
		r, err := rt.newRun(ctx, tc.a, Defaults(tc.a.Info()), "")
		if err != nil || len(r.Examples) != tc.want {
			t.Fatalf("%s: %d examples, %v", tc.a.Info().Name, len(r.Examples), err)
		}
	}
}
