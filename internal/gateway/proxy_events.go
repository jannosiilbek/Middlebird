package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var eventMethods = [...]string{"events/list", "events/subscribe", "events/unsubscribe"}

// Keep subscription filters, signing material and null vs omitted options intact.
// The daemon owns validation, authorization, verification and delivery.
type eventParams struct {
	mcp.ParamsBase
	Name      json.RawMessage `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Delivery  json.RawMessage `json:"delivery,omitempty"`
	Cursor    json.RawMessage `json:"cursor,omitempty"`
	TTL       json.RawMessage `json:"ttlMs,omitempty"`
}

type eventResult struct {
	mcp.ResultBase
	json.RawMessage
}

func (m *mirror) mirrorEvents(upstream *mcp.StreamableClientTransport) error {
	for _, method := range eventMethods {
		err := mcp.AddReceivingCustomMethod(m.server, method, func(ctx context.Context, _ *mcp.ServerSession, p *eventParams) (*eventResult, error) {
			if p == nil {
				p = &eventParams{}
			}
			// The SDK supplies the protocol version and client identity for the HTTP hop.
			delete(p.Meta, mcp.MetaKeyProtocolVersion)
			delete(p.Meta, mcp.MetaKeyClientInfo)
			delete(p.Meta, mcp.MetaKeyClientCapabilities)
			res, err := mcp.CallCustomMethod[*eventParams, *eventResult](ctx, m.cs, method, p)
			var rpcErr *jsonrpc.Error
			if errors.As(err, &rpcErr) {
				return nil, rpcErr // Preserve the upstream code, message and error data.
			}
			return res, err
		})
		if err != nil {
			return err
		}
	}
	m.server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err != nil || (method != "initialize" && method != "server/discover") {
				return result, err
			}
			discovery, err := readUpstreamDiscovery(ctx, upstream, method, req.GetParams())
			if err != nil {
				// A temporary outage must not advertise old permissions.
				setInstructions(result, basicInstructions)
				return result, nil //nolint:nilerr // Keep normal SDK discovery available.
			}
			setInstructions(result, discovery.Instructions)
			if capability := discovery.Capabilities.Events; len(capability) > 0 && capability[0] == '{' {
				return mcpevents.WithEventCapability(result, method, capability), nil
			}
			return result, nil
		}
	})
	return nil
}

type upstreamDiscovery struct {
	Instructions string
	Capabilities struct{ Events json.RawMessage }
}

// SDK v1.8 discards unknown capabilities from its typed handshake results. Read
// the matching discovery response on Middlebird's stateless endpoint with the same
// bearer client. Use the SDK transport so both JSON and SSE responses work.
func readUpstreamDiscovery(ctx context.Context, upstream *mcp.StreamableClientTransport, method string, params mcp.Params) (*upstreamDiscovery, error) {
	// Optional discovery must not indefinitely hold up ordinary tools on stdio.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	transport := &mcp.StreamableClientTransport{Endpoint: upstream.Endpoint, HTTPClient: upstream.HTTPClient}
	conn, err := transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id, _ := jsonrpc.MakeID("discovery")
	if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: method, Params: raw}); err != nil {
		return nil, err
	}
	for {
		msg, err := conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if resp, ok := msg.(*jsonrpc.Response); ok && resp.ID == id {
			if resp.Error != nil {
				return nil, resp.Error
			}
			var result upstreamDiscovery
			if err := json.Unmarshal(resp.Result, &result); err != nil {
				return nil, err
			}
			return &result, nil
		}
	}
}
