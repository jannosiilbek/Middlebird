package gateway

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ProxyOptions configures RunStdioProxy.
type ProxyOptions struct {
	// Endpoint is the daemon's MCP URL, e.g. http://127.0.0.1:7777/mcp.
	Endpoint string
	// Token is the bearer token presented to the daemon.
	Token   string
	Version string
	// Transport is the client-facing transport; defaults to stdio.
	Transport mcp.Transport
	// Refresh is how often the daemon's tools and resources are re-read;
	// defaults to 10 seconds.
	Refresh time.Duration
}

// RunStdioProxy connects to a running Middlebird daemon over Streamable HTTP and
// re-exposes its tools, resources and events on stdio, for MCP clients that can only
// launch servers as subprocesses.
//
// Connectors run only inside the daemon (some, like WhatsApp, can hold just
// one live session), so the proxy forwards every request instead of starting
// connectors itself. It mirrors the daemon's server name, version and
// instructions. The daemon is sessionless, so the proxy survives its
// restarts; it re-reads the tool and resource lists every Refresh and tells
// the client (listChanged) when they differ, so a rebuilt daemon or a token's
// changed scopes reach a long-running client such as Claude Desktop without
// restarting it.
func RunStdioProxy(ctx context.Context, o ProxyOptions) error {
	if o.Token == "" {
		return fmt.Errorf("no token: set MIDDLEBIRD_TOKEN to a token from `middlebird token create`")
	}
	if o.Refresh <= 0 {
		o.Refresh = 10 * time.Second
	}
	upstream := mcp.NewClient(&mcp.Implementation{Name: "middlebird-stdio-proxy", Version: o.Version}, nil)
	for _, method := range eventMethods {
		if err := mcp.AddSendingCustomMethod[*eventParams, *eventResult](upstream, method); err != nil {
			return err
		}
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:   o.Endpoint,
		HTTPClient: &http.Client{Transport: bearer{token: o.Token, next: http.DefaultTransport}},
	}
	cs, err := upstream.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect to middlebird daemon at %s (is `middlebird serve` running?): %w", o.Endpoint, err)
	}
	defer func() { _ = cs.Close() }()

	init := cs.InitializeResult()
	m := &mirror{cs: cs, server: mcp.NewServer(init.ServerInfo, &mcp.ServerOptions{
		Instructions: init.Instructions,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}, Resources: &mcp.ResourceCapabilities{ListChanged: true}},
	})}
	if err := m.mirrorEvents(transport); err != nil {
		return err
	}
	if err := m.sync(ctx); err != nil {
		return err
	}
	go m.watch(ctx, o.Refresh)

	t := o.Transport
	if t == nil {
		t = &mcp.StdioTransport{}
	}
	return m.server.Run(ctx, t)
}

// mirror keeps a local server's tools and resources equal to the daemon's.
type mirror struct {
	cs        *mcp.ClientSession
	server    *mcp.Server
	tools     map[string]*mcp.Tool
	resources map[string]*mcp.Resource
	templates map[string]*mcp.ResourceTemplate
}

// watch re-syncs every interval until ctx ends. A daemon that is down or
// restarting keeps the last lists; the next successful read catches up.
func (m *mirror) watch(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = m.sync(ctx)
		}
	}
}

// sync reads the upstream lists and applies only the differences, so the client
// hears listChanged only when something actually changed.
func (m *mirror) sync(ctx context.Context) error {
	tools, err := collect(m.cs.Tools(ctx, nil), func(t *mcp.Tool) string { return t.Name })
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	resources, err := collect(m.cs.Resources(ctx, nil), func(r *mcp.Resource) string { return r.URI })
	if err != nil {
		return fmt.Errorf("list resources: %w", err)
	}
	templates, err := collect(m.cs.ResourceTemplates(ctx, nil), func(t *mcp.ResourceTemplate) string { return t.URITemplate })
	if err != nil {
		// An upstream that only serves static resources can omit this method.
		var rpcErr *jsonrpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeMethodNotFound {
			return fmt.Errorf("list resource templates: %w", err)
		}
	}
	apply(m.tools, tools, m.server.RemoveTools, func(t *mcp.Tool) {
		name := t.Name
		m.server.AddTool(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return m.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: req.Params.Arguments})
		})
	})
	read := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return m.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: req.Params.URI})
	}
	apply(m.resources, resources, m.server.RemoveResources, func(r *mcp.Resource) {
		m.server.AddResource(r, read)
	})
	apply(m.templates, templates, m.server.RemoveResourceTemplates, func(t *mcp.ResourceTemplate) {
		m.server.AddResourceTemplate(t, read)
	})
	m.tools, m.resources, m.templates = tools, resources, templates
	return nil
}

// collect drains a paginated list into a map keyed by key.
func collect[T any](seq iter.Seq2[*T, error], key func(*T) string) (map[string]*T, error) {
	out := map[string]*T{}
	for v, err := range seq {
		if err != nil {
			return nil, err
		}
		out[key(v)] = v
	}
	return out, nil
}

// apply removes what is gone from have and adds what is new or changed in want.
func apply[T any](have, want map[string]*T, remove func(...string), add func(*T)) {
	var gone []string
	for k := range have {
		if _, ok := want[k]; !ok {
			gone = append(gone, k)
		}
	}
	if len(gone) > 0 {
		remove(gone...)
	}
	for k, v := range want {
		if old, ok := have[k]; !ok || !reflect.DeepEqual(old, v) {
			add(v)
		}
	}
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}
