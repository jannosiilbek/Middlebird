package sources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// App is what a domain's tools need of every running source.
type App interface {
	Source
	// Title is its display name, e.g. "Google Calendar".
	Title() string
	// Status reports every account the source has, with its sync state.
	Status(ctx context.Context) []AccountStatus
}

// AccountLister is a domain index that knows the accounts synced into it.
type AccountLister interface {
	Accounts(ctx context.Context) ([]Account, error)
}

// Domain describes one unified domain (todo, calendar) to the access and
// lookup plumbing its tools share. Every message the tools return is built
// from these nouns, so the domains word their errors the same way.
type Domain[S App] struct {
	// ID is the domain connector's ID and tool prefix, e.g. "todo".
	ID string
	// Item names one item, e.g. "task"; the domain's item list tool is
	// <ID>_list_<Item>s.
	Item string
	// Collection names one collection, e.g. "list"; collection IDs are
	// <account>/<Collection>s/<native ID>.
	Collection string
	// App names the kind of source, e.g. "task app".
	App string
	// Connectors names the source connectors for health details, e.g.
	// "Reminders and Google Tasks".
	Connectors string
	// Sources holds the running sources; its Order lists every known one.
	Sources *Registry[S]
	// ErrNotFound is what the domain's index returns for unknown IDs.
	ErrNotFound error
}

func (d *Domain[S]) items() string    { return d.Item + "s" }
func (d *Domain[S]) kind() string     { return d.Collection + "s" }
func (d *Domain[S]) noun() string     { return strings.TrimSuffix(d.App, " app") }
func (d *Domain[S]) listTool() string { return d.ID + "_list_accounts" }

// ParseID splits one of the domain's account, collection or item IDs.
func (d *Domain[S]) ParseID(id string) (ParsedID, error) { return ParseID(id, d.kind()) }

// Health reports the domain connector's health: down until its index is
// open, degraded while no source is running. (The connector registry
// reports a failed Start itself.)
func (d *Domain[S]) Health(open bool) connector.Health {
	if !open {
		return connector.Health{Status: connector.StatusDown, Detail: "not started"}
	}
	if len(d.Sources.All()) == 0 {
		return connector.Health{Status: connector.StatusDegraded, Detail: fmt.Sprintf("no %s source is running: the %s connectors are down", d.noun(), d.Connectors)}
	}
	return connector.Health{Status: connector.StatusOK}
}

// ErrNotOpen is the error tools return while the domain's index is not open.
func (d *Domain[S]) ErrNotOpen() error {
	return api.Unavailable("the %s index is not open; ask the user to check the `middlebird serve` logs", d.noun())
}

// WithSourceAccess lets an operation accept the corresponding scope of any
// source. Its handler still limits results or changes with Allowed.
func (d *Domain[S]) WithSourceAccess(access string) func(api.Operation) api.Operation {
	scopes := make([]string, len(d.Sources.Order))
	for i, name := range d.Sources.Order {
		scopes[i] = name + ":" + access
	}
	return func(op api.Operation) api.Operation { return op.WithAnyOf(scopes...) }
}

// Allowed returns the sources of want (all known sources when empty) that
// the caller may use with access ("read" or "write").
func (d *Domain[S]) Allowed(ctx context.Context, want []string, access string) ([]string, error) {
	order := d.Sources.Order
	all := api.CallerAllows(ctx, d.ID+":"+access)
	for _, s := range want {
		if !slices.Contains(order, s) {
			return nil, api.Invalid("unknown source %q; use %s", s, strings.Join(order, ", "))
		}
	}
	var out []string
	for _, s := range order {
		if len(want) > 0 && !slices.Contains(want, s) {
			continue
		}
		if all || api.CallerAllows(ctx, s+":"+access) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		verb := map[string]string{"read": "read", "write": "change"}[access]
		what, first := "any "+d.App, "<source>"
		if len(want) > 0 {
			what, first = strings.Join(want, ", "), want[0]
		}
		return nil, api.PermissionDenied("your token may not %s %s in %s (it needs %s:%s or %s:%s)", verb, d.items(), what, d.ID, access, first, access)
	}
	return out, nil
}

// Writable returns the running source of an item or collection ID that
// the caller may change.
func (d *Domain[S]) Writable(ctx context.Context, id string) (S, error) {
	var zero S
	p, err := d.ParseID(id)
	if err != nil {
		return zero, err
	}
	if _, err := d.Allowed(ctx, []string{p.Source}, "write"); err != nil {
		return zero, err
	}
	return d.running(p.Source)
}

// running returns the running source named name, for a change.
func (d *Domain[S]) running(name string) (S, error) {
	src, ok := d.Sources.Lookup(name)
	if !ok {
		return src, api.Unavailable("the %s connector is not running, so its %s cannot be changed now; check %s", name, d.items(), d.listTool())
	}
	return src, nil
}

// ReadFilter resolves the sources the caller may read and the matching
// account IDs within them. An empty account filter means all accounts.
func (d *Domain[S]) ReadFilter(ctx context.Context, l AccountLister, sources, accounts []string) ([]string, []string, error) {
	return d.filter(ctx, l, "read", sources, accounts)
}

// CreateFilter resolves the writable sources and optional destination account
// for a new item, before the domain chooses its collection.
func (d *Domain[S]) CreateFilter(ctx context.Context, l AccountLister, account string) ([]string, []string, error) {
	var accounts []string
	if account != "" {
		accounts = []string{account}
	}
	return d.filter(ctx, l, "write", nil, accounts)
}

func (d *Domain[S]) filter(ctx context.Context, l AccountLister, access string, want, names []string) ([]string, []string, error) {
	srcs, err := d.Allowed(ctx, want, access)
	if err != nil || len(names) == 0 {
		return srcs, nil, err
	}
	accts, err := l.Accounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		found := false
		for _, a := range accts {
			if slices.Contains(srcs, a.Source) && (a.ID == name || a.Alias == name || strings.EqualFold(a.Name, name)) {
				ids = append(ids, a.ID)
				found = true
			}
		}
		if !found {
			return nil, nil, api.NotFound("no account %q; %s lists them", name, d.listTool())
		}
	}
	return srcs, ids, nil
}

// UpdatesFilter is ReadFilter for get_updates, which also takes since.
func (d *Domain[S]) UpdatesFilter(ctx context.Context, l AccountLister, since string, sources, accounts []string) (time.Time, []string, []string, error) {
	t, err := connector.ParseBound("since", since, connector.UserZone())
	if err != nil {
		return t, nil, nil, err
	}
	srcs, ids, err := d.ReadFilter(ctx, l, sources, accounts)
	return t, srcs, ids, err
}

// Statuses returns the accounts of the source named name: the ones the
// running source reports, then the ones only the index still has (as
// removed). ok is false when the source is not running.
func (d *Domain[S]) Statuses(ctx context.Context, indexed []Account, name string) (src S, ok bool, sts []AccountStatus) {
	if src, ok = d.Sources.Lookup(name); ok {
		sts = src.Status(ctx)
	}
	seen := map[string]bool{}
	for _, st := range sts {
		seen[st.Account.ID] = true
	}
	for _, a := range indexed {
		if a.Source == name && !seen[a.ID] {
			sts = append(sts, AccountStatus{Account: a, State: AccountRemoved, Detail: "Not connected now; the index keeps what was synced, read-only."})
		}
	}
	return src, ok, sts
}

// ConnectedAccounts yields the accounts that are connected now of the
// running sources among srcs, in source order, limited to accountIDs when
// given.
func (d *Domain[S]) ConnectedAccounts(ctx context.Context, srcs, accountIDs []string) iter.Seq[Account] {
	return func(yield func(Account) bool) {
		for _, src := range d.Sources.All() {
			if !slices.Contains(srcs, src.Name()) {
				continue
			}
			for _, st := range src.Status(ctx) {
				if st.State != AccountOK || (len(accountIDs) > 0 && !slices.Contains(accountIDs, st.Account.ID)) {
					continue
				}
				if !yield(st.Account) {
					return
				}
			}
		}
	}
}

// EachAccount calls fn for every account (see Statuses) of the sources of
// want (all known sources when empty) that the caller may read, with the
// source when it is running (ok), and writes "<source>: not set up" to w
// for a source without accounts.
func (d *Domain[S]) EachAccount(ctx context.Context, l AccountLister, want []string, w io.Writer, fn func(name string, src S, ok bool, st AccountStatus) error) error {
	srcs, err := d.Allowed(ctx, want, "read")
	if err != nil {
		return err
	}
	indexed, err := l.Accounts(ctx)
	if err != nil {
		return err
	}
	for _, name := range srcs {
		src, ok, sts := d.Statuses(ctx, indexed, name)
		for _, st := range sts {
			if err := fn(name, src, ok, st); err != nil {
				return err
			}
		}
		if len(sts) == 0 {
			_, _ = fmt.Fprintf(w, "%s: not set up\n", name)
		}
	}
	return nil
}

// ReadItem returns the item id from get if the caller may use its source
// with access ("read" or "write").
func ReadItem[S App, T any](ctx context.Context, d *Domain[S], id, access string, get func(context.Context, string) (T, error)) (T, error) {
	p, err := d.ParseID(id)
	if err != nil {
		var zero T
		return zero, err
	}
	return readItem(ctx, d, p, id, access, get)
}

// WriteItem returns the item id from get and its running source, if the
// caller may change it and it is not deleted.
func WriteItem[S App, T any](ctx context.Context, d *Domain[S], id string, get func(context.Context, string) (T, error), deleted func(T) bool) (T, S, error) {
	var zero T
	var src S
	p, err := d.ParseID(id)
	if err != nil {
		return zero, src, err
	}
	t, err := readItem(ctx, d, p, id, "write", get)
	if err != nil {
		return zero, src, err
	}
	if deleted(t) {
		return zero, src, api.Conflict("%s %s was deleted", d.Item, id)
	}
	if src, err = d.running(p.Source); err != nil {
		return zero, src, err
	}
	return t, src, nil
}

// readItem is ReadItem with id parsed as p.
func readItem[S App, T any](ctx context.Context, d *Domain[S], p ParsedID, id, access string, get func(context.Context, string) (T, error)) (T, error) {
	var zero T
	if p.Item == "" {
		return zero, api.Invalid("%q is not a%s %s ID (<source>:<account>/<%s>)", id, an(d.Item), d.Item, d.Item)
	}
	if _, err := d.Allowed(ctx, []string{p.Source}, access); err != nil {
		return zero, err
	}
	t, err := get(ctx, id)
	if errors.Is(err, d.ErrNotFound) {
		return t, api.NotFound("no %s %q; find %s with %s_list_%s", d.Item, id, d.items(), d.ID, d.items())
	}
	return t, err
}

// an is the "n" of "an" before a noun starting with a vowel.
func an(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(noun[0])) {
		return "n"
	}
	return ""
}

// ResolveCollection finds a collection by ID or title within allowedSources
// and, when provided, accountIDs. An out-of-selection ID is indistinguishable
// from a missing one.
func ResolveCollection[S App, C any](ctx context.Context, d *Domain[S], ref string, allowedSources, accountIDs []string,
	get func(context.Context, string) (C, error), find func(context.Context, string, []string, []string) ([]C, error), id func(C) string,
) (C, error) {
	var zero C
	if p, err := d.ParseID(ref); err == nil && p.Collection != "" {
		if slices.Contains(allowedSources, p.Source) && (len(accountIDs) == 0 || slices.Contains(accountIDs, AccountID(p.Source, p.Alias))) {
			c, err := get(ctx, ref)
			if !errors.Is(err, d.ErrNotFound) {
				return c, err
			}
		}
		return zero, api.NotFound("no %s %q; %s lists them", d.Collection, ref, d.listTool())
	}
	cs, err := find(ctx, ref, allowedSources, accountIDs)
	if err != nil {
		return zero, err
	}
	switch len(cs) {
	case 0:
		return zero, api.NotFound("no %s named %q; %s lists them", d.Collection, ref, d.listTool())
	case 1:
		return cs[0], nil
	}
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = id(c)
	}
	return zero, api.Invalid("several %s are named %q (%s); pass the %s ID or an account", d.kind(), ref, strings.Join(ids, ", "), d.Collection)
}

// NotStored wraps the error of storing a change a source already made.
func NotStored(err error) error {
	return fmt.Errorf("the change was made, but storing it in Middlebird's index failed (the next sync fixes it): %w", err)
}
