// Package echo is Middlebird's reference connector. It talks to no external
// system; it exists to prove the gateway end to end (auth, scopes, audit,
// transports) and to show how a connector declares well-documented tools.
package echo

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// ID is the connector ID.
	ID = "echo"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead is required for every echo tool and resource.
	ScopeRead = "echo:read"
	// InfoURI is the connector's info resource.
	InfoURI = "middlebird://echo/info"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	now func() time.Time
}

// New returns the echo connector.
func New() *Connector { return &Connector{now: time.Now} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:           ID,
		Title:        "Echo",
		Version:      Version,
		Description:  "Diagnostic connector with no external data source. Use it to check that the Middlebird connection, authentication and scopes work.",
		Capabilities: []string{"tools", "resources"},
	}
}

// Start implements connector.Connector.
func (c *Connector) Start(context.Context, connector.Env) error { return nil }

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error { return nil }

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	return connector.Health{Status: connector.StatusOK}
}

// TextInput is the input of the echo tool.
type TextInput struct {
	Text string `json:"text" jsonschema:"The text to send back unchanged. Any UTF-8 string up to 10000 characters."`
}

// TextOutput is the output of the echo tool.
type TextOutput struct {
	Text       string `json:"text" jsonschema:"The input text, unchanged."`
	Characters int    `json:"characters" jsonschema:"Number of Unicode characters (code points) in text."`
}

// ServerTimeInput is the input of the echo_server_time tool.
type ServerTimeInput struct {
	Timezone string `json:"timezone,omitempty" jsonschema:"Optional IANA time zone name such as Europe/Tallinn or UTC. Defaults to the time zone of the machine running Middlebird."`
}

// ServerTimeOutput is the output of the echo_server_time tool.
type ServerTimeOutput struct {
	Time     string `json:"time" jsonschema:"Current time in RFC 3339 format with the UTC offset of the requested time zone, e.g. 2026-10-24T14:05:00+03:00."`
	Timezone string `json:"timezone" jsonschema:"IANA name of the time zone used for time."`
	Unix     int64  `json:"unix" jsonschema:"Current time as seconds since the Unix epoch (time zone independent)."`
}

const maxEchoChars = 10000

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	return []api.Operation{
		api.New(api.Spec{
			Name:  "echo",
			Route: "GET /v1/echo",
			Title: "Echo text",
			Description: "Returns the given text unchanged, together with its length in characters. " +
				"Use it to verify that the Middlebird connection works and that your token is authorised; it has no side effects. " +
				"Fails if text is longer than 10000 characters.",
			Effect:  api.Read(false),
			Scope:   ScopeRead,
			NoAgent: true,
		}, c.echo),
		api.New(api.Spec{
			Name:  "echo_server_time",
			Route: "GET /v1/echo/time",
			Title: "Get server time",
			Description: "Returns the current time on the machine running Middlebird, as RFC 3339 and as a Unix timestamp. " +
				"Pass an IANA time zone (for example Europe/Tallinn) to get the time in that zone; otherwise the machine's local zone is used. " +
				"Fails with a clear message if the time zone name is unknown.",
			Effect:  api.Read(false),
			Scope:   ScopeRead,
			NoAgent: true,
		}, c.serverTime),
	}
}

func (c *Connector) echo(_ context.Context, in TextInput) (TextOutput, string, error) {
	n := utf8.RuneCountInString(in.Text)
	if n > maxEchoChars {
		return TextOutput{}, "", api.Invalid("text is %d characters long; the maximum is %d", n, maxEchoChars)
	}
	out := TextOutput{Text: in.Text, Characters: n}
	// Not connector.Text: the text comes back unchanged, trailing newlines too.
	return out, in.Text, nil
}

func (c *Connector) serverTime(_ context.Context, in ServerTimeInput) (ServerTimeOutput, string, error) {
	loc := time.Local
	if in.Timezone != "" {
		l, err := time.LoadLocation(in.Timezone)
		if err != nil {
			return ServerTimeOutput{}, "", api.Invalid("unknown time zone %q: use an IANA name such as Europe/Tallinn or UTC", in.Timezone)
		}
		loc = l
	}
	now := c.now().In(loc)
	out := ServerTimeOutput{Time: now.Format(time.RFC3339), Timezone: loc.String(), Unix: now.Unix()}
	return out, connector.Text(fmt.Sprintf("%s (%s)", out.Time, out.Timezone)), nil
}

// Resources implements connector.Connector, overriding NoResources.
func (c *Connector) Resources() []connector.Resource {
	return []connector.Resource{{
		Def: &mcp.Resource{
			URI:         InfoURI,
			Name:        "echo_info",
			Title:       "Echo connector info",
			Description: "JSON description of the echo connector: its ID, version, the tools it offers and the scope they require.",
			MIMEType:    "application/json",
		},
		Scope:   ScopeRead,
		Handler: c.readInfo,
	}}
}

func (c *Connector) readInfo(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	m := c.Manifest()
	var tools []string
	for _, t := range c.Operations() {
		tools = append(tools, t.Name)
	}
	return connector.JSONResource(InfoURI, map[string]any{
		"id":          m.ID,
		"title":       m.Title,
		"version":     m.Version,
		"description": m.Description,
		"tools":       tools,
		"scope":       ScopeRead,
	})
}
