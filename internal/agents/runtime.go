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
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// Tick is how often the runtime asks the background agents it watches
// whether they have work.
const Tick = 30 * time.Second

// RetryAfter is how long the runtime waits after a background agent's run
// failed before it starts the next one on its own; a manual start does
// not wait.
const RetryAfter = 5 * time.Minute

// MaxExamples is how many of the user's latest corrections a run sees.
const MaxExamples = 20

// Runtime runs agents. A background agent runs when it reports pending
// work and when started, at most once at a time; the assistant runs for
// each request (Ask), as many at once as asked.
type Runtime struct {
	Store  *Store
	Ops    *api.Ops
	Model  Model
	Logger *slog.Logger

	agents []Agent

	mu        sync.Mutex
	running   map[string]string // agent -> run ID
	ticking   bool
	lastWatch map[string]time.Time
	loopCtx   context.Context //nolint:containedctx // runs live under the loop's context
	wg        sync.WaitGroup
}

// NewRuntime returns a runtime for agents.
// It panics when more than one of them answers requests: Middlebird has one
// agent the user talks with.
func NewRuntime(store *Store, ops *api.Ops, model Model, log *slog.Logger, agents ...Agent) *Runtime {
	if n := len(slices.DeleteFunc(slices.Clone(agents), func(a Agent) bool { return KindOf(a) != KindOnRequest })); n > 1 {
		panic(fmt.Sprintf("agents: %d agents answer requests; Middlebird has one", n))
	}
	return &Runtime{Store: store, Ops: ops, Model: model, Logger: log, agents: agents, running: map[string]string{}, lastWatch: map[string]time.Time{}}
}

// Agents are the runtime's agents, in order.
func (rt *Runtime) Agents() []Agent { return slices.Clone(rt.agents) }

// Agent returns the agent named name.
func (rt *Runtime) Agent(name string) (Agent, error) {
	for _, a := range rt.agents {
		if a.Info().Name == name {
			return a, nil
		}
	}
	return nil, api.NotFound("no agent named %q; see agents_list_agents", name)
}

// Defaults are an agent's settings before the user changes any.
func Defaults(i Info) Settings {
	return Settings{Enabled: true, Model: i.Model}
}

// EffortOf is the effort an agent runs with: the user's, else its
// default.
func EffortOf(i Info, st Settings) string {
	return cmp.Or(st.Effort, i.Effort, DefaultEffort)
}

// Instructions are agent a's current instructions: the user's own, or its
// default.
func Instructions(a Agent, st Settings) string {
	if st.Instructions != "" {
		return st.Instructions
	}
	return a.Info().Instructions
}

// Settings are agent a's current settings.
func (rt *Runtime) Settings(ctx context.Context, a Agent) (Settings, error) {
	st, err := rt.Store.Settings(ctx, a.Info().Name, Defaults(a.Info()))
	if st.Model == "" {
		st.Model = DefaultModel
	}
	return st, err
}

// starting marks an agent in rt.running between Start's claim and its
// run's record.
const starting = "starting"

// Running is the ID of agent's current run, or "".
func (rt *Runtime) Running(agent string) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if id := rt.running[agent]; id != starting {
		return id
	}
	return ""
}

// Busy reports whether the runtime is at work on its own: asking the
// background agents whether they have work, or running one.
func (rt *Runtime) Busy() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.ticking || len(rt.running) > 0
}

// busy reports whether agent runs or is starting.
func (rt *Runtime) busy(agent string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	_, ok := rt.running[agent]
	return ok
}

// Loop runs the background agents when they have work until ctx ends,
// then waits for the runs it started.
func (rt *Runtime) Loop(ctx context.Context) {
	rt.mu.Lock()
	rt.loopCtx = ctx
	rt.mu.Unlock()
	if err := rt.Store.AbandonRuns(ctx); err != nil {
		rt.Logger.Error("marking interrupted runs", "err", err)
	}
	t := clock.NewTicker(Tick)
	defer t.Stop()
	for {
		rt.tick(ctx)
		select {
		case <-ctx.Done():
			rt.wg.Wait()
			return
		case <-t.C():
		}
	}
}

// tick starts the runs that are due.
func (rt *Runtime) tick(ctx context.Context) {
	if !rt.Ops.Bound() {
		return // the gateway is still starting; the next tick runs what is due
	}
	rt.mu.Lock()
	rt.ticking = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		rt.ticking = false
		rt.mu.Unlock()
	}()
	for _, x := range rt.agents {
		a, ok := x.(Background)
		if !ok {
			continue
		}
		info := a.Info()
		if ready, _ := rt.Model.Ready(info.Name); !ready || rt.busy(info.Name) {
			continue // health says why the model is not ready; manual starts report it
		}
		st, err := rt.Settings(ctx, a)
		if err != nil || !st.Enabled {
			continue
		}
		trigger, err := rt.due(ctx, a, st)
		if err != nil {
			rt.Logger.Warn("checking agent", "agent", info.Name, "err", err)
			continue
		}
		if trigger == "" {
			continue
		}
		if _, err := rt.Start(ctx, info.Name, trigger); err != nil && !errors.Is(err, errBusy) {
			rt.Logger.Warn("starting agent run", "agent", info.Name, "err", err)
		}
	}
}

// due is the trigger of a run agent a needs now, or "": every Watch it
// asks the agent whether new data needs a run, except within RetryAfter
// of a failed run.
func (rt *Runtime) due(ctx context.Context, a Background, st Settings) (string, error) {
	info, now := a.Info(), clock.Now()
	if info.Watch <= 0 {
		return "", nil
	}
	rt.mu.Lock()
	if now.Sub(rt.lastWatch[info.Name]) < info.Watch {
		rt.mu.Unlock()
		return "", nil
	}
	rt.lastWatch[info.Name] = now
	rt.mu.Unlock()
	last, found, err := rt.Store.LastRun(ctx, info.Name)
	if err != nil || (found && last.Status == StatusError && now.Sub(last.Finished) < RetryAfter) {
		return "", err
	}
	r, err := rt.newRun(ctx, a, st, "")
	if err != nil {
		return "", err
	}
	pending, err := a.Pending(ctx, r)
	if err != nil || !pending {
		return "", err
	}
	return TriggerChange, nil
}

var errBusy = errors.New("busy")

// Start starts a run of background agent now and returns its record; it
// fails with a conflict while the agent already runs.
func (rt *Runtime) Start(ctx context.Context, agent, trigger string) (RunRecord, error) {
	x, err := rt.Agent(agent)
	if err != nil {
		return RunRecord{}, err
	}
	a, ok := x.(Background)
	if !ok {
		return RunRecord{}, api.Invalid("%s runs only on request, not on its own", agent)
	}
	st, err := rt.ready(ctx, a)
	if err != nil {
		return RunRecord{}, err
	}
	rt.mu.Lock()
	if id, ok := rt.running[agent]; ok {
		rt.mu.Unlock()
		return RunRecord{}, &api.Error{Kind: api.KindConflict, Err: fmt.Errorf("%w: %s is already running (%s)", errBusy, agent, id)}
	}
	rt.running[agent] = starting
	rt.mu.Unlock()
	done := func() {
		rt.mu.Lock()
		delete(rt.running, agent)
		rt.mu.Unlock()
	}
	r, rec, err := rt.begin(ctx, a, st, trigger)
	if err != nil {
		done()
		return RunRecord{}, err
	}
	rt.mu.Lock()
	rt.running[agent] = rec.ID
	rt.mu.Unlock()
	rt.wg.Go(func() {
		defer done()
		ctx, cancel := context.WithTimeout(rt.base(context.WithoutCancel(ctx)), MaxRun)
		defer cancel()
		// execute logs and records the outcome; nobody waits on a background run.
		_, _ = rt.execute(ctx, r, rec, func() (Report, error) { return a.Run(ctx, r) })
	})
	return rec, nil
}

// MaxRequest bounds one on-request run.
const MaxRequest = 10 * time.Minute

// Request is what the user asks the assistant.
type Request struct {
	// Subject is what the user is looking at.
	Subject Subject
	// Text is what the user wrote.
	Text string
	// Current is what is on screen now, as the client describes it (a JSON
	// object: the page, what it shows, the work open in an editor with the
	// user's unsaved edits); nil for nothing.
	Current json.RawMessage
	// ChatID continues that chat, or starts one with that ID (one a client
	// picked to follow it as it starts); "" starts a new one.
	ChatID string
}

// Outcome is what the assistant answered.
type Outcome struct {
	// Answer is what it says to the user.
	Answer string
	// Work is the latest result of each of its own tools it called, by
	// tool name: what it proposes for the screen.
	Work map[string]any
	// Held are the calls it wants to make that change something, which
	// wait for the user.
	Held []Call
	// Chat is the chat with this ask.
	Chat Chat
}

// reqCase is what the model reads of a request.
type reqCase struct {
	Seen
	OnScreen json.RawMessage `json:"on_screen,omitempty"`
	Text     string          `json:"user_text"`
	// Since are the outcomes of the calls the agent held in its last
	// answer.
	Since []sinceCall `json:"since_your_last_answer,omitempty"`
}

type sinceCall struct {
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
	Status string          `json:"status"`
	Output string          `json:"output,omitempty"`
}

// OnRequest is the runtime's agent that answers the user.
func (rt *Runtime) OnRequest() (OnRequest, error) {
	for _, a := range rt.agents {
		if o, ok := a.(OnRequest); ok && KindOf(a) == KindOnRequest {
			return o, nil
		}
	}
	return nil, api.Unavailable("Middlebird runs no agent that answers requests")
}

// Ask has the assistant answer what the user asks, as one run that it
// records: the model works on what is on screen and the user's text with
// every tool, continuing the chat, with every write held for the user.
// It fails while the assistant is paused or the model is not ready.
func (rt *Runtime) Ask(ctx context.Context, req Request) (Outcome, RunRecord, error) {
	a, err := rt.OnRequest()
	if err != nil {
		return Outcome{}, RunRecord{}, err
	}
	name := a.Info().Name
	if req.Text = strings.TrimSpace(req.Text); req.Text == "" {
		return Outcome{}, RunRecord{}, api.Invalid("give text: what the user asks")
	}
	if len(req.Current) > 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(req.Current, &obj); err != nil || obj == nil {
			return Outcome{}, RunRecord{}, api.Invalid("current is a JSON object: what is on screen")
		}
	}
	var chat Chat
	if req.ChatID != "" {
		switch chat, err = rt.Store.Chat(ctx, req.ChatID); {
		case errors.Is(err, ErrNotFound) && ValidChatID(req.ChatID):
			chat = Chat{} // a new chat with the client's ID
		case errors.Is(err, ErrNotFound) || (err == nil && chat.Agent != name):
			return Outcome{}, RunRecord{}, api.NotFound("no chat %q; see agents_list_chats", req.ChatID)
		case err != nil:
			return Outcome{}, RunRecord{}, err
		}
	}
	st, err := rt.ready(ctx, a)
	if err != nil {
		return Outcome{}, RunRecord{}, err
	}
	if !st.Enabled {
		return Outcome{}, RunRecord{}, api.Precondition("%s is paused; turn it on in Instructions", name)
	}
	r, rec, err := rt.begin(ctx, a, st, TriggerRequest)
	if err != nil {
		return Outcome{}, RunRecord{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, MaxRequest)
	defer cancel()
	var res Outcome
	rec, err = rt.execute(ctx, r, rec, func() (Report, error) {
		if chat.ID == "" {
			created, err := rt.Store.StartChat(ctx, req.ChatID, name, req.Subject.Key(), req.Text)
			if err != nil {
				return Report{}, err
			}
			chat = created
		}
		var err error
		res, err = r.Answer(ctx, a, req, chat)
		return report(req, res), err
	})
	if chat.ID == "" {
		return Outcome{}, RunRecord{}, err
	}
	if kept, cerr := rt.Store.Chat(context.WithoutCancel(ctx), chat.ID); cerr == nil {
		res.Chat = kept
	}
	return res, rec, err
}

// Answer has agent a answer req in this run, continuing chat: the model
// works on the request's subject, what is on screen and the user's text,
// with every write held for the user.
func (r *Run) Answer(ctx context.Context, a OnRequest, req Request, chat Chat) (Outcome, error) {
	c := reqCase{OnScreen: req.Current, Text: req.Text}
	var err error
	if c.Seen, err = r.See(ctx, req.Subject); err != nil {
		return Outcome{}, err
	}
	for _, h := range chat.Held() {
		c.Since = append(c.Since, sinceCall{Tool: h.Tool, Input: h.Input, Status: h.Status, Output: connector.Clip(h.Outcome, MaxResultChars)})
	}
	ans, err := r.Converse(ctx, Ask{Chat: chat.ID, Text: req.Text, Case: c, Writes: WritesHold, Local: a.Tools(r, Case{Request: req, Seen: c.Seen})})
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Answer: ans.Text, Work: ans.Work, Held: ans.Held}, nil
}

// report is what an ask did.
func report(req Request, res Outcome) Report {
	counts := map[string]int{"asked": 1}
	if len(res.Held) > 0 {
		counts["held_calls"] = len(res.Held)
	}
	for tool := range res.Work {
		counts[tool]++
	}
	return Report{Counts: counts, Summary: "Answered: " + connector.Clip(req.Text, 80)}
}

// ready is a's settings, once the model is ready.
func (rt *Runtime) ready(ctx context.Context, a Agent) (Settings, error) {
	if ok, why := rt.Model.Ready(a.Info().Name); !ok {
		return Settings{}, api.Precondition("%s", why)
	}
	return rt.Settings(ctx, a)
}

// begin records a new run of a and prepares it; a run that cannot be
// prepared is recorded as failed.
func (rt *Runtime) begin(ctx context.Context, a Agent, st Settings, trigger string) (*Run, RunRecord, error) {
	rec, err := rt.Store.BeginRun(ctx, a.Info().Name, trigger, st.Model)
	if err != nil {
		return nil, RunRecord{}, err
	}
	r, err := rt.newRun(ctx, a, st, rec.ID)
	if err != nil {
		rec.Status, rec.Error = StatusError, err.Error()
		_ = rt.Store.FinishRun(context.WithoutCancel(ctx), rec)
		return nil, RunRecord{}, err
	}
	return r, rec, nil
}

// newRun prepares run id of a.
func (rt *Runtime) newRun(ctx context.Context, a Agent, st Settings, id string) (*Run, error) {
	info := a.Info()
	rules, err := rt.Store.Rules(ctx, info.Name, true)
	if err != nil {
		return nil, err
	}
	var exs []Example
	if len(info.Corrections) > 0 {
		if exs, _, err = rt.Store.Examples(ctx, ExampleQuery{Agent: info.Name, Limit: MaxExamples}); err != nil {
			return nil, err
		}
	}
	saved, err := rt.Store.Guides(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	var guides []GuideText
	for _, g := range info.Guides {
		guides = append(guides, GuideText{Name: g.Name, Title: g.Title, Instructions: cmp.Or(saved[g.Name], g.Default)})
	}
	return &Run{
		ID: id, Agent: info.Name, Model: st.Model, Effort: EffortOf(info, st), Instructions: Instructions(a, st), Contract: info.Contract,
		Guides: guides, Rules: rules, Corrections: info.Corrections, Examples: exs, Started: clock.Now(),
		ops: rt.Ops, model: rt.Model, store: rt.Store, tools: toolsOf(rt.Ops, info.Name),
	}, nil
}

// MaxRun bounds one background run.
const MaxRun = 30 * time.Minute

// execute runs r with do and records how it went; the error is the
// run's.
func (rt *Runtime) execute(ctx context.Context, r *Run, rec RunRecord, do func() (Report, error)) (RunRecord, error) {
	rep, err := func() (rep Report, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("agent crashed: %v", p)
			}
		}()
		return do()
	}()
	rec.Status, rec.Counts, rec.Summary, rec.Usage = StatusOK, rep.Counts, rep.Summary, r.Usage()
	if rec.Counts == nil {
		rec.Counts = map[string]int{}
	}
	if err != nil {
		rec.Status, rec.Error = StatusError, err.Error()
		rt.Logger.Warn("agent run failed", "agent", rec.Agent, "run", rec.ID, "err", err)
	} else {
		rt.Logger.Info("agent run done", "agent", rec.Agent, "run", rec.ID, "summary", rep.Summary, "cost_usd", rec.Usage.CostUSD)
	}
	if ferr := rt.Store.FinishRun(context.WithoutCancel(ctx), rec); ferr != nil {
		rt.Logger.Error("recording agent run", "agent", rec.Agent, "run", rec.ID, "err", ferr)
	}
	return rec, err
}

// base is the context runs live under: the loop's, so stopping Middlebird
// stops them.
func (rt *Runtime) base(ctx context.Context) context.Context {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.loopCtx != nil {
		return rt.loopCtx
	}
	return ctx
}
