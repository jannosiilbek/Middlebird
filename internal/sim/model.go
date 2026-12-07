package sim

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/assistant"
	"github.com/jannosiilbek/Middlebird/internal/attention"
	"github.com/jannosiilbek/Middlebird/internal/clock"
)

// AgentNames are Middlebird's agents.
var AgentNames = []string{attention.Name, assistant.Name}

// Answer is a scripted model answer: for a request by Agent whose case
// (the conversation's first message, as JSON) matches every When path, the
// model gives the replies of Turns: one tool loop.
//
// A When key is a dotted path into the case, with list indexes (-1 is the
// last item): conversation.name, messages.-1.text. Its value matches by
// equality, {contains: text} by case-insensitive substring, and
// {absent: true} when the path is missing or null.
//
// String values in Answer are templates (text/template) over the case,
// such as {{.in.conversation.name}} or {{(index .in.attentions 0).id}},
// with json: a string that is only {{json …}} is that JSON value, such as
// a list: '{{json .in.decide}}'.
//
// Extends names another answer whose Turns this one's are laid over (see
// mergeTurns), and whose Agent and When it inherits unless it sets its
// own.
type Answer struct {
	Name    string         `yaml:"name" json:"name,omitempty"`
	Extends string         `yaml:"extends" json:"extends,omitempty"`
	Agent   string         `yaml:"agent" json:"agent,omitempty"`
	When    map[string]any `yaml:"when" json:"when,omitempty"`
	// Turns script the tool loop: the model's replies in order, the last
	// one final (on a request with a schema, JSON that fits it). The
	// loop's first request picks the answer; its later requests stay on
	// it, whatever else matches them.
	Turns []Turn `yaml:"turns,omitempty" json:"turns,omitempty"`
	// Fail fails the request instead of answering, the way the Claude API
	// fails one (see Failures): unavailable (with Error as the API's
	// message), key_rejected, refused, too_long or invalid_json.
	Fail string `yaml:"fail" json:"fail,omitempty"`
	// Error is the message of an unavailable failure; it alone means
	// Fail unavailable.
	Error string `yaml:"error" json:"error,omitempty"`
	// Times is how many requests it answers, or loops for Turns; 0 is any
	// number. A strict test fails when it answered fewer, or when a loop
	// stopped before its last turn (see Model.Unused).
	Times int `yaml:"times" json:"times,omitempty"`
	// Template marks an answer that only others extend; it answers no call.
	Template bool `yaml:"template" json:"template,omitempty"`
}

// Turn is one reply of a scripted tool loop: tool calls, or the final
// text that ends the loop. Strings in a call's input and the final text
// are templates over the case (see Answer).
type Turn struct {
	// Calls are the tools the model calls: tools the request offers, with
	// input that fits their schema.
	Calls []ToolCall `yaml:"calls" json:"calls,omitempty"`
	// Final is the model's answer; on a request with a schema, JSON that
	// fits it.
	Final string `yaml:"final" json:"final,omitempty"`
}

// ToolCall is a scripted call of tool Name with Input.
type ToolCall struct {
	Name  string         `yaml:"name" json:"name,omitempty"`
	Input map[string]any `yaml:"input" json:"input,omitempty"`
}

// Failures are the ways a scripted answer fails a request, as the Claude
// API fails one (see agents.ErrUnavailable and the rest).
var Failures = map[string]func(a Answer, t agents.Turn) error{
	"unavailable": func(a Answer, _ agents.Turn) error {
		return agents.ErrUnavailable(errors.New(cmp.Or(a.Error, "overloaded")))
	},
	"key_rejected": func(Answer, agents.Turn) error { return agents.ErrKeyRejected(401) },
	"refused":      func(Answer, agents.Turn) error { return agents.ErrRefused },
	"too_long": func(_ Answer, t agents.Turn) error {
		return agents.ErrTooLong(cmp.Or(t.MaxTokens, agents.DefaultMaxTokens))
	},
	"invalid_json": func(Answer, agents.Turn) error { return agents.ErrInvalidJSON },
}

func (a *Answer) check() error {
	if a.Agent != "" && !slices.Contains(AgentNames, a.Agent) {
		return fmt.Errorf("agent %q is not one of %s", a.Agent, strings.Join(AgentNames, ", "))
	}
	if a.Agent == "" && a.Extends == "" {
		return errors.New("name the agent it answers (agent) or the answer it extends (extends)")
	}
	if a.Error != "" && a.Fail == "" {
		a.Fail = "unavailable"
	}
	if _, ok := Failures[a.Fail]; a.Fail != "" && !ok {
		return fmt.Errorf("fail %q is not one of %s", a.Fail, strings.Join(slices.Sorted(maps.Keys(Failures)), ", "))
	}
	if len(a.Turns) == 0 && a.Fail == "" && a.Extends == "" && !a.Template {
		return errors.New("give turns or a failure")
	}
	for i, t := range a.Turns {
		if (len(t.Calls) == 0) == (t.Final == "") {
			return fmt.Errorf("turn %d: give calls or final, not both", i+1)
		}
		if t.Final != "" && i < len(a.Turns)-1 {
			return fmt.Errorf("turn %d: only the last turn is final", i+1)
		}
	}
	return nil
}

// checkCalls checks that every scripted call names its tool, once the
// answer has what it extends.
func (a *Answer) checkCalls() error {
	for i, t := range a.Turns {
		for _, c := range t.Calls {
			if c.Name == "" {
				return fmt.Errorf("turn %d: a call names no tool (name)", i+1)
			}
		}
	}
	return nil
}

// Call is a request to the model that the simulation answered, or could
// not: what the agent sent (its instructions, its case, the tool results
// of a loop's earlier turn) and what it got.
type Call struct {
	Seq   int       `json:"seq"`
	At    time.Time `json:"at"`
	Agent string    `json:"agent"`
	Model string    `json:"model,omitempty"`
	// System is the instructions, block by block.
	System []string `json:"system,omitempty"`
	// Input is the case (JSON, or a JSON string when it is not).
	Input json.RawMessage `json:"input"`
	// Loop is the Seq of the request that started the conversation, and
	// Turn the place of this reply in it, from 1.
	Loop int `json:"loop"`
	Turn int `json:"turn"`
	// Results are the tool results the model read before this reply.
	Results []agents.Result `json:"results,omitempty"`
	// Answer is the fixture that answered, by name or index; empty when
	// none matched.
	Answer string `json:"answer,omitempty"`
	// Output is the reply's text, as JSON (a string when it is not), and
	// Calls its tool calls.
	Output json.RawMessage `json:"output,omitempty"`
	Calls  []agents.Call   `json:"calls,omitempty"`
	Error  string          `json:"error,omitempty"`
	// Violation marks a request the script does not cover (see Model),
	// which fails a strict test; a scripted error is not one.
	Violation bool `json:"violation,omitempty"`
}

// Model is the simulated model (agents.Model): strict, it answers a
// request only from a scripted Answer, and a request no answer matches
// fails and is recorded as a violation, as is an answer that does not fit
// the request: its schema, its tools and their input schemas, or a loop
// asking for a turn past the answer's last. It is ready only for the
// world's agents (World.Agents), so a world that scripts none never runs
// a background agent.
type Model struct {
	world *World
	clock clock.Clock

	mu      sync.Mutex
	answers []*scripted
	calls   []Call
}

type scripted struct {
	Answer
	label string
	used  int
	// loops are the tool loops it answered.
	loops []*loop
}

// loop is one tool loop a scripted answer answers. Each call of its
// replies has an ID that names it (callID), so the loop's later requests
// find their answer.
type loop struct {
	answer *scripted
	// seq is the Seq of the loop's first request, and turns how many
	// turns it was answered.
	seq, turns int
}

// callID is the ID of call i of the reply to turn of loop: call_<loop>_<turn>_<i>.
func callID(loop, turn, i int) string { return fmt.Sprintf("call_%d_%d_%d", loop, turn, i) }

// loopOfCall is the loop that call ID id names (see callID), 0 for none.
func loopOfCall(id string) int {
	var l, t, i int
	if n, _ := fmt.Sscanf(id, "call_%d_%d_%d", &l, &t, &i); n != 3 {
		return 0
	}
	return l
}

// loopOf is the loop whose request seq started it.
func (m *Model) loopOf(seq int) *loop {
	for _, a := range m.answers {
		for _, l := range a.loops {
			if l.seq == seq {
				return l
			}
		}
	}
	return nil
}

// caseStart is the index of the message that starts the request's own
// conversation in msgs: the last one that is the user's text alone (a
// chat's history comes before it).
func caseStart(msgs []agents.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if m := msgs[i]; m.Reply == nil && len(m.Results) == 0 && m.Text != "" {
			return i
		}
	}
	return 0
}

// NewModel returns the model of world w.
func NewModel(w *World, c clock.Clock) *Model { return &Model{world: w, clock: c} }

// Add scripts a batch of answers atomically; later ones are tried first, so a scenario's
// answers override the world's.
func (m *Model) Add(as ...Answer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	answers := slices.Clip(m.answers)
	for _, a := range as {
		if err := a.check(); err != nil {
			return err
		}
		if a.Extends != "" {
			base := findAnswer(answers, a.Extends)
			if base == nil {
				return fmt.Errorf("answer %q extends %q, which is not scripted (yet)", a.Name, a.Extends)
			}
			a.Agent = cmp.Or(a.Agent, base.Agent)
			if a.When == nil {
				a.When = base.When
			}
			a.Turns = mergeTurns(base.Turns, a.Turns)
		}
		if err := a.checkCalls(); err != nil {
			return fmt.Errorf("answer %q: %w", a.Name, err)
		}
		label := a.Name
		if label == "" {
			label = "#" + strconv.Itoa(len(answers)+1)
		}
		answers = append(answers, &scripted{Answer: a, label: label})
	}
	m.answers = answers
	return nil
}

func findAnswer(answers []*scripted, name string) *scripted {
	for i := len(answers) - 1; i >= 0; i-- {
		if answers[i].Name == name {
			return answers[i]
		}
	}
	return nil
}

// Calls lists the calls so far.
func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

// Unused lists the scripted answers that answered less than they were
// scripted for: never, fewer requests (or loops) than Times, or a loop
// that stopped before the answer's last turn. Templates are not scripted
// for requests.
func (m *Model) Unused() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, a := range m.answers {
		if a.Template {
			continue
		}
		if a.used == 0 || a.used < a.Times {
			out = append(out, fmt.Sprintf("%s (%s, answered %d of %d)", a.label, a.Agent, a.used, max(a.Times, 1)))
		}
		for _, l := range a.loops {
			if l.turns < len(a.Turns) {
				out = append(out, fmt.Sprintf("%s (%s, the loop of request %d stopped after turn %d of %d)", a.label, a.Agent, l.seq, l.turns, len(a.Turns)))
			}
		}
	}
	return out
}

// Ready implements agents.Model: the world's agents may call the model.
func (m *Model) Ready(agent string) (bool, string) {
	switch {
	case len(m.world.Agents) == 0:
		return false, "the simulated model is off: the world runs no agents"
	case agent != "" && !slices.Contains(m.world.Agents, agent):
		return false, m.notRun(agent)
	}
	return true, ""
}

func (m *Model) notRun(agent string) string {
	return fmt.Sprintf("the simulated model does not run %s (world agents: %s)", agent, strings.Join(m.world.Agents, ", "))
}

// Next implements agents.Model: it answers a conversation's first request
// with the scripted answer its case matches, and a tool loop's later
// requests with the next turn of the answer that took the first.
func (m *Model) Next(_ context.Context, t agents.Turn) (agents.Reply, agents.Usage, error) {
	var user string
	start := caseStart(t.Messages)
	if len(t.Messages) > 0 {
		user = t.Messages[start].Text
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	call := Call{Seq: len(m.calls) + 1, At: m.clock.Now().UTC(), Agent: t.Agent, Model: t.Model, System: t.System, Input: inputJSON(user), Turn: 1}
	call.Loop = call.Seq
	if n := len(t.Messages) - start; n > 1 {
		call.Turn = (n + 1) / 2
		call.Results = t.Messages[len(t.Messages)-1].Results
	}
	rep, err := m.reply(t, user, &call)
	if err != nil {
		call.Error, call.Violation = err.Error(), errors.As(err, new(violation))
	}
	m.calls = append(m.calls, call)
	if err != nil {
		return agents.Reply{}, agents.Usage{}, err
	}
	out := len(rep.Text)
	for _, c := range rep.Calls {
		out += len(c.Input)
	}
	return rep, agents.Usage{Calls: 1, InputTokens: int64(len(user) / 4), OutputTokens: int64(out / 4)}, nil
}

func inputJSON(s string) json.RawMessage {
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(s)
	return b
}

// reply is the reply to request t, whose case is user, as noted in call.
func (m *Model) reply(t agents.Turn, user string, call *Call) (agents.Reply, error) {
	if !slices.Contains(m.world.Agents, t.Agent) {
		return agents.Reply{}, violation{errors.New(m.notRun(t.Agent))}
	}
	var in any
	if err := json.Unmarshal([]byte(user), &in); err != nil {
		in = user // a case that is not JSON matches on the text
	}
	var l *loop
	if call.Turn > 1 {
		if prev := t.Messages[len(t.Messages)-2].Reply; prev != nil && len(prev.Calls) > 0 {
			l = m.loopOf(loopOfCall(prev.Calls[0].ID))
		}
		if l == nil {
			return agents.Reply{}, violation{errors.New("the conversation holds a reply the simulated model did not give")}
		}
		call.Loop, call.Answer = l.seq, l.answer.label
	} else {
		a, err := m.pick(t, in)
		if a != nil {
			call.Answer = a.label
		}
		if err != nil {
			return agents.Reply{}, err
		}
		l = &loop{answer: a, seq: call.Seq}
		a.loops = append(a.loops, l)
	}
	a := l.answer
	if call.Turn > len(a.Turns) {
		return agents.Reply{}, violation{fmt.Errorf("answer %s scripts %d turns, and the agent asked for turn %d", a.label, len(a.Turns), call.Turn)}
	}
	l.turns = call.Turn
	return m.turn(t, l, a.Turns[call.Turn-1], in, call)
}

// ErrUnscripted fails a model request no answer matches.
var ErrUnscripted = errors.New("the simulated model has no scripted answer for this request")

// pick is the answer to a conversation's first request: the latest one
// for the agent that matches the case and is not used up. A failure it
// scripts fails the request.
func (m *Model) pick(t agents.Turn, in any) (*scripted, error) {
	for i := len(m.answers) - 1; i >= 0; i-- {
		a := m.answers[i]
		if a.Template || a.Agent != t.Agent || (a.Times > 0 && a.used >= a.Times) || !Matches(in, a.When) {
			continue
		}
		a.used++
		if a.Fail != "" {
			return a, Failures[a.Fail](a.Answer, t)
		}
		return a, nil
	}
	return nil, violation{ErrUnscripted}
}

// turn is turn x of loop l as the reply to request t: its final text, or
// its tool calls, each of a tool t offers with input that fits the
// tool's schema.
func (m *Model) turn(t agents.Turn, l *loop, x Turn, in any, call *Call) (agents.Reply, error) {
	fail := func(format string, args ...any) (agents.Reply, error) {
		return agents.Reply{}, violation{fmt.Errorf("answer %s, turn %d: %s", l.answer.label, call.Turn, fmt.Sprintf(format, args...))}
	}
	var rep agents.Reply
	if x.Final != "" {
		v, err := m.render(x.Final, in)
		if err != nil {
			return fail("%v", err)
		}
		rep.Text = fmt.Sprint(v)
		call.Output = inputJSON(rep.Text)
		if err := validate(t.Schema, json.RawMessage(rep.Text)); err != nil {
			return fail("the final answer does not fit the request's schema: %v", err)
		}
		return rep, nil
	}
	defer func() { call.Calls = rep.Calls }()
	for i, c := range x.Calls {
		k := slices.IndexFunc(t.Tools, func(tool agents.Tool) bool { return tool.Name == c.Name })
		if k < 0 {
			return fail("it calls %s, which the request does not offer", c.Name)
		}
		v, err := m.render(c.Input, in)
		if err != nil {
			return fail("%s: %v", c.Name, err)
		}
		if v == nil {
			v = map[string]any{}
		}
		b, err := json.Marshal(v)
		if err != nil {
			return fail("%s: %v", c.Name, err)
		}
		rep.Calls = append(rep.Calls, agents.Call{ID: callID(l.seq, call.Turn, i+1), Name: c.Name, Input: b})
		if err := validate(t.Tools[k].Input, b); err != nil {
			return fail("the input of %s does not fit its schema: %v", c.Name, err)
		}
	}
	return rep, nil
}

// violation is a request the script does not cover: unscripted, by an
// agent the world does not run, or answered with what does not fit it. A
// scripted Error is not one.
type violation struct{ error }

func (v violation) Unwrap() error { return v.error }

// Matches reports whether every path of when matches in, a call's case
// decoded from JSON (see Answer.When).
func Matches(in any, when map[string]any) bool {
	for path, want := range when {
		got, ok := lookup(in, path)
		if w, isOp := want.(map[string]any); isOp && len(w) == 1 && w["absent"] == true {
			if ok && got != nil {
				return false
			}
			continue
		}
		if !ok || !match(got, want) {
			return false
		}
	}
	return true
}

// match compares a case's value with a When value: {contains: text} by
// case-insensitive substring of its JSON text, anything else by JSON
// equality, so 1 is not "1" and null is not "<nil>".
func match(got, want any) bool {
	if w, ok := want.(map[string]any); ok && len(w) == 1 {
		if sub, ok := w["contains"].(string); ok {
			text, isText := got.(string)
			if !isText {
				b, _ := json.Marshal(got)
				text = string(b)
			}
			return strings.Contains(strings.ToLower(text), strings.ToLower(sub))
		}
	}
	return reflect.DeepEqual(normal(got), normal(want))
}

// normal is v as JSON decodes it (numbers float64, objects
// map[string]any), so values from YAML and from JSON compare alike.
func normal(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return v
	}
	return out
}

// lookup follows a dotted path (list indexes, -1 the last) into v.
func lookup(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	for _, k := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = x[k]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(k)
			if err != nil {
				return nil, false
			}
			if i < 0 {
				i += len(x)
			}
			if i < 0 || i >= len(x) {
				return nil, false
			}
			v = x[i]
		default:
			return nil, false
		}
	}
	return v, true
}

// render fills the templates in v's strings.
func (m *Model) render(v, in any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			r, err := m.render(e, in)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := m.render(e, in)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case string:
		if !strings.Contains(x, "{{") {
			return x, nil
		}
		// A string that is only {{json …}} renders to that JSON value: a
		// list or an object, not its text.
		whole := strings.HasPrefix(x, "{{json ") && strings.HasSuffix(x, "}}") && strings.Count(x, "{{") == 1
		t, err := template.New("").Option("missingkey=error").Funcs(funcs).Parse(x)
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := t.Execute(&b, map[string]any{"in": in}); err != nil {
			return nil, err
		}
		if whole {
			var v any
			if err := json.Unmarshal(b.Bytes(), &v); err != nil {
				return nil, fmt.Errorf("%s: %w", x, err)
			}
			return v, nil
		}
		return b.String(), nil
	}
	return v, nil
}

// funcs are the functions of an answer's templates.
var funcs = template.FuncMap{
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
}

// merge lays over onto base: objects key by key, lists item by item (an
// item past the base's end onto the base's last item, so every item starts
// from one of the base's), anything else replaced.
func merge(base, over any) any {
	switch o := over.(type) {
	case map[string]any:
		b, ok := base.(map[string]any)
		if !ok || b == nil {
			return over
		}
		out := maps.Clone(b)
		for k, v := range o {
			out[k] = merge(b[k], v)
		}
		return out
	case []any:
		b, ok := base.([]any)
		if !ok || len(b) == 0 {
			return over
		}
		out := make([]any, len(o))
		for i, v := range o {
			out[i] = merge(b[min(i, len(b)-1)], v)
		}
		return out
	}
	return over
}

// mergeTurns lays over onto base turn by turn, keeping base's later
// turns: an over turn's calls merge onto the base turn's (see merge; a
// call keeps its tool unless it names another), and a turn over a final
// one replaces it. A final turn replaces the base's and ends the loop
// there.
func mergeTurns(base, over []Turn) []Turn {
	out := slices.Clone(base)
	for i, o := range over {
		switch {
		case o.Final != "":
			return append(out[:min(i, len(out))], o)
		case i >= len(out):
			out = append(out, o)
		case len(out[i].Calls) == 0:
			out[i] = o
		default:
			calls := make([]ToolCall, len(o.Calls))
			for j, c := range o.Calls {
				b := out[i].Calls[min(j, len(out[i].Calls)-1)]
				in, _ := merge(b.Input, c.Input).(map[string]any)
				calls[j] = ToolCall{Name: cmp.Or(c.Name, b.Name), Input: in}
			}
			out[i] = Turn{Calls: calls}
		}
	}
	return out
}

// validate checks an answer against the request's JSON Schema.
func validate(schema map[string]any, out json.RawMessage) error {
	if schema == nil {
		return nil
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		return err
	}
	return rs.Validate(v)
}
