package ekit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Runner is the lifecycle an EventKit connector shares: it waits for
// access, then follows changes with the connector's sync, and keeps the
// connector's state for Health, Status and changes made for the user. All
// of a connector's accounts share one state, since EventKit reads them
// together.
type Runner struct {
	// Source is the Middlebird source name, e.g. "reminders".
	Source string
	// App names the data as System Settings does ("Reminders",
	// "Calendars"); Title as the user knows the app ("Reminders",
	// "Calendar").
	App, Title string

	mu       sync.Mutex
	state    string
	detail   string
	synced   time.Time
	accounts []sources.Account

	bg connector.Background
}

// Start runs in the background until Stop: it waits for access through k,
// then calls sync now, on every change on changed and every Resync.
func (r *Runner) Start(k Access, changed <-chan struct{}, log *slog.Logger, sync func(ctx context.Context) error) {
	r.bg.Go(context.Background(), func(ctx context.Context) {
		if !waitForAccess(ctx, k, r.App, r.setStatus, log) {
			return
		}
		follow(ctx, changed, func() error { return sync(ctx) }, func(err error) {
			log.Warn(r.Source+": sync failed", "err", err)
			r.setStatus(sources.AccountError, fmt.Sprintf("Reading %s failed (%v); retrying. The index can be read meanwhile.", r.Title, err))
		})
	})
}

// Stop stops what Start started.
func (r *Runner) Stop() {
	r.bg.Stop()
}

func (r *Runner) setStatus(state, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state, r.detail = state, detail
}

// Synced records a successful sync of accounts, at at; it sorts them by
// alias.
func (r *Runner) Synced(accounts []sources.Account, detail string, at time.Time) {
	slices.SortFunc(accounts, func(a, b sources.Account) int { return strings.Compare(a.Alias, b.Alias) })
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts, r.state, r.detail, r.synced = accounts, sources.AccountOK, detail, at
}

// RemoveGone removes source's accounts in idx that are not in keep.
func RemoveGone(ctx context.Context, idx interface {
	Accounts(context.Context) ([]sources.Account, error)
	RemoveAccount(context.Context, string) error
}, source string, keep []sources.Account) error {
	indexed, err := idx.Accounts(ctx)
	if err != nil {
		return err
	}
	for _, a := range indexed {
		if a.Source == source && !slices.ContainsFunc(keep, func(k sources.Account) bool { return k.ID == a.ID }) {
			if err := idx.RemoveAccount(ctx, a.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// current is the state, "starting" before Start; r.mu is held.
func (r *Runner) current() (state, detail string) {
	if r.state == "" {
		return sources.AccountStarting, "Starting."
	}
	return r.state, r.detail
}

// Health is the connector's Health.
func (r *Runner) Health() connector.Health { return sources.HealthOf(r.Status(), "") }

// Status reports every account with the state. Before the first sync there
// are no accounts yet, so it reports one placeholder with the state.
func (r *Runner) Status() []sources.AccountStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, detail := r.current()
	if len(r.accounts) == 0 {
		return []sources.AccountStatus{{Account: sources.Account{ID: sources.AccountID(r.Source, "icloud"), Source: r.Source, Alias: "icloud", Name: r.Title},
			State: state, Detail: detail}}
	}
	out := make([]sources.AccountStatus, len(r.accounts))
	for i, a := range r.accounts {
		out[i] = sources.AccountStatus{Account: a, State: state, Detail: detail, LastSyncedAt: r.synced}
	}
	return out
}

// Ready returns an error saying why changes cannot be made yet, before the
// first sync.
func (r *Runner) Ready() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.accounts) == 0 {
		_, detail := r.current()
		return errors.New(detail)
	}
	return nil
}

// DecodeResult decodes a bridge result into v (nil to ignore it), or
// returns its {"error": "..."}.
func DecodeResult(b []byte, v any) error {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return errors.New(e.Error)
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(b, v)
}

// Unavailable is the Access of systems without EventKit; Err says so.
type Unavailable struct{ Err error }

// Status implements Access.
func (u Unavailable) Status() (string, error) { return "", u.Err }

// Authorize implements Access.
func (u Unavailable) Authorize() (string, error) { return "", u.Err }
