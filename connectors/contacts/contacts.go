// Package contacts is Middlebird's one address book: every person the user
// knows, from Apple Contacts and Google Contacts cards and from everyone
// they message on any network or by email, merged into one contact per
// human (see messaging.RelinkPeople), with how much they talk and the
// conversations they share. It owns no data source: it reads the shared
// index that the contacts sources (applecontacts, gcontacts) and the
// messaging connectors write.
//
// Like todo, a token sees the read tools when it may read at least one
// contacts app (<source>:read) or holds contacts:read; cards are limited to
// the apps it may read, and a contact's handles and conversations to the
// networks it may read (<network>:read or inbox:read). Fixing how contacts
// are linked takes contacts:manage and changes only Middlebird's index.
package contacts

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/contacts"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

const (
	// ID is the connector ID.
	ID = "contacts"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants reading every contacts app through the contacts tools.
	ScopeRead = "contacts:read"
	// ScopeManage allows changing Middlebird's own contact data: how handles
	// and cards are linked into contacts, and their organisations.
	ScopeManage = "contacts:manage"
)

// domain is the contacts domain of the shared source plumbing.
var domain = contacts.Domain

// Connector implements connector.Connector.
type Connector struct {
	connector.NoResources

	store sources.Held[*messaging.Store]
}

// New returns the contacts connector.
func New() *Connector { return &Connector{} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Contacts",
		Version: Version,
		Description: "One address book of everyone the user knows: Apple and Google Contacts cards and every chat and email handle, one contact per person " +
			"with their phones, emails and handles on every network. Start with contacts_list_contacts query=… when the user names someone.",
		Capabilities: []string{"tools", "read"},
		Instructions: "contacts_list_contacts with query finds a contact by name (accents, case and small typos don't matter), phone in any format, email, @username, handle or contact ID; " +
			"without query it lists contacts, most recent contact first (sort messages or name), filtered by sources (contacts apps), networks, after/before last contact, automated and tier. " +
			"Listing shows contacts the user deals with (tier contact); people only seen in groups or in mail never answered are acquaintances, found by query or with tier all. " +
			"contacts_get_contact shows one contact in full: cards, handles per network with how each was linked, one-to-one chats, email threads and groups. " +
			"Read everything with a contact with inbox_get_messages contact=<contact ID>. " +
			"Handles and cards that share a phone number or email are one contact; possible_matches are only suggestions, so ask the user before merging them with contacts_link_contacts, " +
			"and split what the user says is not the same person. contacts_update_contact sets a contact's organisation when their card has none or the wrong one; contacts_get_photo returns their photo. contacts_list_accounts shows the contacts apps and whether each is connected. " +
			"Contact IDs (p_…) stay valid when contacts merge.",
	}
}

// Start implements connector.Connector. It opens the shared index.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	s, err := contacts.OpenFor(ctx, env.DataDir)
	if err != nil {
		return err
	}
	c.store.Set(s)
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return c.store.Close()
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	return domain.Health(c.store.Open())
}

func (c *Connector) open() (*messaging.Store, error) {
	return c.store.Get(domain.ErrNotOpen)
}

// Changes implements connector.Changer: the index's change sequence, as
// contacts show their latest messages.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	return c.store.Changes(ctx, domain.ErrNotOpen)
}
