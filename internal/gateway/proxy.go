package gateway

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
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
	// Refresh is the initial catalog refresh interval (default 10 seconds).
	// Unchanged catalogs and failures back off to six intervals or one minute,
	// whichever is shorter, without shortening an explicitly longer interval.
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
// restarts; it periodically re-reads the tool and resource lists and tells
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
	caps := &mcp.ServerCapabilities{}
	if init.Capabilities.Tools != nil {
		caps.Tools = &mcp.ToolCapabilities{ListChanged: true}
	}
	if init.Capabilities.Resources != nil {
		caps.Resources = &mcp.ResourceCapabilities{ListChanged: true}
	}
	m := &mirror{cs: cs, server: mcp.NewServer(init.ServerInfo, &mcp.ServerOptions{Instructions: init.Instructions, Capabilities: caps})}
	if err := m.mirrorEvents(transport); err != nil {
		return err
	}
	if _, err := m.sync(ctx); err != nil {
		return err
	}
	var watcher connector.Background
	watcher.Go(ctx, func(ctx context.Context) { m.watch(ctx, o.Refresh) })
	defer watcher.Stop()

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

// watch slows down while the declarations are unchanged or the daemon is
// unreachable. Each new delay starts after the read completes.
func (m *mirror) watch(ctx context.Context, base time.Duration) {
	maxDelay := max(base, 6*min(base, 10*time.Second))
	delay := base
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			changed, err := m.sync(ctx)
			if err == nil && changed {
				delay = base
			} else {
				delay += min(delay, maxDelay-delay)
			}
			timer.Reset(delay)
		}
	}
}

// sync reads all advertised lists before applying any changes. A transient
// failure on any page leaves the last complete catalog available.
func (m *mirror) sync(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	caps := m.cs.InitializeResult().Capabilities
	var tools map[string]*mcp.Tool
	var resources map[string]*mcp.Resource
	var templates map[string]*mcp.ResourceTemplate
	var err error
	if caps.Tools != nil {
		tools, err = collect(m.cs.Tools(ctx, nil), func(t *mcp.Tool) string { return t.Name })
		if err != nil {
			return false, fmt.Errorf("list tools: %w", err)
		}
	}
	if caps.Resources != nil {
		resources, err = collect(m.cs.Resources(ctx, nil), func(r *mcp.Resource) string { return r.URI })
		if err != nil {
			return false, fmt.Errorf("list resources: %w", err)
		}
		templates, err = collect(m.cs.ResourceTemplates(ctx, nil), func(t *mcp.ResourceTemplate) string { return t.URITemplate })
		if err != nil {
			// A server with only static resources can omit template listing.
			var rpcErr *jsonrpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeMethodNotFound {
				return false, fmt.Errorf("list resource templates: %w", err)
			}
		}
	}
	toolsChanged := apply(m.tools, tools, m.server.RemoveTools, func(t *mcp.Tool) {
		name := t.Name
		m.server.AddTool(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return m.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: req.Params.Arguments})
		})
	})
	read := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return m.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: req.Params.URI})
	}
	resourcesChanged := apply(m.resources, resources, m.server.RemoveResources, func(r *mcp.Resource) {
		m.server.AddResource(r, read)
	})
	templatesChanged := apply(m.templates, templates, m.server.RemoveResourceTemplates, func(t *mcp.ResourceTemplate) {
		m.server.AddResourceTemplate(t, read)
	})
	m.tools, m.resources, m.templates = tools, resources, templates
	return toolsChanged || resourcesChanged || templatesChanged, nil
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
func apply[T any](have, want map[string]*T, remove func(...string), add func(*T)) bool {
	var gone []string
	for k := range have {
		if _, ok := want[k]; !ok {
			gone = append(gone, k)
		}
	}
	if len(gone) > 0 {
		remove(gone...)
	}
	changed := len(gone) > 0
	for k, v := range want {
		if old, ok := have[k]; !ok || !reflect.DeepEqual(old, v) {
			add(v)
			changed = true
		}
	}
	return changed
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
