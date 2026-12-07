// Package email is Middlebird's set of email_* tools: what only email has (new
// mail and forwards, drafts, labels, read and archive state, unsubscribing,
// the provider's own search and a message's HTML or raw source). Reading and
// answering mail goes through the inbox_* tools like every other network.
// It owns no data source: the provider connectors keep the mail
// index and talk to the provider, and this connector serves their tools
// under the domain's name, as todo and calendar do for theirs.
//
// A tool needs email:<access>, or the provider's own scope for that access
// (gmail:read, gmail:write, gmail:send).
package email

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
)

const (
	// ID is the connector ID.
	ID = email.ToolPrefix
	// Version is the connector version.
	Version = "0.1.0"
)

// Provider is an email provider's tool configuration, as its connector
// exposes it.
type Provider interface {
	Provider() (*email.ToolsConfig, *email.WriteConfig)
}

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	tools   *email.ToolsConfig
	write   *email.WriteConfig
	writers []email.MailWriter
}

// New serves the original provider and any additional mailbox writers.
func New(p Provider, writers ...email.MailWriter) *Connector {
	c := &Connector{writers: writers}
	c.tools, c.write = p.Provider()
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Email",
		Version: Version,
		Description: "Compose mail and change read state in Gmail and Outlook. Gmail also supports forwards, drafts, labels, star, archive and trash, unsubscribe, " +
			"Gmail's own search, and HTML or raw source. Read and answer mail with the inbox_* tools.",
		Capabilities: []string{"tools", "read", "write"},
	}
}

// Start implements connector.Connector. The provider connectors do the work.
func (c *Connector) Start(context.Context, connector.Env) error { return nil }

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error { return nil }

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	if err := c.tools.Ready(); err != nil {
		for _, p := range c.writers {
			if p.MailWritesReady("send") || p.MailWritesReady("write") {
				return connector.Health{Status: connector.StatusOK, Detail: "Mailbox writes available for " + p.MailNetwork() + ". Gmail-specific tools are unavailable."}
			}
		}
		return connector.Health{Status: connector.StatusDown, Detail: err.Error()}
	}
	return connector.Health{Status: connector.StatusOK}
}

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	return email.ConnectorOperations(c.tools, c.write, c.writers...)
}
