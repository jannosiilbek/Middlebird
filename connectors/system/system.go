// Package system is Middlebird's view of itself: what runs, how each connector
// is doing, the audit log of every call made through it, and the devices
// (desktop and mobile apps) paired with it.
package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/jannosiilbek/Middlebird/internal/version"
)

const (
	// ID is the connector ID.
	ID = "system"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants reading Middlebird's state, audit log and devices.
	ScopeRead = "system:read"
	// ScopeAdmin grants pairing and revoking devices. A paired device gets
	// every scope, so this is as good as full access.
	ScopeAdmin = "system:admin"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	reg *connector.Registry

	mu        sync.Mutex
	dataDir   string
	serverURL string
	tokens    *auth.Store
	started   time.Time
}

// New returns the system connector reporting on reg's connectors.
func New(reg *connector.Registry) *Connector { return &Connector{reg: reg} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:           ID,
		Title:        "System",
		Version:      Version,
		Description:  "Middlebird's status, audit log and paired devices.",
		Capabilities: []string{"tools"},
		Instructions: "system_get_status shows Middlebird's version and uptime and each connector's state; a connector that is degraded or down says why in detail. " +
			"system_list_audit lists calls made through Middlebird, newest first, by client, tool, outcome, transport (mcp, http, agent) or agent run. " +
			"system_list_devices, system_create_pairing_code and system_revoke_device manage API clients paired with Middlebird.",
	}
}

// Start implements connector.Connector.
func (c *Connector) Start(_ context.Context, env connector.Env) error {
	dir := sqlindex.DataDirOf(env.DataDir)
	tokens, err := auth.Open(dir)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dataDir, c.serverURL, c.tokens, c.started = dir, env.ServerURL, tokens, time.Now()
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error { return nil }

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	return connector.Health{Status: connector.StatusOK}
}

// --- wire types ---

// ConnectorStatus is one connector's state.
type ConnectorStatus struct {
	ID          string   `json:"id" jsonschema:"Connector ID; its tools are named <id>_<verb> and its scopes <id>:<access>."`
	Title       string   `json:"title" jsonschema:"The connector's name."`
	Description string   `json:"description" jsonschema:"What it gives access to."`
	Version     string   `json:"version" jsonschema:"The connector's own version."`
	Status      string   `json:"status" jsonschema:"ok, degraded or down."`
	Detail      string   `json:"detail,omitempty" jsonschema:"Why it is degraded or down, and what to do."`
	Tools       []string `json:"tools" jsonschema:"Its operations, by name."`
}

// GetStatusInput is the input of system_get_status.
type GetStatusInput struct{}

// GetStatusOutput is the output of system_get_status.
type GetStatusOutput struct {
	Version    string            `json:"version" jsonschema:"Middlebird's version."`
	StartedAt  string            `json:"started_at" jsonschema:"When this middlebird serve started, RFC 3339 in UTC."`
	Status     string            `json:"status" jsonschema:"ok when every connector is ok, else degraded."`
	Connectors []ConnectorStatus `json:"connectors" jsonschema:"Every connector, in registration order."`
}

// AuditEntry is one call in the audit log.
type AuditEntry struct {
	Time       string          `json:"time" jsonschema:"When the call started, RFC 3339 in UTC."`
	Client     string          `json:"client" jsonschema:"Who called: a token name, or agent:<name> for Middlebird's agents."`
	Connector  string          `json:"connector,omitempty" jsonschema:"The connector that served it."`
	Transport  string          `json:"transport,omitempty" jsonschema:"mcp, http or agent."`
	Method     string          `json:"method" jsonschema:"What the transport called: tools/call, resources/read, an HTTP route, or call."`
	Tool       string          `json:"tool,omitempty" jsonschema:"The operation called."`
	Resource   string          `json:"resource,omitempty" jsonschema:"The resource read, for resources/read."`
	Args       json.RawMessage `json:"args,omitempty" jsonschema:"The arguments, with secrets redacted."`
	Outcome    string          `json:"outcome" jsonschema:"ok, error or denied."`
	Error      string          `json:"error,omitempty" jsonschema:"The error, if any."`
	DurationMS int64           `json:"duration_ms" jsonschema:"How long it took, in milliseconds."`
	Run        string          `json:"run,omitempty" jsonschema:"The agent run that made the call, for agents_get_run."`
}

// ListAuditInput is the input of system_list_audit.
type ListAuditInput struct {
	Clients    []string `json:"clients,omitempty" jsonschema:"Only calls by these clients (token names, or agent:<name>)."`
	Tools      []string `json:"tools,omitempty" jsonschema:"Only calls of these operations."`
	Outcomes   []string `json:"outcomes,omitempty" jsonschema:"Only these outcomes: ok, error, denied."`
	Transports []string `json:"transports,omitempty" jsonschema:"Only these transports: mcp, http, agent."`
	Run        string   `json:"run,omitempty" jsonschema:"Only calls of this agent run."`
	After      string   `json:"after,omitempty" jsonschema:"Only calls after this time (RFC 3339, a local time, or a date for its start)."`
	Before     string   `json:"before,omitempty" jsonschema:"Only calls before this time (same forms)."`
	Limit      int      `json:"limit,omitempty" jsonschema:"Maximum entries, 1 to 500. Default 100."`
	connector.Page
}

// ListAuditOutput is the output of system_list_audit.
type ListAuditOutput struct {
	Entries []AuditEntry `json:"entries" jsonschema:"Calls, newest first."`
	connector.NextPage
}

// ListDevicesInput is the input of system_list_devices.
type ListDevicesInput struct{}

// ListDevicesOutput is the output of system_list_devices.
type ListDevicesOutput struct {
	Devices []auth.PairedDevice `json:"devices" jsonschema:"Paired devices, oldest first."`
}

// CreatePairingCodeInput is the input of system_create_pairing_code.
type CreatePairingCodeInput struct{}

// CreatePairingCodeOutput is the output of system_create_pairing_code.
type CreatePairingCodeOutput struct {
	Code      string `json:"code" jsonschema:"The one-time code. It works once; a newer code replaces it."`
	Link      string `json:"link" jsonschema:"The pairing link (middlebird://pair?server=…&code=…) to show as a QR code or paste into the app."`
	ServerURL string `json:"server_url" jsonschema:"The address in the link: public_url from config.yaml, else the local listen address."`
	ExpiresAt string `json:"expires_at" jsonschema:"When the code stops working, RFC 3339 in UTC."`
}

// RevokeDeviceInput is the input of system_revoke_device.
type RevokeDeviceInput struct {
	DeviceID string `json:"device_id" jsonschema:"The device to sign out, from system_list_devices."`
}

// RevokeDeviceOutput is the output of system_revoke_device.
type RevokeDeviceOutput struct {
	Device auth.PairedDevice `json:"device" jsonschema:"The device that was signed out."`
}

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	return []api.Operation{
		api.New(api.Spec{
			Name:  "system_get_status",
			Route: "GET /v1/system/status",
			Title: "Get Middlebird's status",
			Description: "Returns Middlebird's version, when it started, and every connector with its state (ok, degraded, down), why, and its operations. " +
				"Account-level detail (which mailbox, which login) is in each domain's accounts tool, e.g. inbox_list_accounts.",
			Effect: api.Read(false),
			Scope:  ScopeRead,
		}, c.getStatus),
		api.New(api.Spec{
			Name:  "system_list_audit",
			Route: "GET /v1/system/audit",
			Title: "List audit log entries",
			Description: "Lists calls made through Middlebird, newest first: who called which operation with which arguments (secrets redacted), how it ended and how long it took. " +
				"Filter by clients, tools, outcomes, transports (mcp, http, agent), an agent run, or a time window. Reads Middlebird's local audit log.",
			Effect: api.Read(false),
			Input: api.Schema[ListAuditInput](api.Refine(api.Bounds("limit", 1, 500, 100),
				api.Enum("outcomes", audit.OutcomeOK, audit.OutcomeError, audit.OutcomeDenied),
				api.Enum("transports", api.TransportMCP, api.TransportHTTP, api.TransportAgent))),
			Scope: ScopeRead,
		}, c.listAudit),
		api.New(api.Spec{
			Name:  "system_list_devices",
			Route: "GET /v1/system/devices",
			Title: "List paired devices",
			Description: "Lists the desktop and mobile apps paired with Middlebird: each one's ID, name, platform and when it was paired. " +
				"Each has a token of its own, so the audit log names it (client device-<name>).",
			Effect: api.Read(false),
			Scope:  ScopeRead,
		}, c.listDevices),
		api.New(api.Spec{
			Name:  "system_create_pairing_code",
			Route: "POST /v1/system/pairing-codes",
			Title: "Create a pairing code",
			Description: "Creates a one-time code that pairs a client with Middlebird, valid for " + auth.CodeTTL.String() + ", and its pairing link to show as a QR code. " +
				"The app redeems it at POST /v1/pair for a token with every scope, so only give the link to the user's own device. " +
				"There is one pending code at a time: requesting a new code replaces it.",
			Effect:  api.WriteLocal(false, false),
			Scope:   ScopeAdmin,
			NoAgent: true,
		}, c.createPairingCode),
		api.New(api.Spec{
			Name:  "system_revoke_device",
			Route: "DELETE /v1/system/devices/{device_id}",
			Title: "Sign a device out",
			Description: "Revokes a paired device's token, so the app is signed out at its next request and has to pair again. " +
				"Fails with not_found for an unknown ID or a token that is not a device's (manage those with `middlebird token`).",
			Effect:  api.WriteLocal(true, true),
			Input:   api.Schema[RevokeDeviceInput](api.Required("device_id")),
			Scope:   ScopeAdmin,
			NoAgent: true,
		}, c.revokeDevice),
	}
}

func (c *Connector) store() (*auth.Store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		return nil, api.Unavailable("the system connector has not started")
	}
	return c.tokens, nil
}

func (c *Connector) listDevices(context.Context, ListDevicesInput) (ListDevicesOutput, string, error) {
	s, err := c.store()
	if err != nil {
		return ListDevicesOutput{}, "", err
	}
	ts, err := s.Devices()
	if err != nil {
		return ListDevicesOutput{}, "", err
	}
	out := ListDevicesOutput{Devices: make([]auth.PairedDevice, len(ts))}
	for i, t := range ts {
		out.Devices[i] = t.PairedDevice()
	}
	return out, "", nil
}

func (c *Connector) createPairingCode(context.Context, CreatePairingCodeInput) (CreatePairingCodeOutput, string, error) {
	if _, err := c.store(); err != nil {
		return CreatePairingCodeOutput{}, "", err
	}
	c.mu.Lock()
	dir, server := c.dataDir, c.serverURL
	c.mu.Unlock()
	code, exp, err := auth.NewCode(dir)
	if err != nil {
		return CreatePairingCodeOutput{}, "", err
	}
	link := auth.PairingLink(server, code)
	return CreatePairingCodeOutput{Code: code, Link: link, ServerURL: server, ExpiresAt: connector.RFC3339(exp)},
		"Open " + link + " on the device (scan it as a QR code in the mobile app, or paste it into the desktop app) before " + connector.RFC3339(exp) + ".", nil
}

func (c *Connector) revokeDevice(_ context.Context, in RevokeDeviceInput) (RevokeDeviceOutput, string, error) {
	s, err := c.store()
	if err != nil {
		return RevokeDeviceOutput{}, "", err
	}
	t, err := s.RevokeDevice(in.DeviceID)
	if errors.Is(err, auth.ErrNotFound) {
		return RevokeDeviceOutput{}, "", api.NotFound("no paired device %q; see system_list_devices", in.DeviceID)
	}
	if err != nil {
		return RevokeDeviceOutput{}, "", err
	}
	return RevokeDeviceOutput{Device: t.PairedDevice()}, "", nil
}

func (c *Connector) getStatus(ctx context.Context, _ GetStatusInput) (GetStatusOutput, string, error) {
	c.mu.Lock()
	started := c.started
	c.mu.Unlock()
	health := c.reg.Health(ctx)
	out := GetStatusOutput{Version: version.String(), StartedAt: connector.RFC3339(started), Status: string(connector.Overall(health)), Connectors: []ConnectorStatus{}}
	for _, k := range c.reg.All() {
		m, h := k.Manifest(), health[k.Manifest().ID]
		cs := ConnectorStatus{ID: m.ID, Title: m.Title, Description: m.Description, Version: m.Version, Status: string(h.Status), Detail: h.Detail, Tools: []string{}}
		for _, op := range k.Operations() {
			cs.Tools = append(cs.Tools, op.Name)
		}
		out.Connectors = append(out.Connectors, cs)
	}
	return out, "", nil
}

func (c *Connector) listAudit(_ context.Context, in ListAuditInput) (ListAuditOutput, string, error) {
	c.mu.Lock()
	dir := c.dataDir
	c.mu.Unlock()
	after, before, err := connector.ParseWindow(in.After, in.Before, connector.UserZone())
	if err != nil {
		return ListAuditOutput{}, "", api.Classify(api.KindInvalid, err)
	}
	es, next, err := audit.Read(dir, audit.Query{Clients: in.Clients, Tools: in.Tools, Outcomes: in.Outcomes, Transports: in.Transports, Run: in.Run,
		After: after, Before: before, Limit: in.Limit, Cursor: in.Cursor})
	if err != nil {
		return ListAuditOutput{}, "", connector.CursorError(err, audit.ErrBadCursor)
	}
	out := ListAuditOutput{Entries: make([]AuditEntry, len(es)), NextPage: connector.NextPage{NextCursor: next}}
	for i, e := range es {
		out.Entries[i] = AuditEntry{Time: connector.RFC3339(e.Time), Client: e.Client, Connector: e.Connector, Transport: e.Transport, Method: e.Method,
			Tool: e.Tool, Resource: e.Resource, Args: e.Args, Outcome: e.Outcome, Error: e.Error, DurationMS: e.DurationMS, Run: e.Run}
	}
	return out, "", nil
}

// Changes implements connector.Changer: a hash of every connector's state
// and of the paired devices, so clients see a source go degraded or
// recover and a device pair. (The audit log is left out: a client's own
// refetch would change it.)
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	health := c.reg.Health(ctx)
	h := fnv.New64a()
	for _, k := range c.reg.All() {
		x := health[k.Manifest().ID]
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x01", k.Manifest().ID, x.Status, x.Detail)
	}
	if s, err := c.store(); err == nil {
		ds, _ := s.Devices()
		for _, d := range ds {
			_, _ = fmt.Fprintf(h, "%s\x02", d.ID)
		}
	}
	return int64(h.Sum64()), nil // #nosec G115 -- a hash, compared for equality only
}
