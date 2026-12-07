// Package contacts is the shared domain for address-book sources (macOS
// Contacts, Google Contacts): the Source interface the contacts tools list
// accounts through, the registry of running sources, and the Lifecycle
// that opens the index they write to.
//
// Contacts live in the shared messaging index, not in an index of their
// own: an address-book card is a handle there (see
// messaging.Batch.SetContactCards), so the linker joins it with the chat
// and email handles that carry its phone numbers and addresses, and a
// contact is a person of that index (p_…) with all of them. Card IDs are
// namespaced by source and account:
//
//	account  applecontacts:3F2A…  gcontacts:work
//	card     applecontacts:3F2A…/AB12  gcontacts:work/people/c123
package contacts

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Source is a running address-book source. The contacts tools only read:
// it names itself and its accounts and hands out cards' photos.
type Source interface {
	// Name is the source's ID namespace, e.g. "gcontacts".
	Name() string
	// Title is its display name, e.g. "Google Contacts".
	Title() string
	// Status reports every account the source has, with its sync state.
	Status(ctx context.Context) []sources.AccountStatus
	// Photo returns the photo of a card by its handle ID (see the package
	// doc), or messaging.ErrNotFound when the card has none.
	Photo(ctx context.Context, cardID string) ([]byte, error)
}

// SourceOrder is the order sources are listed in.
var SourceOrder = []string{"applecontacts", "gcontacts"}

// Registry holds the running sources; sources register in Start and
// unregister in Stop.
var Registry = &sources.Registry[Source]{Order: SourceOrder}

// Lifecycle starts and stops source connectors: it opens the shared index
// and registers them in Registry.
var Lifecycle = sources.Lifecycle[Source, *messaging.Store]{Registry: Registry, Open: OpenFor}

// OpenFor opens the shared index from a source connector's data dir.
func OpenFor(ctx context.Context, connectorDir string) (*messaging.Store, error) {
	return messaging.OpenIndex(ctx, sqlindex.DataDirOf(connectorDir))
}

// Domain is the contacts domain for the shared source plumbing: scopes,
// account listing, health and errors. Contacts span accounts, so their IDs
// are person IDs, not <account>/<native> item IDs; only card IDs are.
var Domain = &sources.Domain[Source]{
	ID: "contacts", Item: "contact", Collection: "card", App: "contacts app",
	Connectors: "Apple Contacts and Google Contacts", Sources: Registry, ErrNotFound: messaging.ErrNotFound,
}

// Indexed is the shared index as the Domain's account lister.
type Indexed struct{ *messaging.Store }

// Accounts implements sources.AccountLister.
func (i Indexed) Accounts(ctx context.Context) ([]sources.Account, error) {
	return i.ContactAccounts(ctx)
}
