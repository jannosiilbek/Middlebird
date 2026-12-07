package gateway

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServerDescription is the metadata a client sees from one MCP endpoint,
// as reported over the protocol itself (initialize, tools/list, resources/list).
type ServerDescription struct {
	// ConnectorID is "" for the combined server.
	ConnectorID  string
	Path         string
	Info         *mcp.Implementation
	Instructions string
	Tools        []*mcp.Tool
	Resources    []*mcp.Resource
	Templates    []*mcp.ResourceTemplate
	// Scopes maps tool names, resource URIs and URI templates to their
	// accepted scopes. Any one grants discovery; individual targets may require additional checks.
	Scopes map[string][]string
}

// Describe connects an in-memory client to every server and returns what it
// advertises: the combined server first, then one entry per connector.
func (g *Gateway) Describe(ctx context.Context) ([]ServerDescription, error) {
	ids := append([]string{""}, g.ConnectorIDs()...)
	out := make([]ServerDescription, 0, len(ids))
	for _, id := range ids {
		d, err := g.describe(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("describe %q: %w", id, err)
		}
		out = append(out, d)
	}
	return out, nil
}

func (g *Gateway) describe(ctx context.Context, id string) (ServerDescription, error) {
	cs, closeFn, err := g.Connect(ctx, id)
	if err != nil {
		return ServerDescription{}, err
	}
	defer closeFn()

	init := cs.InitializeResult()
	d := ServerDescription{ConnectorID: id, Path: "/mcp", Info: init.ServerInfo, Instructions: init.Instructions, Scopes: map[string][]string{}}
	if id != "" {
		d.Path = "/mcp/" + id
	}
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return d, err
		}
		d.Tools = append(d.Tools, t)
		d.Scopes[t.Name] = g.registrations[t.Name].scopes()
	}
	for r, err := range cs.Resources(ctx, nil) {
		if err != nil {
			return d, err
		}
		d.Resources = append(d.Resources, r)
		d.Scopes[r.URI] = g.registrations[r.URI].scopes()
	}
	for rt, err := range cs.ResourceTemplates(ctx, nil) {
		if err != nil {
			return d, err
		}
		d.Templates = append(d.Templates, rt)
		d.Scopes[rt.URITemplate] = g.registrations[rt.URITemplate].scopes()
	}
	return d, nil
}

// Connect returns an in-memory client session to the server for id ("" for
// the combined server). The caller is unauthenticated, so this is useful only
// on a gateway built without a token verifier.
func (g *Gateway) Connect(ctx context.Context, id string) (*mcp.ClientSession, func(), error) {
	s := g.Server(id)
	if s == nil {
		return nil, nil, fmt.Errorf("unknown connector %q", id)
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		return nil, nil, err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "middlebird-inprocess", Version: g.opts.Version}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		_ = ss.Close()
		return nil, nil, err
	}
	return cs, func() { _ = cs.Close(); _ = ss.Close() }, nil
}
