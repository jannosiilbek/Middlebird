// Package agents is the connector of Middlebird's own agents (see
// internal/agents): it runs them inside `middlebird serve`, asks the assistant
// (agents_ask), and lets clients see and steer them: settings,
// instructions, guides, the rules a background agent follows, the
// corrections they learn from, every chat step by step and the record of
// every run with each call it made.
package agents

import (
	"context"
	"sync"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	// ID is the connector ID.
	ID = "agents"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants seeing agents, their rules, examples and runs.
	ScopeRead = "agents:read"
	// ScopeWrite grants changing settings, instructions and rules, starting
	// runs and asking the assistant.
	ScopeWrite = "agents:write"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	agents []agents.Agent
	model  agents.Model // nil: Claude, with the key from env.Secrets

	mu      sync.Mutex
	rt      *agents.Runtime
	dataDir string // the Middlebird data dir, for the audit log
	loop    connector.Background
}

// New returns the agents connector running as.
func New(as ...agents.Agent) *Connector { return &Connector{agents: as} }

// UseModel makes the agents call m instead of Claude (a scripted model in
// the simulator). It returns c.
func (c *Connector) UseModel(m agents.Model) *Connector {
	c.model = m
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:           ID,
		Title:        "Agents",
		Version:      Version,
		Description:  "Middlebird's own agents (attention, assistant): settings, instructions, guides, rules, corrections, chats, runs.",
		Capabilities: []string{"tools", "write"},
		Instructions: "agents_list_agents shows each agent: kind, state, instructions, guides, model, effort, last run. Every agent works in one loop with every Middlebird tool, looking up what bears on its case. " +
			"Background agents (attention) run on their own and change only Middlebird's own records. The assistant answers agents_ask about what is on screen: " +
			"it writes the reply in the composer, the task or event in the editor (returned unsaved), and holds every other write for the user, who runs or skips each with agents_answer_call. " +
			"Every conversation is a chat kept step by step, reasoning and tool calls included (agents_list_chats, agents_get_chat); the assistant's chat goes on with chat_id. " +
			"Each agent follows its instructions and its guides (the user's instructions for kinds of work, such as replies), which the user rewrites with agents_update_agent; a background agent also follows its ordered rules " +
			"(agents_*_rule[s]). Agents learn from examples, the user's corrections (agents_create_example). Changes apply from the next run. " +
			"agents_start_run runs a background agent now; agents_list_runs and agents_get_run show what runs did, their chats and each call they made.",
	}
}

// Start implements connector.Connector.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	s, err := agents.OpenFor(ctx, env.DataDir)
	if err != nil {
		return err
	}
	model := c.model
	if model == nil {
		model = &agents.Claude{Secrets: env.Secrets}
	}
	rt := agents.NewRuntime(s, env.Ops, model, env.Logger, c.agents...)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rt, c.dataDir = rt, sqlindex.DataDirOf(env.DataDir)
	c.loop.Go(context.WithoutCancel(ctx), rt.Loop)
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	c.loop.Stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rt == nil {
		return nil
	}
	err := c.rt.Store.Close()
	c.rt = nil
	return err
}

// Health implements connector.Connector: degraded while agents cannot
// call the model.
func (c *Connector) Health(context.Context) connector.Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rt == nil {
		return connector.Health{Status: connector.StatusDown, Detail: "not started"}
	}
	if ok, why := c.rt.Model.Ready(""); !ok {
		return connector.Health{Status: connector.StatusDegraded, Detail: why}
	}
	return connector.Health{Status: connector.StatusOK}
}

func (c *Connector) runtime() (*agents.Runtime, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rt == nil {
		return nil, api.Unavailable("the agents connector is not running")
	}
	return c.rt, nil
}

// Busy implements connector.Worker.
func (c *Connector) Busy() bool {
	rt, err := c.runtime()
	return err == nil && rt.Busy()
}

// Changes implements connector.Changer.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	rt, err := c.runtime()
	if err != nil {
		return 0, err
	}
	return rt.Store.ChangeSeq(ctx)
}
