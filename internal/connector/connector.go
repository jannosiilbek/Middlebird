// Package connector defines the contract every Middlebird data-source connector
// implements, plus a registry and a lifecycle supervisor.
//
// A connector owns its connection to one external system and declares the
// operations (see package api) and MCP resources it offers. The gateway
// exposes operations as MCP tools on the combined /mcp endpoint and on the
// connector's own /mcp/{id} endpoint, and as REST endpoints under /v1; every
// call goes through scope checks and audit logging, so connectors only
// implement their domain logic.
package connector

import (
	"context"
	"log/slog"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Manifest describes a connector.
type Manifest struct {
	// ID is a short lowercase identifier ("echo", "whatsapp"). It prefixes
	// tool names, scopes ("<id>:read") and resource URIs ("middlebird://<id>/...").
	ID string
	// Title is a human-readable name.
	Title string
	// Version is the connector's own semantic version.
	Version string
	// Description explains what the connector gives access to. It is
	// included in the MCP server instructions.
	Description string
	// Capabilities lists coarse feature flags, e.g. "tools", "resources".
	Capabilities []string
	// Instructions is usage guidance for models (workflow, ID formats,
	// limits). It is appended to the MCP server instructions.
	Instructions string
}

// Env is what the gateway hands a connector at start-up.
type Env struct {
	// DataDir is a private directory for this connector's state.
	DataDir string
	// Secrets stores credentials; keys should be prefixed with the connector ID.
	Secrets secrets.Store
	// Logger is scoped to the connector.
	Logger *slog.Logger
	// Ops calls other connectors' operations in-process, with scope checks
	// and audit as for any client. It works once the gateway is up.
	Ops *api.Ops
	// ServerURL is the address other devices reach Middlebird at (config
	// public_url, else the local listen address).
	ServerURL string
}

// HealthStatus is a connector's coarse state.
type HealthStatus string

// Health states.
const (
	StatusOK       HealthStatus = "ok"
	StatusDegraded HealthStatus = "degraded"
	StatusDown     HealthStatus = "down"
)

// Health is a connector's current health.
type Health struct {
	Status HealthStatus `json:"status"`
	Detail string       `json:"detail,omitempty"`
}

// Connector is implemented by every data source.
type Connector interface {
	Manifest() Manifest
	// Start connects to the data source. It must return promptly; long-running
	// work belongs in goroutines stopped by Stop.
	Start(ctx context.Context, env Env) error
	Stop(ctx context.Context) error
	Health(ctx context.Context) Health
	// Operations are what the connector offers clients, over MCP (as tools)
	// and over the HTTP API; Resources and ResourceTemplates are MCP only.
	Operations() []api.Operation
	Resources() []Resource
	ResourceTemplates() []ResourceTemplate
}

// Changer is implemented by connectors whose data clients can follow live
// (GET /v1/events): Changes returns a number that differs whenever the
// connector's data changed, typically its store's change sequence. It must
// be cheap; it is read every few seconds while a client listens.
type Changer interface {
	Changes(ctx context.Context) (int64, error)
}

// Worker is implemented by connectors that work on their own in the
// background, such as the agents: Busy reports whether that work is under
// way now. The simulator waits for every Worker to be idle before a test
// reads Middlebird's state (see sim.Sim.Settle).
type Worker interface {
	Busy() bool
}

// Resource is an MCP resource offered by a connector.
type Resource struct {
	Def     *mcp.Resource
	Scope   string
	Handler mcp.ResourceHandler
}

// ResourceTemplate is a parameterised MCP resource, e.g.
// middlebird://inbox/conversations/{+id}. Reads of any URI it matches require
// Scope or one of AnyOf.
type ResourceTemplate struct {
	Def   *mcp.ResourceTemplate
	Scope string
	// AnyOf are alternative scopes that also give access, as for tools.
	AnyOf   []string
	Handler mcp.ResourceHandler
}

// NoStaticResources is embedded by connectors whose resources are all
// templates.
type NoStaticResources struct{}

// Resources implements Connector.
func (NoStaticResources) Resources() []Resource { return nil }

// NoResources is embedded by connectors that have no resources.
type NoResources struct{ NoStaticResources }

// ResourceTemplates implements Connector.
func (NoResources) ResourceTemplates() []ResourceTemplate { return nil }

// SourceOnly is embedded by source connectors, whose data is used through
// a domain connector's operations (todo, calendar): no operations, no
// resources.
type SourceOnly struct{ NoResources }

// Operations implements Connector.
func (SourceOnly) Operations() []api.Operation { return nil }
