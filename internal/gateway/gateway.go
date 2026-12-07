// Package gateway serves the registered connectors' operations over MCP and
// over a REST API.
//
// Every connector with operations or resources gets its own MCP server
// (served at /mcp/{id}), and one combined server (served at /mcp) carries
// the tools and resources of all connectors. Each operation is both an MCP
// tool (mcp.go) and a REST endpoint under /v1 (http.go). Calls on both
// transports go through one api.Invoker, which rejects calls that lack the
// required scope and writes one audit entry per call. On MCP, lists hide
// the tools and resources the caller's token has no scope for, and
// resource reads are checked and audited the same way.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/mcpevents"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Name is the MCP implementation name of the combined server.
const Name = "middlebird"

// Options configures a Gateway.
type Options struct {
	InboxEvents *mcpevents.Service
	Registry    *connector.Registry
	// Tokens verifies bearer tokens. If nil, every caller is trusted with all
	// scopes; that is only appropriate for in-process use (tests, docs).
	Tokens sdkauth.TokenVerifier
	// Audit receives one entry per call and resource read. Optional.
	Audit   *audit.Logger
	Logger  *slog.Logger
	Version string
	// CORSOrigins lists the browser origins allowed to call the REST API.
	CORSOrigins []string
	// Hosts are host names Middlebird answers to besides loopback ones, such as
	// its Tailscale name (config public_url). A loopback listener refuses
	// requests for any other host (DNS rebinding).
	Hosts []string
	// Credentials pairs API clients and issues download grants.
	Credentials Credentials
}

// Gateway holds the MCP servers and REST routes built from the registry.
type Gateway struct {
	opts    Options
	invoker *api.Invoker
	sdkLog  *slog.Logger // SDK logs at INFO for every stateless request; keep warnings only
	all     *mcp.Server
	byID    map[string]*mcp.Server
	// ops are every connector's operations, in registration order.
	ops []route
	// manifests are those of the connectors with operations or resources,
	// in registration order.
	manifests     []connector.Manifest
	registrations map[string]registration // keyed by tool name, route, resource URI or template
	// templates are matched by literal prefix (the part before the first "{").
	templates []templateRoute
	// events feeds GET /v1/events.
	events *hub
	// files matches the routes of operations that answer with a file,
	// the only ones a file grant opens.
	files *http.ServeMux
}

// route is an operation and the ID of the connector that declares it.
type route struct {
	op    *api.Operation
	owner string
}

// registration ties a declaration to its connector and required permissions.
type registration struct {
	owner string
	scope string
	anyOf []string
}

func (r registration) scopes() []string { return append([]string{r.scope}, r.anyOf...) }

func (r registration) allows(c api.Caller) bool { return c.AllowsAny(r.scope, r.anyOf) }

type templateRoute struct {
	prefix       string
	registration registration
}

// New builds the MCP servers and REST routes for every connector in the
// registry. It fails if two connectors declare the same operation name,
// route or resource URI, or if any operation or resource lacks a scope.
func New(opts Options) (*Gateway, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	g := &Gateway{
		opts:          opts,
		invoker:       &api.Invoker{Audit: opts.Audit, Logger: opts.Logger},
		sdkLog:        slog.New(minLevel{Handler: opts.Logger.Handler(), min: slog.LevelWarn}),
		byID:          map[string]*mcp.Server{},
		events:        newHub(opts.Registry),
		files:         http.NewServeMux(),
		registrations: make(map[string]registration),
	}
	// Connectors without operations or resources only feed others (task
	// sources used through the todo operations): they get no endpoint of
	// their own and stay out of the combined instructions.
	type exposed struct {
		c   connector.Connector
		m   connector.Manifest
		ops []api.Operation
	}
	var cs []exposed
	for _, c := range opts.Registry.All() {
		ops := c.Operations()
		if len(ops)+len(c.Resources())+len(c.ResourceTemplates()) > 0 {
			e := exposed{c: c, m: c.Manifest(), ops: ops}
			cs = append(cs, e)
			g.manifests = append(g.manifests, e.m)
		}
	}

	g.all = g.newServer(&mcp.Implementation{
		Name:        Name,
		Title:       "Middlebird",
		Version:     opts.Version,
		Description: "Local MCP gateway to personal data sources.",
	}, combinedInstructions(g.manifests))

	for _, e := range cs {
		c, m := e.c, e.m
		s := g.newServer(&mcp.Implementation{
			Name:        Name + "-" + m.ID,
			Title:       "Middlebird: " + m.Title,
			Version:     opts.Version,
			Description: m.Description,
		}, connectorInstructions(m, e.ops))
		g.byID[m.ID] = s
		for _, op := range e.ops {
			if err := g.claim(op.Name, "tool", registration{owner: m.ID, scope: op.Scope, anyOf: op.AnyOf}); err != nil {
				return nil, err
			}
			if err := g.claim(op.Route, "route", registration{owner: m.ID, scope: op.Scope}); err != nil {
				return nil, err
			}
			r := route{op: &op, owner: m.ID}
			g.ops = append(g.ops, r)
			if op.IsFile() {
				g.files.Handle(op.Route, http.NotFoundHandler())
			}
			tool, h := g.tool(r)
			s.AddTool(tool, h)
			g.all.AddTool(tool, h)
		}
		for _, r := range c.Resources() {
			if err := g.claim(r.Def.URI, "resource", registration{owner: m.ID, scope: r.Scope}); err != nil {
				return nil, err
			}
			s.AddResource(r.Def, r.Handler)
			g.all.AddResource(r.Def, r.Handler)
		}
		for _, rt := range c.ResourceTemplates() {
			reg := registration{owner: m.ID, scope: rt.Scope, anyOf: rt.AnyOf}
			if err := g.claim(rt.Def.URITemplate, "resource template", reg); err != nil {
				return nil, err
			}
			prefix, _, _ := strings.Cut(rt.Def.URITemplate, "{")
			g.templates = append(g.templates, templateRoute{prefix: prefix, registration: reg})
			s.AddResourceTemplate(rt.Def, rt.Handler)
			g.all.AddResourceTemplate(rt.Def, rt.Handler)
		}
	}
	if opts.InboxEvents != nil && g.byID["inbox"] != nil {
		for _, server := range []*mcp.Server{g.all, g.byID["inbox"]} {
			if err := opts.InboxEvents.Register(server); err != nil {
				return nil, err
			}
		}
	}
	return g, nil
}

func (g *Gateway) claim(key, kind string, reg registration) error {
	if reg.scope == "" {
		return fmt.Errorf("connector %s: %s %q declares no scope", reg.owner, kind, key)
	}
	if prev, ok := g.registrations[key]; ok {
		return fmt.Errorf("%s %q is declared by both %s and %s", kind, key, prev.owner, reg.owner)
	}
	g.registrations[key] = reg
	return nil
}

func (g *Gateway) newServer(impl *mcp.Implementation, instructions string) *mcp.Server {
	s := mcp.NewServer(impl, &mcp.ServerOptions{
		Instructions: instructions,
		Logger:       g.sdkLog,
		// Tools and resources are fixed at start-up, so no listChanged.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Resources: &mcp.ResourceCapabilities{}},
	})
	s.AddReceivingMiddleware(g.policy)
	return s
}

// Server returns the MCP server for a connector ID, or the combined server
// for "". It returns nil for unknown IDs.
func (g *Gateway) Server(id string) *mcp.Server {
	if id == "" {
		return g.all
	}
	return g.byID[id]
}

// Operations returns every connector's operations, in registration order.
func (g *Gateway) Operations() []api.Operation {
	ops := make([]api.Operation, len(g.ops))
	for i, r := range g.ops {
		ops[i] = *r.op
	}
	return ops
}

// ConnectorIDs returns the IDs of the exposed connectors.
func (g *Gateway) ConnectorIDs() []string {
	ids := make([]string, len(g.manifests))
	for i, m := range g.manifests {
		ids[i] = m.ID
	}
	return ids
}

// Handler serves the Streamable HTTP transport at /mcp and /mcp/{connector}
// and the REST API under /v1 (see http.go), both behind bearer-token
// authentication, plus an unauthenticated /healthz (see HealthReport).
func (g *Gateway) Handler() (http.Handler, error) {
	if g.opts.Tokens == nil {
		return nil, errors.New("gateway: refusing to serve HTTP without a token verifier")
	}
	streamable := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return g.Server(r.PathValue("connector"))
	}, &mcp.StreamableHTTPOptions{
		Logger: g.sdkLog,
		// Middlebird needs no server-to-client requests, so it runs sessionless,
		// in line with the MCP 2026-07-28 revision. This also lets clients
		// negotiate that protocol version.
		Stateless: true,
		// hostAllowed below applies the same DNS-rebinding rule and also
		// admits the public_url names, so a tailnet client reaches /mcp.
		DisableLocalhostProtection: true,
	})
	authenticate := func(h http.Handler) http.Handler {
		return challenge(sdkauth.RequireBearerToken(g.opts.Tokens, &sdkauth.RequireBearerTokenOptions{
			// Middlebird tokens do not expire; they are revoked explicitly.
			AllowMissingExpiration: true,
		})(h))
	}
	protected := g.requireHost(authenticate(streamable))

	mux := http.NewServeMux()
	mux.Handle("/mcp", protected)
	mux.Handle("/mcp/{connector}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.Server(r.PathValue("connector")) == nil {
			http.Error(w, "unknown connector", http.StatusNotFound)
			return
		}
		protected.ServeHTTP(w, r)
	}))
	mux.Handle("/v1/", g.restHandler(func(h http.Handler) http.Handler { return g.withGrant(authenticate(h)) }))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.health(r.Context()))
	})
	return mux, nil
}

// HealthReport is what /healthz answers: "ok" when every connector is ok,
// else "degraded", and each connector's coarse state. It answers 200 while
// the process serves, so it doubles as a liveness check. Details, which can
// name accounts, stay behind the authenticated tools (inbox_list_accounts,
// todo_list_accounts and the like).
type HealthReport struct {
	Status     string                            `json:"status"`
	Connectors map[string]connector.HealthStatus `json:"connectors"`
}

func (g *Gateway) health(ctx context.Context) HealthReport {
	hs := g.opts.Registry.Health(ctx)
	rep := HealthReport{Status: string(connector.Overall(hs)), Connectors: map[string]connector.HealthStatus{}}
	for id, h := range hs {
		rep.Connectors[id] = h.Status
	}
	return rep
}

// minLevel drops records below min.
type minLevel struct {
	slog.Handler
	min slog.Level
}

func (h minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}

func (h minLevel) WithAttrs(as []slog.Attr) slog.Handler {
	return minLevel{Handler: h.Handler.WithAttrs(as), min: h.min}
}

func (h minLevel) WithGroup(name string) slog.Handler {
	return minLevel{Handler: h.Handler.WithGroup(name), min: h.min}
}

// challenge adds an RFC 6750 WWW-Authenticate header to 401 responses.
func challenge(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&challengeWriter{ResponseWriter: w}, r)
	})
}

type challengeWriter struct{ http.ResponseWriter }

func (w *challengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="middlebird"`)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer (flushing
// for event streams).
func (w *challengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (g *Gateway) callerOf(req mcp.Request) api.Caller {
	var info *sdkauth.TokenInfo
	if extra := req.GetExtra(); extra != nil {
		info = extra.TokenInfo
	}
	return g.caller(info)
}

// caller is who presents token info: everyone is trusted on a gateway
// without a token verifier (in-process use).
func (g *Gateway) caller(info *sdkauth.TokenInfo) api.Caller {
	switch {
	case g.opts.Tokens == nil:
		return api.Local
	case info != nil:
		return api.Caller{Name: info.UserID, Scopes: info.Scopes}
	}
	return api.Caller{Name: "anonymous"}
}

func (g *Gateway) policy(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		who := g.callerOf(req)
		switch method {
		case "tools/list", "resources/templates/list", "resources/list":
			// Each list shows only what the caller may use.
			res, err := next(ctx, method, req)
			if err != nil {
				return res, err
			}
			switch r := res.(type) {
			case *mcp.ListToolsResult:
				r.Tools = visible(r.Tools, func(t *mcp.Tool) bool { return g.registrations[t.Name].allows(who) })
			case *mcp.ListResourceTemplatesResult:
				r.ResourceTemplates = visible(r.ResourceTemplates, func(t *mcp.ResourceTemplate) bool { return g.registrations[t.URITemplate].allows(who) })
			case *mcp.ListResourcesResult:
				r.Resources = visible(r.Resources, func(x *mcp.Resource) bool { return g.registrations[x.URI].allows(who) })
			}
			return res, err

		case "resources/read":
			p, _ := req.GetParams().(*mcp.ReadResourceParams)
			if p == nil {
				break
			}
			reg, known := g.resourceRoute(p.URI)
			e := audit.Entry{Client: who.Name, Connector: reg.owner, Transport: api.TransportMCP, Method: method, Resource: p.URI}
			start := time.Now()
			if known && !reg.allows(who) {
				msg := api.Denied(who, "resource", p.URI, reg.scope, reg.anyOf)
				g.invoker.Record(e, start, audit.OutcomeDenied, msg)
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: msg}
			}
			res, err := next(api.WithCaller(ctx, who), method, req)
			outcome, msg := audit.OutcomeOK, ""
			if err != nil {
				outcome, msg = audit.OutcomeError, err.Error()
			}
			g.invoker.Record(e, start, outcome, msg)
			return res, err
		}
		return next(ctx, method, req)
	}
}

// resourceRoute tries exact declarations before templates in registration order.
func (g *Gateway) resourceRoute(uri string) (registration, bool) {
	if reg, ok := g.registrations[uri]; ok {
		return reg, true
	}
	for _, t := range g.templates {
		if strings.HasPrefix(uri, t.prefix) {
			return t.registration, true
		}
	}
	return registration{}, false
}

// combinedInstructions is short on purpose: clients cut server
// instructions off (Claude Code after about 2 KB), so /mcp names each
// connector's job in one line and leaves workflow to tool descriptions and
// the connectors' own endpoints.
func combinedInstructions(ms []connector.Manifest) string {
	var b strings.Builder
	b.WriteString("Middlebird tools use <connector>_<verb>. ")
	b.WriteString("You only see the tools your token allows; \"permission denied\" needs a token with more scopes, which only the user can create. ")
	b.WriteString("Output times are RFC 3339 in UTC unless a field says otherwise; time inputs take RFC 3339, a local time such as 2026-10-31T09:00 or a date. ")
	b.WriteString("Every call is recorded in a local audit log.\n")
	for _, m := range ms {
		fmt.Fprintf(&b, "\n- %s_*: %s", m.ID, m.Description)
	}
	return b.String()
}

func connectorInstructions(m connector.Manifest, ops []api.Operation) string {
	var names []string
	for _, op := range ops {
		names = append(names, op.Name)
	}
	s := fmt.Sprintf("%s\n\nThis Middlebird endpoint exposes only the %s connector. Tools: %s. Every call is recorded in a local audit log.",
		m.Description, m.Title, strings.Join(names, ", "))
	if m.Instructions != "" {
		s += "\n\n" + m.Instructions
	}
	return s
}

// visible returns the items of xs that allowed accepts, leaving xs as is.
func visible[T any](xs []T, allowed func(T) bool) []T {
	return slices.DeleteFunc(slices.Clone(xs), func(x T) bool { return !allowed(x) })
}
