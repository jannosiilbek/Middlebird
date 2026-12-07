// Package applecontacts brings the macOS address book (Contacts) into
// Middlebird: every account Contacts syncs (iCloud, Google, Exchange, On My Mac)
// is a contacts account, and its cards are kept in the shared index, where
// they join the chat and email handles that carry their numbers and
// addresses (see package contacts). It reads the address-book files
// directly, which Full Disk Access for Middlebird covers, re-reading them every
// few minutes. It has no tools of its own; the contacts_* tools use it.
package applecontacts

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/addressbook"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/contacts"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "applecontacts"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead lets the contacts tools read Apple Contacts.
	ScopeRead = "applecontacts:read"

	// syncEvery is how often the address book is read again.
	syncEvery = 5 * time.Minute
)

// Connector implements connector.Connector and contacts.Source.
type Connector struct {
	connector.SourceOnly

	log   *slog.Logger
	store *messaging.Store
	// home is the user's home directory; tests set it.
	home  string
	every time.Duration
	bg    connector.Background

	mu sync.Mutex
	// status is each account's state, in file order; problem is set when
	// no address book can be read at all.
	status  []sources.AccountStatus
	problem string
}

// New returns the Apple Contacts connector. It does nothing until Start.
func New() *Connector { return &Connector{log: slog.Default(), every: syncEvery} }

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Apple Contacts",
		Version: Version,
		Description: "The user's macOS address book (every account Contacts syncs: iCloud, Google, Exchange, On My Mac), read-only. " +
			"Its cards are used through the contacts_* tools.",
		Capabilities: []string{"contacts_source", "read"},
	}
}

// Start opens the shared index, registers the source and reads the
// address book in the background.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	if c.home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		c.home = h
	}
	return contacts.Lifecycle.Start(ctx, env.DataDir, c, &c.store, func() { c.bg.Go(context.Background(), c.run) })
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	return contacts.Lifecycle.Stop(c, &c.store, c.bg.Stop)
}

// Health implements connector.Connector.
func (c *Connector) Health(ctx context.Context) connector.Health {
	c.mu.Lock()
	problem := c.problem
	c.mu.Unlock()
	h := sources.HealthOf(c.Status(ctx), problem)
	if problem != "" && h.Status == connector.StatusOK {
		h = connector.Health{Status: connector.StatusDegraded, Detail: problem}
	}
	return h
}

// Name implements contacts.Source.
func (c *Connector) Name() string { return ID }

// Title implements contacts.Source.
func (c *Connector) Title() string { return "Apple Contacts" }

// Status implements contacts.Source.
func (c *Connector) Status(context.Context) []sources.AccountStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.status)
}

func (c *Connector) run(ctx context.Context) {
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		if err := c.sync(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("reading the address book failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sync reads every address book and replaces each one's cards that was
// read. An account that cannot be read keeps its cards from before, and
// accounts that are gone are removed only when every account was read.
func (c *Connector) sync(ctx context.Context) error {
	files, err := addressbook.Accounts(ctx, c.home)
	if err != nil || len(files) == 0 {
		c.mu.Lock()
		c.problem = "no address book is readable; give Middlebird Full Disk Access in System Settings → Privacy & Security"
		if err != nil {
			c.problem = fmt.Sprintf("the address books cannot be listed (%v); give Middlebird Full Disk Access in System Settings → Privacy & Security", err)
		}
		c.mu.Unlock()
		return nil
	}
	now := time.Now()
	var sts []sources.AccountStatus
	var keep []string
	failed := false
	for _, f := range files {
		a := sources.Account{ID: sources.AccountID(ID, f.ID), Source: ID, Alias: f.ID}
		book, err := addressbook.Read(ctx, f)
		if err != nil {
			failed = true
			sts = append(sts, sources.AccountStatus{Account: c.known(a), State: sources.AccountError,
				Detail: fmt.Sprintf("Could not read this address book (%v); its cards from the last read are kept. Middlebird retries.", err)})
			continue
		}
		a.Name = accountName(f, book)
		keep = append(keep, a.ID)
		if err := c.store.Batch(ctx, func(b *messaging.Batch) error {
			if err := b.PutContactAccount(ctx, a); err != nil {
				return err
			}
			return b.SetContactCards(ctx, a.ID, book.Cards)
		}); err != nil {
			return err
		}
		sts = append(sts, sources.AccountStatus{Account: a, State: sources.AccountOK,
			Detail: fmt.Sprintf("%d card(s) with a phone number or email.", len(book.Cards)), LastSyncedAt: now})
	}
	if !failed {
		if err := c.store.Batch(ctx, func(b *messaging.Batch) error { return b.KeepContactAccounts(ctx, ID, keep) }); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.status, c.problem = sts, ""
	c.mu.Unlock()
	return nil
}

// known fills in an account's name from the last status, for an account
// that could not be read now.
func (c *Connector) known(a sources.Account) sources.Account {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, st := range c.status {
		if st.Account.ID == a.ID {
			return st.Account
		}
	}
	return a
}

// accountName is the name Contacts gives the account, else a description.
func accountName(f addressbook.Account, b addressbook.Book) string {
	switch {
	case b.Name != "":
		return b.Name
	case f.Name != "":
		return f.Name
	case f.ID == addressbook.LocalID:
		return "On My Mac"
	}
	return "Contacts account " + f.ID
}

// Photo implements contacts.Source: the card's image in its address book.
func (c *Connector) Photo(ctx context.Context, cardID string) ([]byte, error) {
	acct, id, ok := strings.Cut(strings.TrimPrefix(cardID, ID+":"), "/")
	if !ok {
		return nil, messaging.ErrNotFound
	}
	f, err := addressbook.Find(c.home, acct)
	if err != nil {
		return nil, err
	}
	return addressbook.Photo(ctx, f, id)
}
