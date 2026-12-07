// Package sources is what Middlebird's unified domains (todo, calendar) share
// about the apps that feed them: accounts and their sync state, namespaced
// IDs, and the registry through which a domain's tools reach the running
// source connectors.
//
// IDs are namespaced by source and account alias so they stay unique across
// sources and accounts:
//
//	account     gcal:work
//	collection  gcal:work/calendars/<native ID>
//	item        gcal:work/<native ID>
package sources

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// Account is one account of a source, e.g. a Google account or the iCloud
// account on this Mac.
type Account struct {
	// ID is <source>:<alias>.
	ID     string
	Source string
	Alias  string
	// Name describes the account to the user: an email address or the
	// source's own account name.
	Name string
}

// Account states, as reported by a source's Status.
const (
	AccountStarting  = "starting"      // connecting, nothing synced yet
	AccountOK        = "ok"            // synced, following changes
	AccountAuthError = "auth_error"    // the source rejected access; the user must act (see detail)
	AccountError     = "error"         // other problem, see detail; Middlebird retries
	AccountRemoved   = "not_logged_in" // known to the index but no longer connected
)

// AccountStatus is a source's view of one account.
type AccountStatus struct {
	Account Account
	State   string
	// Detail explains the state and, for problems, what the user can do.
	Detail       string
	LastSyncedAt time.Time
}

// AccountID builds an account ID.
func AccountID(source, alias string) string { return source + ":" + alias }

// CollectionID builds the ID of a collection (a list, a calendar) named
// kind ("lists", "calendars").
func CollectionID(accountID, kind, native string) string {
	return accountID + "/" + kind + "/" + native
}

// ItemID builds the ID of an item (a task, an event).
func ItemID(accountID, native string) string { return accountID + "/" + native }

// ParsedID is a namespaced account, collection or item ID split into its
// parts.
type ParsedID struct {
	Source, Alias string
	// Collection or Item is set for collection and item IDs.
	Collection, Item string
}

// ParseID splits an account, collection (<account>/<kind>/<native>) or item
// (<account>/<native>) ID.
func ParseID(id, kind string) (ParsedID, error) {
	var p ParsedID
	source, rest, ok := strings.Cut(id, ":")
	if !ok || source == "" {
		return p, api.Invalid("ID %q has no source prefix such as gcal: or reminders", id)
	}
	alias, native, _ := strings.Cut(rest, "/")
	if alias == "" {
		return p, api.Invalid("ID %q has no account", id)
	}
	p.Source, p.Alias = source, alias
	switch {
	case native == "":
	case strings.HasPrefix(native, kind+"/") && len(native) > len(kind)+1:
		p.Collection = strings.TrimPrefix(native, kind+"/")
	case !strings.Contains(native, "/"):
		p.Item = native
	default:
		return p, api.Invalid("ID %q is not of the form %s:<account>[/<id> | /%s/<id>]", id, source, kind)
	}
	return p, nil
}

// Source is what every registered source has.
type Source interface {
	comparable
	// Name is the source's ID namespace, e.g. "gcal".
	Name() string
}

// Registry holds a domain's running sources.
type Registry[S Source] struct {
	// Order lists source names in the order they are listed and tried for
	// defaults; unknown names sort last.
	Order []string

	mu      sync.Mutex
	sources map[string]S
}

// Register makes a running source available; sources call it in Start.
func (r *Registry[S]) Register(s S) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sources == nil {
		r.sources = map[string]S{}
	}
	r.sources[s.Name()] = s
}

// Unregister removes a source again; sources call it in Stop.
func (r *Registry[S]) Unregister(s S) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sources[s.Name()] == s {
		delete(r.sources, s.Name())
	}
}

// Lookup returns the running source with this name.
func (r *Registry[S]) Lookup(name string) (S, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sources[name]
	return s, ok
}

// All returns the running sources in Order.
func (r *Registry[S]) All() []S {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]S, 0, len(r.sources))
	for _, s := range r.sources {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b S) int { return r.compare(a.Name(), b.Name()) })
	return out
}

func (r *Registry[S]) compare(a, b string) int {
	rank := func(s string) int {
		if i := slices.Index(r.Order, s); i >= 0 {
			return i
		}
		return len(r.Order)
	}
	if d := rank(a) - rank(b); d != 0 {
		return d
	}
	return strings.Compare(a, b)
}

// Index is a domain's shared index as a source holds it.
type Index interface {
	comparable
	io.Closer
}

// Lifecycle is the Start and Stop every source connector of a domain
// shares: open the domain's index, run the source's sync loop and register
// the source, then undo that in reverse.
type Lifecycle[S Source, I Index] struct {
	Registry *Registry[S]
	// Open opens the index from a connector's data dir.
	Open func(ctx context.Context, connectorDir string) (I, error)
}

// Start opens the index into *index, calls startLoop and registers src.
func (l Lifecycle[S, I]) Start(ctx context.Context, connectorDir string, src S, index *I, startLoop func()) error {
	ix, err := l.Open(ctx, connectorDir)
	if err != nil {
		return err
	}
	*index = ix
	startLoop()
	l.Registry.Register(src)
	return nil
}

// Stop unregisters src, calls stopLoop and closes *index if it is open.
func (l Lifecycle[S, I]) Stop(src S, index *I, stopLoop func()) error {
	l.Registry.Unregister(src)
	stopLoop()
	var zero I
	if *index == zero {
		return nil
	}
	err := (*index).Close()
	*index = zero
	return err
}

// Held is the shared index a domain connector (contacts, todo) opens at
// Start and closes at Stop, guarded for its tools; the zero value holds
// none.
type Held[I interface {
	Index
	ChangeSeq(context.Context) (int64, error)
}] struct {
	mu sync.Mutex
	ix I
}

// Set holds ix.
func (h *Held[I]) Set(ix I) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ix = ix
}

// Get returns the index, or notOpen() when none is held.
func (h *Held[I]) Get(notOpen func() error) (I, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var zero I
	if h.ix == zero {
		return zero, notOpen()
	}
	return h.ix, nil
}

// Open reports whether an index is held.
func (h *Held[I]) Open() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	var zero I
	return h.ix != zero
}

// Close closes the index, if one is held, and lets it go.
func (h *Held[I]) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var zero I
	if h.ix == zero {
		return nil
	}
	err := h.ix.Close()
	h.ix = zero
	return err
}

// Changes is the index's change sequence (see connector.Changer), or
// notOpen() when none is held.
func (h *Held[I]) Changes(ctx context.Context, notOpen func() error) (int64, error) {
	ix, err := h.Get(notOpen)
	if err != nil {
		return 0, err
	}
	return ix.ChangeSeq(ctx)
}
