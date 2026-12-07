package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// Conversation bounds (see Run.Converse).
const (
	// MaxReplies is how many replies the model gives in one conversation;
	// the last one may call no tool.
	MaxReplies = 40
	// MaxResultChars clips one tool result.
	MaxResultChars = 40000
)

// ErrTurnLimit is the model still calling tools in its last allowed reply.
var ErrTurnLimit = fmt.Errorf("the model was still calling tools in its last allowed reply (%d)", MaxReplies)

// Writes is what happens to a call of a tool that changes something.
type Writes int

const (
	// WritesHold holds every such call for the user: it does not run, the
	// model is told the user is asked first, and Converse returns it in
	// Answer.Held for the user to run or skip. The assistant works so.
	WritesHold Writes = iota
	// WritesLocal runs the calls that change only Middlebird's own records and
	// refuses the others: nothing outside Middlebird changes unattended.
	// Background agents work so.
	WritesLocal
)

// LocalTool is a tool of the agent's own, beside Middlebird's operations: it
// runs in the conversation (under every write policy), changes nothing
// outside it, and its result is the agent's work (Answer.Work), such as a
// reply draft for the screen.
type LocalTool struct {
	Name, Description string
	// Input is its input JSON Schema.
	Input map[string]any
	// Run checks input and returns the work, which the model reads back
	// as JSON; an error comes back to the model.
	Run func(ctx context.Context, input json.RawMessage) (any, error)
}

// Ask is one conversation for Run.Converse.
type Ask struct {
	// Chat is the chat the conversation continues; "" starts one about
	// Subject, titled Title.
	Chat           string
	Subject, Title string
	// Text is the user's own words, as the chat shows them; "" for a case
	// the agent's code made.
	Text string
	// Case is what the model works on: a JSON object, to which the harness
	// adds now (the user's local time).
	Case any
	// Schema, when set, is the JSON Schema the answer must match.
	Schema map[string]any
	// Writes is the write policy.
	Writes Writes
	// Local are the agent's own tools for this conversation.
	Local []LocalTool
}

// Answer is what the model answered in Converse.
type Answer struct {
	// Chat is the chat the conversation is kept in.
	Chat string
	// Text is the answer; JSON matching the schema when the ask had one.
	Text string
	// Held are the calls held for the user (see WritesHold), in order.
	Held []Call
	// Work is the latest result of each local tool the model called, by
	// the tool's name.
	Work map[string]any
}

// What the model reads for a call it may not make.
const (
	heldResult = "Not run yet: the user is asked to run or skip this call (it is shown to them in the chat). " +
		"Say in your reply what it will do; never say it ran."
	refusedResult = "Not run: in the background only Middlebird's own records change; nothing that sends, saves or changes something outside Middlebird runs unattended. " +
		"Say in your answer what the user should do instead."
)

// Converse has the model work on a's case with every tool until it
// answers in text, and returns that answer. The loop is the SDK's tool
// runner; each tool call runs through Call, so it is scope-checked and
// audited under the run. A call the write policy does not let run, or
// whose operation fails, comes back to the model as its result; the calls
// of one reply run at once (those that change something one at a time).
// The model's last allowed reply may call no tool. Every step is recorded
// in the chat as it happens, a failure too.
func (r *Run) Converse(ctx context.Context, a Ask) (Answer, error) {
	first, err := r.caseText(a.Case)
	if err != nil {
		return Answer{}, err
	}
	chat := a.Chat
	if chat == "" {
		ch, err := r.store.StartChat(ctx, "", r.Agent, a.Subject, a.Title)
		if err != nil {
			return Answer{}, err
		}
		chat = ch.ID
	}
	history, err := r.store.History(ctx, chat)
	if err != nil {
		return Answer{}, err
	}
	rec := &recorder{store: r.store, chat: chat, run: r.ID, open: map[string]bool{}}
	if err := rec.user(ctx, a.Text, first); err != nil {
		return Answer{}, err
	}
	ans, err := r.converse(ctx, a, rec, append(history, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(first))))
	if err != nil {
		rec.fail(context.WithoutCancel(ctx), err)
		return Answer{Chat: chat}, err
	}
	ans.Chat = chat
	return ans, nil
}

func (r *Run) converse(ctx context.Context, a Ask, rec *recorder, msgs []anthropic.BetaMessageParam) (Answer, error) {
	client, err := r.model.Client(r.Agent)
	if err != nil {
		return Answer{}, err
	}
	ts := &toolset{run: r, writes: a.Writes, work: map[string]any{}}
	tools := slices.Clone(r.tools)
	for _, l := range a.Local {
		tools = append(tools, Tool{Name: l.Name, Description: l.Description, Input: l.Input, ReadOnly: true, Local: true})
	}
	params := request(r.Model, r.Effort, r.System(), tools, a.Schema, msgs)
	runner := client.Beta.Messages.NewToolRunner(ts.beta(tools, a.Local), anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: params, MaxIterations: MaxReplies, DisableThread: true,
	})
	// The runner offers its tools plainly; the request's own list keeps
	// tool search and deferred loading.
	runner.Params.Tools = params.Tools
	for {
		if runner.IterationCount() == MaxReplies-1 {
			runner.Params.ToolChoice = anthropic.BetaToolChoiceUnionParam{OfNone: &anthropic.BetaToolChoiceNoneParam{}}
		}
		msg, err := runner.NextMessage(ctx)
		if rerr := rec.results(ctx, runner.Messages()); rerr != nil && err == nil {
			err = rerr
		}
		if err != nil {
			return Answer{}, modelError(err)
		}
		if msg == nil {
			break
		}
		r.addUsage(usageOf(msg))
		if err := rec.reply(ctx, msg); err != nil {
			return Answer{}, err
		}
		switch msg.StopReason {
		case anthropic.BetaStopReasonRefusal:
			return Answer{}, ErrRefused
		case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
			return Answer{}, ErrTooLong(params.MaxTokens)
		}
	}
	last := runner.LastMessage()
	if last == nil {
		return Answer{}, errors.New("the model gave no reply")
	}
	if len(callsOf(last)) > 0 {
		return Answer{}, ErrTurnLimit
	}
	text := strings.TrimSpace(textOf(last))
	if a.Schema != nil && !json.Valid([]byte(text)) {
		return Answer{}, ErrInvalidJSON
	}
	return Answer{Text: text, Held: ts.heldCalls(runner.Messages()), Work: ts.work}, nil
}

// caseText is case as the model's first message: the case's JSON object
// with now, the user's local time, added.
func (r *Run) caseText(c any) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return "", fmt.Errorf("a case is a JSON object: %w", err)
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	now, _ := json.Marshal(LocalNow(r.Started))
	fields["now"] = now
	b, err = json.Marshal(fields)
	return string(b), err
}

// toolset runs a conversation's tools as its write policy lets them: the
// runner calls them, those of one reply at once.
type toolset struct {
	run    *Run
	writes Writes
	// writing makes the calls that change something run one at a time.
	writing sync.Mutex

	mu   sync.Mutex
	work map[string]any
}

// beta are tools as the runner runs them: each operation, and each local
// tool.
func (ts *toolset) beta(tools []Tool, local []LocalTool) []anthropic.BetaTool {
	out := make([]anthropic.BetaTool, 0, len(tools))
	for _, t := range tools {
		bt := betaTool{Tool: t, run: func(ctx context.Context, in json.RawMessage) (string, error) { return ts.op(ctx, t, in) }}
		if i := slices.IndexFunc(local, func(l LocalTool) bool { return l.Name == t.Name }); i >= 0 {
			l := local[i]
			bt.run = func(ctx context.Context, in json.RawMessage) (string, error) { return ts.local(ctx, l, in) }
		}
		out = append(out, bt)
	}
	return out
}

// op runs one operation call as the write policy lets it.
func (ts *toolset) op(ctx context.Context, t Tool, in json.RawMessage) (string, error) {
	switch {
	case t.ReadOnly:
	case ts.writes == WritesHold:
		return heldResult, nil
	case !t.Local:
		return "", errors.New(refusedResult) //nolint:staticcheck // the model reads it as the call's result, sentences and all
	default:
		ts.writing.Lock()
		defer ts.writing.Unlock()
	}
	if len(in) == 0 || string(in) == "null" {
		in = json.RawMessage(`{}`)
	}
	var out json.RawMessage
	if err := ts.run.Call(ctx, t.Name, in, &out); err != nil {
		return "", err
	}
	return clip(string(out)), nil
}

// local runs a local tool and keeps its work.
func (ts *toolset) local(ctx context.Context, l LocalTool, in json.RawMessage) (string, error) {
	v, err := l.Run(ctx, in)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	ts.mu.Lock()
	ts.work[l.Name] = v
	ts.mu.Unlock()
	return clip(string(b)), nil
}

// heldCalls are the calls held for the user in the conversation msgs, in
// order: those whose result says so.
func (ts *toolset) heldCalls(msgs []anthropic.BetaMessageParam) []Call {
	results := resultsOf(msgs)
	var out []Call
	for _, m := range msgs {
		if m.OfAssistant == nil {
			continue
		}
		for _, b := range m.OfAssistant.Content {
			if u := b.OfToolUse; u != nil {
				if res, ok := results[u.ID]; ok && res.Output == heldResult {
					in, _ := json.Marshal(u.Input)
					out = append(out, Call{ID: u.ID, Name: u.Name, Input: in})
				}
			}
		}
	}
	return out
}

// clip clips a tool result to MaxResultChars, saying so.
func clip(s string) string {
	text := connector.Clip(s, MaxResultChars)
	if utf8.RuneCountInString(text) < utf8.RuneCountInString(s) {
		text += fmt.Sprintf(" (clipped at %d characters; ask for less)", MaxResultChars)
	}
	return text
}

// betaTool is a tool as the SDK's runner runs it.
type betaTool struct {
	Tool
	run func(ctx context.Context, in json.RawMessage) (string, error)
}

func (t betaTool) Name() string        { return t.Tool.Name }
func (t betaTool) Description() string { return t.Tool.Description }
func (t betaTool) InputSchema() anthropic.BetaToolInputSchemaParam {
	return inputSchema(t.Input)
}

func (t betaTool) Execute(ctx context.Context, in json.RawMessage) ([]anthropic.BetaToolResultBlockParamContentUnion, error) {
	out, err := t.run(ctx, in)
	if err != nil {
		return nil, err
	}
	return []anthropic.BetaToolResultBlockParamContentUnion{{OfText: &anthropic.BetaTextBlockParam{Text: out}}}, nil
}

// callsOf are the client tool calls of reply m that a result answers:
// those after its last fallback block (the earlier ones belong to an
// attempt that declined).
func callsOf(m *anthropic.BetaMessage) []anthropic.BetaToolUseBlock {
	if m.StopReason != anthropic.BetaStopReasonToolUse {
		return nil
	}
	var out []anthropic.BetaToolUseBlock
	for _, b := range m.Content[seam(m)+1:] {
		if b.Type == "tool_use" {
			out = append(out, b.AsToolUse())
		}
	}
	return out
}

// seam is the index of m's last fallback block, or -1.
func seam(m *anthropic.BetaMessage) int {
	at := -1
	for i, b := range m.Content {
		if b.Type == "fallback" {
			at = i
		}
	}
	return at
}

// textOf is the text of reply m after its last fallback block.
func textOf(m *anthropic.BetaMessage) string {
	var b strings.Builder
	for _, x := range m.Content[seam(m)+1:] {
		if x.Type == "text" {
			b.WriteString(x.Text)
		}
	}
	return b.String()
}

// resultsOf are the tool results in msgs, by call ID.
func resultsOf(msgs []anthropic.BetaMessageParam) map[string]Result {
	out := map[string]Result{}
	for _, m := range msgs {
		if m.OfUser == nil {
			continue
		}
		for _, b := range m.OfUser.Content {
			if tr := b.OfToolResult; tr != nil {
				var text strings.Builder
				for _, c := range tr.Content {
					if c.OfText != nil {
						text.WriteString(c.OfText.Text)
					}
				}
				out[tr.ToolUseID] = Result{CallID: tr.ToolUseID, Output: text.String(), IsError: tr.IsError.Value}
			}
		}
	}
	return out
}

// modelError is a failed step of the loop as one of the model errors: a
// simulated model's own error, or a failed API call (see callError).
func modelError(err error) error {
	var s simulationError
	if errors.As(err, &s) {
		return s.err
	}
	return callError(err)
}
