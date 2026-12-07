// Package email is Middlebird's set of email_* tools: what only email has (new
// mail and forwards, drafts, labels, read and archive state, unsubscribing,
// the provider's own search and a message's HTML or raw source). Reading and
// answering mail goes through the inbox_* tools like every other network.
// It owns no data source: the provider connectors (Gmail) keep the mail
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

	tools *email.ToolsConfig
	write *email.WriteConfig
}

// New returns the email connector serving p's mail. Gmail is the only
// provider today; a second one needs the tools to pick a provider per call.
func New(p Provider) *Connector {
	c := &Connector{}
	c.tools, c.write = p.Provider()
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Email",
		Version: Version,
		Description: "What only email has, in Gmail: new mail and forwards, drafts, labels, read, star, archive and trash, unsubscribe, " +
			"Gmail's own search, and HTML or raw source. Read and answer mail with the inbox_* tools.",
		Capabilities: []string{"tools", "read", "write"},
		Instructions: "Mail is part of the inbox: inbox_list_accounts shows each account and how far it is synced, inbox_list_conversations and inbox_search find mail with chats, " +
			"labels=[...] on inbox_list_conversations filters by label, inbox_get_messages reads a thread, inbox_get_updates follows new mail and inbox_reply answers a thread. " +
			"These tools add what only email has. email_search_threads runs Gmail's own search over the whole mailbox, beyond the sync window. email_get_message adds a message's HTML or raw source, fetched live. " +
			"email_send_message sends new mail and forwards (scope email:send); when the user has not approved the exact email, or a reply needs its own recipients, save it with email_create_draft " +
			"(scope email:write) and send it later with email_send_draft. email_update_messages marks read, stars, archives, trashes and labels mail. " +
			"Attachments are described, never downloaded. Nothing is deleted for good except drafts with email_delete_draft.",
	}
}

// Start implements connector.Connector. The provider connectors do the work.
func (c *Connector) Start(context.Context, connector.Env) error { return nil }

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error { return nil }

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	if err := c.tools.Ready(); err != nil {
		return connector.Health{Status: connector.StatusDown, Detail: err.Error()}
	}
	return connector.Health{Status: connector.StatusOK}
}

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation { return email.ConnectorOperations(c.tools, c.write) }
