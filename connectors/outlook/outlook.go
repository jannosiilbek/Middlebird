// Package outlook syncs Microsoft-hosted mail via delegated Microsoft Graph access.
package outlook

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// ID names the provider in account, thread and message IDs.
const ID = "outlook"

const pollInterval = 45 * time.Second

var errBusy = errors.New("stop the Middlebird service before changing Outlook account data")

func init() { messaging.RegisterNetwork(ID, email.Rules) }

// Connector owns the registered mailboxes for one service lifetime.
type Connector struct {
	connector.NoResources
	store *email.Store
	lock  *flock.Lock
	boxes map[string]*mailbox
}

type mailbox struct {
	account Account
	client  *graphClient
	worker  connector.Background
	mu      sync.RWMutex
	status  messaging.AccountStatus
}

// New constructs the Outlook provider without accessing accounts or the network.
func New() *Connector { return &Connector{} }

// Manifest describes Outlook's public surface.
func (*Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID: ID, Version: "0.1.0", Title: "Outlook",
		Description:  "Send Outlook mail and mark messages read or unread.",
		Capabilities: []string{"tools", "email_source", "read", "write"},
		Instructions: "Use inbox_list_accounts to select an outlook:<alias> mailbox. Use inbox_search and inbox_get_messages to find and read indexed mail. Sending requires Mail.Send at login and a Middlebird send scope. Graph acceptance is asynchronous.",
	}
}

// Start takes a snapshot of the configured logins. A service restart picks up
// account or permission changes. Each mailbox syncs and backs off independently.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	lock, err := flock.AcquireDir(env.DataDir, errBusy)
	if err != nil {
		return err
	}
	accounts, err := Accounts(env.DataDir, env.Secrets)
	if err != nil || len(accounts) == 0 {
		lock.Release()
		return err
	}
	c.lock = lock
	c.store, err = email.Open(ctx, env.DataDir, ID)
	if err != nil {
		c.lock.Release()
		return err
	}
	c.boxes = make(map[string]*mailbox, len(accounts))
	for _, a := range accounts {
		if err := c.store.PutAccount(ctx, a.indexAccount()); err != nil {
			_ = c.store.Close()
			c.store, c.boxes = nil, nil
			c.lock.Release()
			return err
		}
		hc, clientErr := AuthorizedClient(ctx, env.DataDir, env.Secrets, a)
		box := &mailbox{account: a, status: messaging.AccountStatus{
			ID: email.AccountID(ID, a.Alias), Alias: a.Alias, Name: a.Email,
			Handle: messaging.EmailHandle(ID, a.Email), State: sources.AccountStarting,
			Sync: "Inbox and Sent Items; initial window is 30 days.",
		}}
		if a.Send {
			box.status.SendAs = []string{a.Email}
		}
		if clientErr != nil {
			box.status.State, box.status.Detail = sources.AccountAuthError, "Reauthorize the mailbox and restart Middlebird."
		} else {
			box.client = newGraphClient(hc)
		}
		c.boxes[a.Alias] = box
	}
	messaging.Networks.Register(c.network())
	for _, box := range c.boxes {
		if box.client != nil {
			box.worker.Go(ctx, func(ctx context.Context) { c.follow(ctx, box) })
		}
	}
	return nil
}

func (a Account) indexAccount() email.Account {
	return email.Account{ID: email.AccountID(ID, a.Alias), Network: ID, Alias: a.Alias, Address: a.Email}
}

func (c *Connector) follow(ctx context.Context, box *mailbox) {
	a := box.account
	account := a.indexAccount()
	backoff := connector.Backoff{First: pollInterval, Max: 15 * time.Minute}
	for ctx.Err() == nil {
		complete, err := syncMailbox(ctx, c.store, account, a.Owner, box.client)
		if ctx.Err() != nil {
			return
		}
		delay := pollInterval
		box.mu.Lock()
		if err == nil {
			backoff.Reset()
			box.status.State, box.status.Detail = sources.AccountOK, ""
			box.status.SyncComplete = complete
			box.status.LastSyncedAt = clock.Now()
		} else {
			delay = backoff.Next()
			box.status.State, box.status.Detail = sources.AccountError, "Mailbox sync paused; Middlebird will retry from its checkpoint."
			var upstream *graphHTTPError
			if errors.As(err, &upstream) && (upstream.Status == 401 || upstream.Status == 403) {
				box.status.State, box.status.Detail = sources.AccountAuthError, "Check Microsoft mailbox consent, then log in again and restart Middlebird."
			}
			if limit, ok := connector.AsLimited(err); ok {
				delay = max(delay, clock.Until(limit.Until))
			}
		}
		box.mu.Unlock()
		if !clock.Sleep(ctx, delay) {
			return
		}
	}
}

func (c *Connector) account(_ context.Context, alias string) (Account, *graphClient, error) {
	box := c.boxes[alias]
	if box == nil {
		return Account{}, nil, api.NotFound("unknown Outlook account %q", alias)
	}
	if box.client == nil {
		return Account{}, nil, api.Precondition("reauthorize the Outlook account and restart Middlebird")
	}
	return box.account, box.client, nil
}

func (c *Connector) statuses(ctx context.Context) ([]messaging.AccountStatus, error) {
	var stats map[string]messaging.IndexSummary
	if c.store != nil {
		var err error
		stats, err = c.store.Index().AccountSummaries(ctx, ID)
		if err != nil {
			return nil, err
		}
	}
	out := make([]messaging.AccountStatus, 0, len(c.boxes))
	for _, alias := range slices.Sorted(maps.Keys(c.boxes)) {
		b := c.boxes[alias]
		b.mu.RLock()
		st := b.status
		b.mu.RUnlock()
		st.Index = stats[st.ID]
		out = append(out, st)
	}
	return out, nil
}

// Stop drains each worker before closing the shared index.
func (c *Connector) Stop(context.Context) error {
	if c.store == nil {
		return nil
	}
	messaging.Networks.Unregister(c.network())
	for _, box := range c.boxes {
		box.worker.Stop()
	}
	err := c.store.Close()
	c.store, c.boxes = nil, nil
	c.lock.Release()
	return err
}

// Health reports the account workers' last sync result.
func (c *Connector) Health(context.Context) connector.Health {
	if len(c.boxes) == 0 {
		return connector.Health{Status: connector.StatusOK, Detail: "No Outlook accounts configured."}
	}
	states := make([]sources.AccountStatus, 0, len(c.boxes))
	for _, box := range c.boxes {
		box.mu.RLock()
		states = append(states, sources.AccountStatus{Account: sources.Account{Alias: box.account.Alias}, State: box.status.State, Detail: box.status.Detail})
		box.mu.RUnlock()
	}
	return sources.HealthOf(states, "")
}

// Disconnect removes the local grant and the mailbox's indexed messages.
// Holding the service lock prevents a worker from restoring purged mail.
func Disconnect(ctx context.Context, dir string, s secrets.Store, alias string) error {
	if !email.ValidAlias(alias) {
		return fmt.Errorf("invalid Outlook alias %q", alias)
	}
	lock, err := flock.AcquireDir(dir, errBusy)
	if err != nil {
		return err
	}
	defer lock.Release()
	if err = Logout(dir, s, alias); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	store, err := email.Open(ctx, dir, ID)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	return store.RemoveAccount(ctx, email.AccountID(ID, alias))
}
