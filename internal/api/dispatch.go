package api

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

// TransportAgent marks calls that Middlebird's own agents make in-process, as
// recorded in the audit log.
const TransportAgent = "agent"

// Dispatch is the function that calls an operation by name for caller,
// with args as a JSON object, through the same Invoker as the transports.
type Dispatch func(ctx context.Context, caller Caller, name string, args json.RawMessage) (json.RawMessage, error)

// Ops lets connectors call other connectors' operations in-process. The
// gateway is built after the connectors start, so a connector gets an Ops
// at start-up and the gateway binds it once it exists; calls before that
// fail as unavailable.
type Ops struct {
	mu  sync.RWMutex
	d   Dispatch
	ops []Operation
}

// Bind sets the function that serves calls and the operations it serves.
func (o *Ops) Bind(d Dispatch, ops []Operation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.d, o.ops = d, ops
}

// Operations are the operations calls can reach, in registration order:
// the catalogue agents offer their model tools from. It is empty until
// the gateway binds.
func (o *Ops) Operations() []Operation {
	if o == nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.ops
}

// Bound reports whether the gateway serves calls yet.
func (o *Ops) Bound() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.d != nil
}

// Call calls operation name as caller with in (marshaled to a JSON object)
// and unmarshals its output into out (when not nil). Scopes, validation and
// audit apply as for any client.
func (o *Ops) Call(ctx context.Context, caller Caller, name string, in, out any) error {
	if o == nil {
		return Unavailable("in-process calls are not set up")
	}
	o.mu.RLock()
	d := o.d
	o.mu.RUnlock()
	if d == nil {
		return Unavailable("the gateway is still starting")
	}
	args, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("%s: marshaling input: %w", name, err)
	}
	if in == nil {
		args = nil
	}
	res, err := d(ctx, caller, name, args)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(res, out); err != nil {
		return fmt.Errorf("%s: unmarshaling output: %w", name, err)
	}
	return nil
}

type runKey struct{}

// WithRun marks calls made under ctx as part of agent run id; the audit log
// records it with each call.
func WithRun(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, runKey{}, id)
}

// RunOf is the agent run that ctx belongs to, or "".
func RunOf(ctx context.Context) string {
	id, _ := ctx.Value(runKey{}).(string)
	return id
}
