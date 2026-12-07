// Package agents runs Middlebird's own agents: processes inside
// `middlebird serve` that read and act on the user's data through the same
// operations clients use (scope-checked and audited, marked with their run),
// and ask a Claude model to judge what code cannot.
//
// There is one loop (Run.Converse), and it is the Anthropic SDK's tool
// runner: the model works on a case with every Middlebird operation as a tool,
// so it looks up whatever bears on the case (the calendar on the day a
// message proposes, the open tasks, the person's other conversations)
// instead of reading only what code gathered. Middlebird adds three things
// around it: the tools (the operations, and an agent's own LocalTools),
// one write policy (what only reads runs; what changes something waits for
// the user on request, and may change only Middlebird's own records in the
// background), and the record: every conversation is a chat whose steps
// (the case, each reply with its reasoning and text, each tool call with
// its result) are kept as rows as they happen (see Chat).
//
// Agents come in two kinds. A background agent (attention) runs on its
// own when new data needs it. The one on-request agent, the assistant,
// runs when the user asks (Runtime.Ask) through a client,
// with what is on screen; what it proposes for the screen (a reply draft,
// the task or event open in its editor) are calls of its own tools, and
// everything else it changes waits for the user to run or skip it.
//
// The user steers every agent with its instructions (one editable prompt,
// which starts as the agent's default), its guides (the user's
// instructions for kinds of work it does, such as replies), its effort, a
// background agent also with a list of rules (plain-language instructions,
// each editable on its own) and, implicitly, with examples: corrections the
// user made to its work. They live in the agents database with the agent's
// settings, its chats and the record of every run.
package agents

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// base is the first block of every agent's system prompt: what Middlebird is,
// how to work with its tools and the write policy.
//
//go:embed base.md
var base string

// Info describes an agent and its defaults.
type Info struct {
	// Name is a short lowercase ID, e.g. "attention".
	Name        string
	Title       string
	Description string
	// Watch is how often the runtime asks a background agent whether new
	// data needs a run (see Background.Pending); 0 never.
	Watch time.Duration
	// Model is the default Claude model ID.
	Model string
	// Effort is the default effort, one of Efforts; "" is DefaultEffort.
	Effort string
	// Instructions are the agent's default instructions (Markdown), which
	// the user can rewrite; "" when the agent takes none.
	Instructions string
	// Contract is what the agent's code needs from the model, which the
	// user cannot change: its task, what the case holds and what the answer
	// means.
	Contract string
	// Guides are the kinds of work the agent does that the user instructs
	// on their own (how they write replies, what a good task holds), each
	// with its default.
	Guides []Guide
	// Corrections are the kinds of correction of its work the agent
	// learns from: clients record them (agents_create_example), and its
	// prompts include the latest ones (Run.Examples). None for an agent
	// that learns from none.
	Corrections []Correction
}

// Guide is a kind of work an agent does that the user instructs on its
// own, beside the agent's instructions.
type Guide struct {
	// Name is its ID, e.g. "reply".
	Name string
	// Title names the work, e.g. "Replies".
	Title string
	// About says when the agent follows it.
	About string
	// Default is the instructions until the user rewrites them.
	Default string
}

// Correction is a kind of correction an agent learns from.
type Correction struct {
	// Kind is its name, e.g. "edited".
	Kind string
	// About says when a client records one and what its detail holds,
	// addressed to the agent ("you").
	About string
}

// Agent kinds.
const (
	// KindBackground agents run on their own (see Background).
	KindBackground = "background"
	// KindOnRequest is the agent that runs when the user asks (see
	// OnRequest).
	KindOnRequest = "on_request"
)

// Report is what a run did, for the run record.
type Report struct {
	// Counts are the agent's own tallies, e.g. {"linked": 4, "no_attention": 30}.
	Counts  map[string]int
	Summary string
}

// Agent is one of Middlebird's agents; it is also a Background or the
// OnRequest one.
type Agent interface {
	Info() Info
}

// Background is an agent that runs on its own.
type Background interface {
	Agent
	// Pending reports, cheaply and without the model, whether data changed
	// since the last run in a way that needs a run now.
	Pending(ctx context.Context, r *Run) (bool, error)
	// Run does the agent's work.
	Run(ctx context.Context, r *Run) (Report, error)
}

// OnRequest is the agent that answers the user (Runtime.Ask): the
// harness gives the model the request (what is on screen, the user's
// text) and the agent's own tools beside Middlebird's operations.
type OnRequest interface {
	Agent
	// Tools are the agent's own tools for case c in run r: what it proposes for the
	// screen, checked as the work they make needs.
	Tools(r *Run, c Case) []LocalTool
}

// Case is a request with its subject as the model saw it.
type Case struct {
	Request
	Seen Seen
}

// KindOf is a's kind.
func KindOf(a Agent) string {
	if _, ok := a.(Background); ok {
		return KindBackground
	}
	return KindOnRequest
}

// Run is one run of an agent: what it may use and what it spent.
type Run struct {
	ID string
	// Agent is the name of the agent the run is for.
	Agent string
	// Model is the Claude model this run uses, and Effort its effort.
	Model, Effort string
	// Instructions are the agent's current instructions, and Contract its
	// fixed part (Info.Contract).
	Instructions, Contract string
	// Guides are the agent's guides with the user's current instructions,
	// in order.
	Guides []GuideText
	// Rules are the agent's enabled rules, in order.
	Rules []Rule
	// Corrections are the kinds of the agent's corrections (Info).
	Corrections []Correction
	// Examples are the user's latest corrections, newest first.
	Examples []Example
	// Started is when the run started.
	Started time.Time

	ops   *api.Ops
	model Model
	store *Store
	// tools are the operations the model may call in Converse.
	tools []Tool

	mu    sync.Mutex
	usage Usage
}

// GuideText is a guide with the user's current instructions for it.
type GuideText struct {
	Name, Title, Instructions string
}

// caller is who an agent's calls run as: the agent, with every scope.
func caller(agent string) api.Caller {
	return api.Caller{Name: "agent:" + agent, Scopes: []string{"*"}}
}

// Call calls a Middlebird operation as the agent (see api.Ops.Call).
func (r *Run) Call(ctx context.Context, name string, in, out any) error {
	return r.ops.Call(api.WithRun(ctx, r.ID), caller(r.Agent), name, in, out)
}

// System is the system prompt of the run's model calls: the harness's own
// (what Middlebird is, how to work with its tools, the write policy), the
// agent's instructions, the user's instructions for each of its guides,
// then its contract (what the agent's code needs from the model, which the
// user cannot change), the user's rules in order and the user's latest
// corrections with their kinds (only an agent that learns from
// corrections has any); blank blocks are left out. Every block stays the
// same through a run, so it is cached.
func (r *Run) System() []string {
	var out []string
	blocks := []string{base, r.Instructions}
	for _, g := range r.Guides {
		if t := strings.TrimSpace(g.Instructions); t != "" {
			blocks = append(blocks, fmt.Sprintf("# The user's instructions for %s\n\nFollow these when you do that work.\n\n%s", strings.ToLower(g.Title), t))
		}
	}
	for _, s := range append(blocks, r.Contract) {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	if len(r.Rules) > 0 {
		var b strings.Builder
		b.WriteString("# The user's rules\n\nFollow these in order; a later rule refines an earlier one.\n")
		for _, x := range r.Rules {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", x.Title, strings.TrimSpace(x.Text))
		}
		out = append(out, b.String())
	}
	if len(r.Examples) > 0 {
		var b strings.Builder
		b.WriteString("# The user's recent corrections\n\nWhat the user corrected in your earlier work, newest first. Handle similar cases the way the user did.\n\n")
		if len(r.Corrections) > 0 {
			b.WriteString("The kinds:\n")
			for _, c := range r.Corrections {
				fmt.Fprintf(&b, "- `%s`: %s\n", c.Kind, c.About)
			}
			b.WriteString("\nThe corrections:\n")
		}
		for _, x := range r.Examples {
			fmt.Fprintf(&b, "- %s %s", x.At.UTC().Format(time.DateOnly), x.Kind)
			if x.Title != "" {
				fmt.Fprintf(&b, ": %s", x.Title)
			}
			if len(x.Detail) > 0 {
				fmt.Fprintf(&b, " %s", connector.Clip(string(x.Detail), correctionChars))
			}
			b.WriteString("\n")
		}
		out = append(out, b.String())
	}
	return out
}

// correctionChars clips each correction's detail in System.
const correctionChars = 600

// Usage is what the run's model calls cost so far.
func (r *Run) Usage() Usage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.usage
}

func (r *Run) addUsage(u Usage) {
	r.mu.Lock()
	r.usage.Add(u)
	r.mu.Unlock()
}

// NewRun builds a run of a outside a runtime, for testing it: its calls
// go to ops, its requests to model, its chats to store, and it has its
// default instructions, guides and effort and rules.
func NewRun(ops *api.Ops, model Model, store *Store, a Agent, rules []Rule) *Run {
	i := a.Info()
	var guides []GuideText
	for _, g := range i.Guides {
		guides = append(guides, GuideText{Name: g.Name, Title: g.Title, Instructions: g.Default})
	}
	return &Run{
		ID: "run_test", Agent: i.Name, Model: DefaultModel, Effort: EffortOf(i, Settings{}), Instructions: i.Instructions, Contract: i.Contract,
		Guides: guides, Rules: rules, Corrections: i.Corrections, Started: clock.Now(), ops: ops, model: model, store: store, tools: toolsOf(ops, i.Name),
	}
}

// toolsOf are the tools of agent: every operation it may call, in the
// registry's order, but those that run a model themselves or steer the
// agents (NoAgent).
func toolsOf(ops *api.Ops, agent string) []Tool {
	who := caller(agent)
	var out []Tool
	for _, op := range ops.Operations() {
		if op.NoAgent || !op.Allows(who) {
			continue
		}
		b, err := json.Marshal(op.Input)
		var in map[string]any
		if err == nil {
			err = json.Unmarshal(b, &in)
		}
		if err != nil {
			continue // a schema that does not encode is caught by the registry's own tests
		}
		out = append(out, Tool{Name: op.Name, Description: op.Description, Input: in, ReadOnly: op.Effect.ReadOnly, Local: !op.Effect.OpenWorld})
	}
	return out
}
