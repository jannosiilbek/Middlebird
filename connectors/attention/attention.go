// Package attention is the connector of what needs the user: attentions,
// each one ask or topic across any conversations and networks, linked to
// the messages that carry it. Every new message the index receives first
// meets the attention filter, an ordered list of rules the user edits; a
// message no rule skips waits in the review queue for the attention
// agent (internal/attention), which reads it in a tool loop and decides by
// calling this connector's operations: it creates attentions or updates
// them. Every message the intake takes ends in a recorded review: skipped
// by a rule, linked to an attention, or reviewed with the agent's reason
// for none.
package attention

import (
	"context"
	"errors"
	"sync"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	// ID is the connector ID.
	ID = "attention"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants reading attentions, reviews and the filter.
	ScopeRead = "attention:read"
	// ScopeWrite grants changing them, and claiming reviews.
	ScopeWrite = "attention:write"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	mu   sync.Mutex
	core *core
	err  error // why it is not running
	loop connector.Background
}

// core is what a running connector works with.
type core struct {
	store *Store
	ix    *messaging.Store
	mails *email.Store
	in    *intake
}

// New returns the attention connector.
func New() *Connector { return &Connector{} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:           ID,
		Title:        "Attention",
		Version:      Version,
		Description:  "What needs the user across chats and email, as the attention agent found it.",
		Capabilities: []string{"tools", "write"},
		Instructions: "attention_list_attentions lists what needs the user, open ones by default and the most urgent first; each attention is one ask or topic, " +
			"linked to the messages that carry it. Read them with inbox_get_messages, answer with inbox_reply, and record what the user did with attention_update_attention " +
			"(done, snoozed until a time, dismissed, or done with the task_id of the to-do task it became). " +
			"Every new message first meets the attention filter (attention_list_filters: ordered skip and review rules the user edits); the attention agent reviews the rest " +
			"and creates and updates attentions. attention_list_reviews says what became of each message (status skipped is what the filter held back), " +
			"and attention_update_reviews with review_again sends messages back to the agent.",
	}
}

// Start implements connector.Connector. It opens the shared index next to
// the connectors' data dirs and its own database there, and starts the
// intake.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	dataDir := sqlindex.DataDirOf(env.DataDir)
	c.mu.Lock()
	defer c.mu.Unlock()
	ix, err := messaging.OpenIndex(ctx, dataDir)
	if errors.Is(err, messaging.ErrNoIndex) {
		c.err = api.Precondition("the shared index does not exist yet; the user has to run `middlebird index merge` (with middlebird serve stopped)")
		return nil
	}
	if err != nil {
		c.err = err
		return err
	}
	s, err := OpenFor(ctx, env.DataDir)
	if err != nil {
		_ = ix.Close()
		c.err = err
		return err
	}
	k := &core{store: s, ix: ix, mails: email.On(ix)}
	k.in = &intake{store: s, ix: ix, mails: k.mails, log: env.Logger}
	c.core, c.err = k, nil
	c.loop.Go(context.WithoutCancel(ctx), k.in.run)
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	c.loop.Stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.core == nil {
		return nil
	}
	err := errors.Join(c.core.store.Close(), c.core.ix.Close())
	c.core = nil
	return err
}

// Health implements connector.Connector: degraded while the intake fails.
func (c *Connector) Health(context.Context) connector.Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.core == nil && c.err != nil:
		return connector.Health{Status: connector.StatusDown, Detail: c.err.Error()}
	case c.core == nil:
		return connector.Health{Status: connector.StatusDown, Detail: "not started"}
	}
	if err := c.core.in.Fault(); err != nil {
		return connector.Health{Status: connector.StatusDegraded, Detail: "the intake of new messages fails: " + err.Error()}
	}
	return connector.Health{Status: connector.StatusOK}
}

// running is the core of a started connector.
func (c *Connector) running() (*core, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.core == nil {
		if c.err != nil {
			return nil, c.err
		}
		return nil, api.Unavailable("the attention connector is not running")
	}
	return c.core, nil
}

// Changes implements connector.Changer.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	k, err := c.running()
	if err != nil {
		return 0, err
	}
	return k.store.ChangeSeq(ctx)
}

// Busy implements connector.Worker: the intake is at work.
func (c *Connector) Busy() bool {
	k, err := c.running()
	return err == nil && k.in.busy.Load()
}
