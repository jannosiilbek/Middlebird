package google

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Pool runs one sync loop per Google account logged in to Middlebird, for a
// connector that serves one Google API (Gmail, Tasks, Calendar). It
// notices new, renewed and removed logins, keeps each account's state for
// Status and Health, backs off on errors and stops an account whose login
// lacks the API's scope until the user logs in again.
//
// An account either syncs periodically (Sync, every Every) or runs
// continuously (Run, restarted after errors).
//
// S is the connector's per-account state (its API client and sync
// bookkeeping), made by Connect when the account starts.
type Pool[S any] struct {
	// Source is the ID namespace, e.g. "gtasks".
	Source string
	// Product names the API to the user, e.g. "Google Tasks".
	Product string
	// Scope is the OAuth scope the API needs.
	Scope   string
	Secrets secrets.Store
	Log     *slog.Logger
	// Poll is how often logins are re-read; Every how often each account
	// syncs.
	Poll, Every time.Duration
	// Pace is how gently the API is called for one account (see
	// connector.Pace and google.Pace); each account gets its own Pacer.
	Pace connector.Pace
	// Connect makes an account's state, e.g. its API client, from the
	// account, its authorised HTTP client and its Pacer, which every call
	// of the client goes through (see Call).
	Connect func(ctx context.Context, a Account, hc *http.Client, p *connector.Pacer) (S, error)
	// Sync syncs one account and returns the status detail on success.
	Sync func(ctx context.Context, a *PoolAccount[S]) (string, error)
	// Run, instead of Sync, keeps one account synced until ctx ends or it
	// fails, reporting progress with SetStatus. Accounts are woken (see
	// Woken) on every poll of the logins.
	Run func(ctx context.Context, a *PoolAccount[S]) error
	// OnStatus, if set, is told every change of an account's state.
	OnStatus func(a *PoolAccount[S], state, detail string)
	// Only, if set, limits the pool to the account with this alias.
	Only string
	// NoAccount is the Health detail without accounts; "" for the default.
	NoAccount string

	mu       sync.Mutex
	accounts map[string]*PoolAccount[S]
	problem  string // pool-wide problem (no OAuth client, Keychain error)
	bg       connector.Background
}

// Fake is a Pool's Connect that gives each account the API client fakes
// returns for its alias instead of Google's (tests and Middlebird's simulator).
func Fake[A any](fakes func(alias string) A) func(context.Context, Account, *http.Client, *connector.Pacer) (A, error) {
	return func(_ context.Context, a Account, _ *http.Client, _ *connector.Pacer) (A, error) {
		return fakes(a.Alias), nil
	}
}

// PoolAccount is one account of a Pool.
type PoolAccount[S any] struct {
	pool  *Pool[S]
	Entry Account
	// ID is the account ID, <source>:<alias>.
	ID string

	wake  chan struct{}
	bg    connector.Background
	pacer *connector.Pacer

	mu     sync.Mutex
	state  S
	ready  bool
	status string
	detail string
	synced time.Time
	// healthy is set when the account was ok since the last failure, so the
	// backoff starts over.
	healthy bool
}

// Start starts following logins in the background.
func (p *Pool[S]) Start() {
	p.mu.Lock()
	p.accounts = map[string]*PoolAccount[S]{}
	p.mu.Unlock()
	p.bg.Go(context.Background(), func(ctx context.Context) {
		defer p.stopAll()
		for {
			p.reconcile(ctx)
			select {
			case <-ctx.Done():
				return
			case <-clock.After(p.Poll):
			}
		}
	})
}

// Stop stops every account. A nil Pool (never started) does nothing.
func (p *Pool[S]) Stop() {
	if p != nil {
		p.bg.Stop()
	}
}

// reconcile starts every logged-in account (again after a new login) and
// stops accounts that logged out.
func (p *Pool[S]) reconcile(ctx context.Context) {
	client, err := LoadClient(p.Secrets)
	if err != nil {
		p.setProblem(err.Error())
		p.stopAll()
		return
	}
	entries, err := LoadAccounts(p.Secrets)
	if err != nil {
		p.setProblem("reading the Google account list from the Keychain failed: " + err.Error())
		return
	}
	p.setProblem("")
	want := map[string]Account{}
	for _, e := range entries {
		if p.Only == "" || e.Alias == p.Only {
			want[e.Alias] = e
		}
	}
	p.mu.Lock()
	var stop, start []*PoolAccount[S]
	for alias, a := range p.accounts {
		if e, ok := want[alias]; !ok || !e.LoginAt.Equal(a.Entry.LoginAt) {
			stop = append(stop, a)
			delete(p.accounts, alias)
		}
	}
	for alias, e := range want {
		if _, ok := p.accounts[alias]; !ok {
			a := &PoolAccount[S]{pool: p, Entry: e, ID: sources.AccountID(p.Source, alias), status: sources.AccountStarting,
				detail: "Connecting to " + p.Product + ".", wake: make(chan struct{}, 1),
				pacer: p.Pace.NewPacer(sources.AccountID(p.Source, alias), p.Log)}
			p.accounts[alias] = a
			start = append(start, a)
		}
	}
	p.mu.Unlock()
	for _, a := range stop {
		p.Log.Info(p.Source+": stopping account", "account", a.Entry.Alias)
		a.stop()
	}
	for _, a := range start {
		p.Log.Info(p.Source+": starting account", "account", a.Entry.Alias, "email", a.Entry.Email)
		a.start(ctx, client)
	}
	if p.Run != nil {
		for _, a := range p.Accounts() {
			a.Wake()
		}
	}
}

// Problem is the pool-wide problem (no OAuth client, Keychain error), or "".
func (p *Pool[S]) Problem() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.problem
}

func (p *Pool[S]) setProblem(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.problem = s
}

func (p *Pool[S]) stopAll() {
	p.mu.Lock()
	as := p.accounts
	p.accounts = map[string]*PoolAccount[S]{}
	p.mu.Unlock()
	for _, a := range as {
		a.stop()
	}
}

// Get returns the running account with alias, or nil.
func (p *Pool[S]) Get(alias string) *PoolAccount[S] {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accounts[alias]
}

// Accounts returns the running accounts by alias.
func (p *Pool[S]) Accounts() []*PoolAccount[S] {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*PoolAccount[S], 0, len(p.accounts))
	for _, a := range p.accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry.Alias < out[j].Entry.Alias })
	return out
}

// Status reports every account with its sync state.
func (p *Pool[S]) Status() []sources.AccountStatus {
	var out []sources.AccountStatus
	for _, a := range p.Accounts() {
		a.mu.Lock()
		out = append(out, sources.AccountStatus{Account: a.Account(), State: a.status, Detail: a.detail, LastSyncedAt: a.synced})
		a.mu.Unlock()
	}
	return out
}

// Health summarises the pool for the connector's Health.
func (p *Pool[S]) Health() connector.Health {
	if problem := p.Problem(); problem != "" {
		return connector.Health{Status: connector.StatusDown, Detail: problem}
	}
	none := p.NoAccount
	if none == "" {
		none = "no Google account logged in: run `" + LoginCommand("<name>") + "`"
	}
	return sources.HealthOf(p.Status(), none)
}

// Live returns a connected account by account ID, with its state, for a
// change the user asked for.
func (p *Pool[S]) Live(accountID string) (*PoolAccount[S], S, error) {
	var zero S
	_, alias, _ := strings.Cut(accountID, ":")
	a := p.Get(alias)
	if a == nil {
		return nil, zero, fmt.Errorf("account %s is not logged in", accountID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status == sources.AccountAuthError {
		return nil, zero, errors.New(a.detail)
	}
	if !a.ready {
		return nil, zero, fmt.Errorf("account %s is still connecting; try again shortly", accountID)
	}
	return a, a.state, nil
}

// Account returns the account as the domain index knows it.
func (a *PoolAccount[S]) Account() sources.Account {
	return sources.Account{ID: a.ID, Source: a.pool.Source, Alias: a.Entry.Alias, Name: a.Entry.Email}
}

// Wake makes the account sync now; with Run, it signals Woken.
func (a *PoolAccount[S]) Wake() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Woken receives the wake-ups of a Run account.
func (a *PoolAccount[S]) Woken() <-chan struct{} { return a.wake }

// Status returns the account's state and its detail.
func (a *PoolAccount[S]) Status() (state, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status, a.detail
}

// SetStatus records the account's state, for Run.
func (a *PoolAccount[S]) SetStatus(state, detail string) { a.setStatus(state, detail, time.Time{}) }

// setStatus records the state, and the time of a successful sync unless
// synced is zero.
func (a *PoolAccount[S]) setStatus(state, detail string, synced time.Time) {
	a.mu.Lock()
	changed := a.status != state || a.detail != detail
	a.status, a.detail = state, detail
	if !synced.IsZero() {
		a.synced = synced
	}
	if state == sources.AccountOK {
		a.healthy = true
	}
	a.mu.Unlock()
	if changed && a.pool.OnStatus != nil {
		a.pool.OnStatus(a, state, detail)
	}
}

// recovered reports whether the account was ok since the last call.
func (a *PoolAccount[S]) recovered() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	ok := a.healthy
	a.healthy = false
	return ok
}

func (a *PoolAccount[S]) start(parent context.Context, client Client) {
	a.bg.Go(parent, func(ctx context.Context) { a.run(ctx, client) })
}

func (a *PoolAccount[S]) stop() { a.bg.Stop() }

// relogin is the detail for logins the API does not accept.
func (a *PoolAccount[S]) relogin(why string) string {
	return fmt.Sprintf("%s The user must run `%s` and allow %s.", why, LoginCommand(a.Entry.Alias), a.pool.Product)
}

// Explain turns API errors into messages that say what to do; auth errors
// also mark the account.
func (a *PoolAccount[S]) Explain(err error) error {
	var detail string
	switch {
	case IsAuthError(err):
		detail = a.relogin(fmt.Sprintf("Google rejected the login for %s.", a.Entry.Email))
	case IsScopeError(err):
		detail = a.relogin(fmt.Sprintf("The login for %s does not include %s.", a.Entry.Email, a.pool.Product))
	default:
		return err
	}
	a.setStatus(sources.AccountAuthError, detail, time.Time{})
	return errors.New(detail)
}

func (a *PoolAccount[S]) run(ctx context.Context, client Client) {
	p := a.pool
	if !a.Entry.Granted(p.Scope) {
		a.setStatus(sources.AccountAuthError, a.relogin(fmt.Sprintf("%s was logged in before Middlebird asked for %s.", a.Entry.Email, p.Product)), time.Time{})
		return
	}
	// Errors back off from 30 seconds to 30 minutes, starting over once the
	// account was ok again.
	backoff := connector.Backoff{First: 30 * time.Second, Max: 30 * time.Minute}
	for ctx.Err() == nil {
		err := a.sync(ctx, client)
		if ctx.Err() != nil {
			return
		}
		wait, wake := p.Every, a.wake
		if l, limited := connector.AsLimited(err); limited {
			// Google asked to slow down: wait it out, without the backoff.
			wait, wake = max(clock.Until(l.Until), time.Second), nil
			a.setStatus(sources.AccountError, l.Error()+". The index can be read meanwhile.", time.Time{})
		} else if err != nil {
			if e := a.Explain(err); IsAuthError(err) || IsScopeError(err) {
				p.Log.Error(p.Source+": access refused", "account", a.Entry.Alias, "err", e)
				return
			}
			if a.recovered() {
				backoff.Reset()
			}
			wait = backoff.Next()
			p.Log.Warn(p.Source+": sync failed; retrying", "account", a.Entry.Alias, "err", err, "in", wait)
			a.setStatus(sources.AccountError, fmt.Sprintf("Syncing failed (%v); retrying in %s. The index can be read meanwhile.", err, wait), time.Time{})
			if p.Run != nil {
				wake = nil // Run's wake-ups come every poll; they do not cut the backoff short
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-clock.After(wait):
		}
	}
}

func (a *PoolAccount[S]) sync(ctx context.Context, client Client) error {
	a.mu.Lock()
	ready := a.ready
	a.mu.Unlock()
	if !ready {
		hc, err := Authorize(ctx, a.pool.Secrets, client, a.Entry.Alias)
		if err != nil {
			return err
		}
		st, err := a.pool.Connect(ctx, a.Entry, hc, a.pacer)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.state, a.ready = st, true
		a.mu.Unlock()
	}
	if a.pool.Run != nil {
		return a.pool.Run(ctx, a)
	}
	detail, err := a.pool.Sync(ctx, a)
	if err != nil {
		return err
	}
	a.setStatus(sources.AccountOK, detail, clock.Now())
	return nil
}

// State returns the account's state made by Connect.
func (a *PoolAccount[S]) State() S {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}
