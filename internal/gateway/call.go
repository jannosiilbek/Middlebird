package gateway

import (
	"context"
	"encoding/json"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// Call runs operation name for caller in-process (Middlebird's own agents), with
// args as a JSON object. It goes through the same Invoker as MCP and HTTP,
// so scopes, validation and the audit log apply alike. It is an
// api.Dispatch; bind it to the connectors' api.Ops.
func (g *Gateway) Call(ctx context.Context, caller api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
	for _, r := range g.ops {
		if r.op.Name == name {
			out, _, err := g.invoker.Invoke(ctx, api.Call{
				Op: r.op, Owner: r.owner, Caller: caller, Args: args,
				Transport: api.TransportAgent, Method: "call",
			})
			return out, err
		}
	}
	return nil, api.NotFound("no operation named %q", name)
}
