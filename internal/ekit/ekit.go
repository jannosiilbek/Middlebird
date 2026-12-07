// Package ekit is what Middlebird's EventKit connectors (Apple Reminders, Apple
// Calendar) share: waiting for the user to allow access, following
// EventKit's change notifications, the connector lifecycle and state
// (Runner), decoding bridge results, and turning EventKit accounts
// (EKSource) into Middlebird accounts with stable aliases. On the Objective-C
// side, ekit_bridge.h holds the bridge helpers; each connector keeps its
// own bridge and EKEventStore.
package ekit

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Authorization statuses from the bridges.
const (
	StatusFull       = "full_access"
	StatusWriteOnly  = "write_only"
	StatusRestricted = "restricted"
)

// Timing of follow and waitForAccess.
const (
	// Resync is how often everything is re-read even without a change
	// notification.
	Resync = 5 * time.Minute
	// Settle batches bursts of change notifications.
	Settle = 2 * time.Second
	// accessPoll is how often access is re-checked while it is denied.
	accessPoll = time.Minute
)

// Access is the authorization part of a bridge.
type Access interface {
	// Status reports the authorization status without asking.
	Status() (string, error)
	// Authorize asks the user for full access if they were not asked yet,
	// waits for the answer, and opens the store when access is granted.
	Authorize() (string, error)
}

// waitForAccess waits until the user allows full access, asking once, and
// reports progress with setStatus. app names the data ("Reminders",
// "Calendars", as in System Settings → Privacy & Security). It returns
// false when ctx ends first.
func waitForAccess(ctx context.Context, k Access, app string, setStatus func(state, detail string), log *slog.Logger) bool {
	pane := "System Settings → Privacy & Security → " + app
	for {
		setStatus(sources.AccountStarting, "Waiting for access to "+app+": macOS asks the user to allow Middlebird once.")
		st, err := k.Authorize()
		switch {
		case err != nil:
			setStatus(sources.AccountError, app+" is not available: "+err.Error())
		case st == StatusFull:
			return true
		case st == StatusWriteOnly:
			setStatus(sources.AccountAuthError, "Middlebird may only add to "+app+", not read it. The user can allow full access in "+pane+".")
		case st == StatusRestricted:
			setStatus(sources.AccountAuthError, "Access to "+app+" is restricted on this Mac (e.g. by a device management profile).")
		default:
			setStatus(sources.AccountAuthError, "macOS denied Middlebird access to "+app+". The user can allow it in "+pane+" (turn on middlebird); Middlebird notices within a minute.")
		}
		log.Warn("eventkit: no access", "app", app, "status", st, "err", err)
		// Wait until the status changes (the user flips the switch).
		for {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(accessPoll):
			}
			if now, err := k.Status(); err == nil && now != st {
				break
			}
		}
	}
}

// follow calls sync now, after every change notification on changed (a
// burst settles first) and every Resync, until ctx ends.
func follow(ctx context.Context, changed <-chan struct{}, sync func() error, failed func(error)) {
	for {
		if err := sync(); err != nil {
			failed(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			select {
			case <-ctx.Done():
				return
			case <-time.After(Settle):
			}
			select {
			case <-changed:
			default:
			}
		case <-time.After(Resync):
		}
	}
}

// Notifier is a change notification channel that never blocks the sender.
type Notifier chan struct{}

// NewNotifier returns a Notifier.
func NewNotifier() Notifier { return make(Notifier, 1) }

// Notify signals a change.
func (n Notifier) Notify() {
	select {
	case n <- struct{}{}:
	default:
	}
}

// Source is an EventKit account (EKSource) as the bridges report it.
type Source struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Type  string `json:"type"`
}

var aliasJunk = regexp.MustCompile(`[^a-z0-9]+`)

// alias derives an account alias from an EventKit account.
func alias(s Source) string {
	if s.Type == "local" {
		return "local"
	}
	a := strings.Trim(aliasJunk.ReplaceAllString(strings.ToLower(s.Title), "-"), "-")
	if a == "" {
		a = s.Type
	}
	if len(a) > 32 {
		a = strings.TrimRight(a[:32], "-")
	}
	return a
}

// Accounts assigns every EventKit account a unique alias, stable by source
// ID, as accounts of the Middlebird source name; the result is keyed by
// EventKit source ID.
func Accounts(name string, srcs []Source) map[string]sources.Account {
	srcs = append([]Source(nil), srcs...)
	sort.Slice(srcs, func(i, j int) bool { return srcs[i].ID < srcs[j].ID })
	out := map[string]sources.Account{}
	used := map[string]bool{}
	for _, s := range srcs {
		a := alias(s)
		for i := 2; used[a]; i++ {
			a = fmt.Sprintf("%s-%d", alias(s), i)
		}
		used[a] = true
		out[s.ID] = sources.Account{ID: sources.AccountID(name, a), Source: name, Alias: a, Name: s.Title}
	}
	return out
}

// NonEmpty returns &s, or nil when s is empty, for the optional fields of a
// bridge request.
func NonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
