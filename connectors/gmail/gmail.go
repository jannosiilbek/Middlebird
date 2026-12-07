// Package gmail connects Middlebird to the user's Gmail accounts through the
// official Gmail API (google.golang.org/api/gmail/v1), with OAuth 2.0 on a
// Desktop client the user provides (`middlebird gmail setup`, which can reuse
// gog's) and one browser login per account (`middlebird gmail login --alias`).
//
// One connector holds several accounts. For each, Middlebird backfills the sync
// window (default: the last 30 days) newest to oldest into a local index of
// headers and plain-text bodies, resumably, then follows changes with the
// Gmail history API about every 45 seconds. HTML bodies and attachment files
// are never stored; get_message fetches HTML or the raw source live when
// asked. The write tools send, draft, label, archive and trash through the
// same API (gmail.modify allows all of it, but never permanent deletion).
package gmail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "gmail"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead gives access to the email_* read tools, next to email:read.
	ScopeRead = "gmail:read"

	defaultWindowDays = 30

	// accountPoll is how often the connector looks for new or removed logins
	// and sync window changes.
	accountPoll = 15 * time.Second
	// historyPoll is how often each mailbox is checked for changes.
	historyPoll = 45 * time.Second
	// labelRefresh is how often each account's label list is reloaded.
	labelRefresh = 10 * time.Minute
	// fetchWorkers is how many messages.get calls run at once per account.
	fetchWorkers = 2
)

// Connector implements connector.Connector.
type Connector struct {
	connector.SourceOnly

	log     *slog.Logger
	dir     string
	lock    *flock.Lock
	secrets secrets.Store
	store   *email.Store
	tools   *email.ToolsConfig
	write   *email.WriteConfig

	// newAPI builds the API client of an account; tests replace it.
	newAPI func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (api, error)
	now    func() time.Time
	poll   time.Duration
	every  time.Duration
	only   string // when set, run only this account (foreground sync)
	pool   *google.Pool[*conn]
}

// New returns the Gmail connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default(), newAPI: newGmailAPI, now: clock.Now, poll: accountPoll, every: historyPoll}
	c.tools = &email.ToolsConfig{
		Lists: mailboxLists{c}, Network: ID,
		Title:        "Gmail",
		LoginCommand: google.LoginCommand("<name>"),
		Status:       c.accountStatus,
		ServerQueryHelp: "Gmail search operators such as from:ann@example.com, to:, subject:, label:clients, is:unread, is:starred, " +
			"has:attachment, filename:pdf, after:2026/01/31, before:, older_than:1y, newer_than:7d, in:anywhere, and quoted \"exact phrases\".",
		ServerSearch: c.serverSearch,
		FetchThread:  c.fetchThread,
		FetchExtras:  c.fetchExtras,
		ThreadURL:    threadURL,
	}
	c.write = &email.WriteConfig{
		MaxAttachmentBytes: maxAttachmentBytes,
		Mailer:             mailer{c}, Now: func() time.Time { return c.now() },
	}
	return c
}

// UseFakes makes each account's mailbox the fake that fakes returns for
// its alias instead of Google's Gmail API (Middlebird's simulator). It returns c.
func (c *Connector) UseFakes(fakes func(alias string) *Fake) *Connector {
	c.newAPI = func(_ context.Context, a google.Account, _ *http.Client, _ *connector.Pacer) (api, error) {
		return fakes(a.Alias), nil
	}
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Gmail",
		Version: Version,
		Description: "The user's Gmail mailboxes (one or more accounts): a local index of headers and plain-text bodies, synced through the official Gmail API, " +
			"and sending and organizing mail as the user. Its mail is used through the inbox_* and email_* tools.",
		Capabilities: []string{"email_source", "read", "write"},
	}
}

// Start opens the local stores and starts syncing every logged-in account in
// the background. Logins made later are picked up within 15 seconds.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log, c.secrets = env.Logger, env.Secrets
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.startLoop()
	return nil
}

func (c *Connector) startLoop() {
	c.pool = &google.Pool[*conn]{
		Source: ID, Product: "Gmail", Scope: google.ScopeGmail, Secrets: c.secrets, Log: c.log, Pace: pace, Poll: c.poll, Every: c.every, Only: c.only,
		NoAccount: "no Gmail account logged in: run `" + google.LoginCommand("<name>") + "`",
		Connect: func(ctx context.Context, a google.Account, hc *http.Client, p *connector.Pacer) (*conn, error) {
			cl, err := c.newAPI(ctx, a, hc, p)
			return &conn{client: cl}, err
		},
		Run: c.runAccount,
		// The state is kept in the index too, for `middlebird gmail status`.
		OnStatus: func(m *mailbox, state, detail string) {
			if s := c.store; s != nil {
				_ = s.SetSyncStatus(context.Background(), m.ID, state, detail)
			}
		},
	}
	c.pool.Start()
	messaging.Networks.Register(email.Network(c.tools, c.write))
}

// ErrLocked means another Middlebird process holds the Gmail connector's data.
var ErrLocked = errors.New("the Gmail connector is in use by another middlebird process (`middlebird serve` or `middlebird gmail sync`)")

func (c *Connector) open(ctx context.Context, dir string) error {
	c.dir = dir
	lock, err := flock.AcquireDir(dir, ErrLocked)
	if err != nil {
		return err
	}
	c.lock = lock
	if c.store, err = email.Open(ctx, dir, ID); err != nil {
		c.release()
		return err
	}
	c.tools.Store = c.store
	c.write.ForbiddenDir = sqlindex.DataDirOf(dir)
	return nil
}

// Stop stops syncing and closes the stores.
func (c *Connector) Stop(context.Context) error {
	c.pool.Stop()
	c.release()
	return nil
}

func (c *Connector) release() {
	messaging.Networks.Unregister(email.Network(c.tools, c.write))
	if c.store != nil {
		_ = c.store.Close()
		c.store = nil
		c.tools.Store = nil
	}
	c.lock.Release()
	c.lock = nil
}

// mailbox returns the running account with alias, or nil.
func (c *Connector) mailbox(alias string) *mailbox {
	if c.pool == nil {
		return nil
	}
	return c.pool.Get(alias)
}

// accountStatus implements email.ToolsConfig.Status.
func (c *Connector) accountStatus(ctx context.Context, a email.Account) email.AccountStatus {
	out, _ := c.recorded(ctx, a)
	if m := c.mailbox(a.Alias); m != nil {
		out.State, out.Detail = m.Status()
		return out
	}
	problem := ""
	if c.pool != nil {
		problem = c.pool.Problem()
	}
	return notRunning(out, a, problem)
}

// recorded is an account's sync state as last stored, by whichever
// process synced it; ok is false before its first sync.
func (c *Connector) recorded(ctx context.Context, a email.Account) (out email.AccountStatus, ok bool) {
	s, ok, _ := c.get(ctx, a.ID)
	if ok {
		out.State, out.Detail = s.State, s.Detail
		out.WindowSince = sqlindex.FromMS(s.WindowSince)
		out.BackfillComplete = s.Complete() && !s.Resync
		out.LastCheckedAt = s.LastChecked
	}
	return out, ok
}

// notRunning is the state of an account no mailbox syncs: problem, when
// Middlebird cannot sync any account, or not logged in.
func notRunning(out email.AccountStatus, a email.Account, problem string) email.AccountStatus {
	if problem != "" {
		out.State, out.Detail = email.AccountError, problem
		return out
	}
	out.State = email.AccountRemoved
	out.Detail = fmt.Sprintf("Not logged in; the index keeps what was synced. The user can run `%s`.", google.LoginCommand(a.Alias))
	return out
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health { return c.pool.Health() }

// Provider returns what the email connector needs to serve the email_*
// tools for Gmail.
func (c *Connector) Provider() (*email.ToolsConfig, *email.WriteConfig) { return c.tools, c.write }

// Mail handles are gmail:<address> (see email.Rules).
func init() { messaging.RegisterNetwork(ID, email.Rules) }

// threadURL opens a thread in Gmail, signed in as its mailbox.
func threadURL(a email.Account, nativeThreadID string) string {
	return "https://mail.google.com/mail/u/?authuser=" + url.QueryEscape(a.Address) + "#all/" + nativeThreadID
}
