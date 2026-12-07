package gmail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ParseSince parses a sync window: a duration back from now (30d, 6w, 3m
// for months, 2y) or a date (2026-01-31).
func ParseSince(s string, now time.Time) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t, nil
	}
	m := regexp.MustCompile(`^(\d+)([dwmy])$`).FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, fmt.Errorf("--since %q: use a number of days, weeks, months or years back (30d, 6w, 3m, 2y) or a date (2026-01-31)", s)
	}
	n, _ := strconv.Atoi(m[1])
	if n <= 0 {
		return time.Time{}, fmt.Errorf("--since %q must be positive", s)
	}
	switch m[2] {
	case "d":
		return now.AddDate(0, 0, -n), nil
	case "w":
		return now.AddDate(0, 0, -7*n), nil
	case "m":
		return now.AddDate(0, -n, 0), nil
	default:
		return now.AddDate(-n, 0, 0), nil
	}
}

// SyncOptions configures Sync.
type SyncOptions struct {
	DataDir string
	Secrets secrets.Store
	Alias   string
	// Since is the new window start; zero with All for all mail.
	Since time.Time
	All   bool
	Out   io.Writer
	// Progress is how often to print progress in the foreground.
	Progress time.Duration
}

// Sync sets an account's sync window. If `middlebird serve` is running, it picks
// the change up within 15 seconds; otherwise Sync runs the backfill in the
// foreground until the window is indexed (resumable when interrupted).
func Sync(ctx context.Context, o SyncOptions) error {
	entries, err := google.LoadAccounts(o.Secrets)
	if err != nil {
		return err
	}
	var entry *google.Account
	for i := range entries {
		if entries[i].Alias == o.Alias {
			entry = &entries[i]
		}
	}
	if entry == nil {
		return fmt.Errorf("no Gmail account %q is logged in; run `%s` first", o.Alias, google.LoginCommand(o.Alias))
	}
	since := o.Since
	if o.All {
		since = time.Time{}
	}
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return err
	}
	store, err := email.Open(ctx, o.DataDir, ID)
	if err != nil {
		return err
	}
	err = store.SetSyncWindow(ctx, accountID(o.Alias), since)
	_ = store.Close()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(o.Out, "Sync window for %s (%s): %s.\n", o.Alias, entry.Email, windowText(sqlindex.MS(since)))

	c := New()
	c.secrets = o.Secrets
	c.only = o.Alias
	c.log = warnLogger(o.Out)
	if err := c.open(ctx, o.DataDir); errors.Is(err, ErrLocked) {
		_, _ = fmt.Fprintln(o.Out, "`middlebird serve` is running and picks this up within 15 seconds. Follow progress with `middlebird gmail status`.")
		return nil
	} else if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(o.Out, "Syncing in the foreground (Ctrl-C to stop; it resumes where it left off).")
	c.startLoop()
	defer func() { _ = c.Stop(context.Background()) }()
	every := o.Progress
	if every == 0 {
		every = 5 * time.Second
	}
	start := time.Now()
	acct := email.Account{ID: accountID(o.Alias), Alias: o.Alias}
	for {
		if !clock.Sleep(ctx, every) {
			return ctx.Err()
		}
		s := c.accountStatus(ctx, acct)
		stats, _ := c.store.Stats(ctx, acct.ID)
		_, _ = fmt.Fprintf(o.Out, "[%s] %s: %d messages in %d threads indexed. %s\n", time.Since(start).Round(time.Second), s.State, stats.Messages, stats.Threads, s.Detail)
		switch s.State {
		case email.AccountOK:
			_, _ = fmt.Fprintf(o.Out, "Done in %s.\n", time.Since(start).Round(time.Second))
			return nil
		case email.AccountAuthError:
			return errors.New(s.Detail)
		}
	}
}

// ReadStatus reports each indexed account as inbox_list_accounts does,
// without connecting, so it works while `middlebird serve` runs. State and
// detail are as last recorded by the syncing process.
func ReadStatus(ctx context.Context, dataDir string, s secrets.Store) ([]messaging.AccountStatus, error) {
	problem := ""
	if _, err := google.LoadClient(s); err != nil {
		problem = err.Error()
	}
	entries, err := google.LoadAccounts(s)
	if err != nil {
		return nil, err
	}
	loggedIn := map[string]bool{}
	for _, e := range entries {
		loggedIn[e.Alias] = true
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	store, err := email.Open(ctx, dataDir, ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	c := New()
	c.store, c.tools.Store = store, store
	c.tools.Status = func(ctx context.Context, a email.Account) email.AccountStatus {
		out, synced := c.recorded(ctx, a)
		switch {
		case problem != "" || !loggedIn[a.Alias]:
			return notRunning(out, a, problem)
		case !synced:
			out.State, out.Detail = email.AccountStarting, "Logged in; `middlebird serve` starts syncing it within 15 seconds."
		}
		return out
	}
	return email.Network(c.tools, c.write).Accounts(ctx)
}

// Reindex discards an account's indexed messages so they are downloaded
// and parsed again. A running `middlebird serve` starts within 15 seconds;
// otherwise the next `middlebird serve` or `middlebird gmail sync` does it.
func Reindex(ctx context.Context, dataDir, alias string) error {
	store, err := email.Open(ctx, dataDir, ID)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if _, ok, err := store.Sync(ctx, accountID(alias)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("account %q has never been synced", alias)
	}
	return store.ResetMessages(ctx, accountID(alias))
}

// DeleteAccountData deletes an account's index and sync state. The
// connector must not be running (it holds the lock).
func DeleteAccountData(ctx context.Context, dataDir, alias string) error {
	lock, err := flock.AcquireDir(dataDir, errInUse)
	if err != nil {
		return err
	}
	defer lock.Release()
	store, err := email.Open(ctx, dataDir, ID)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	return store.RemoveAccount(ctx, accountID(alias))
}

// CheckUnlocked fails if the connector is running in another process.
func CheckUnlocked(dataDir string) error {
	lock, err := flock.AcquireDir(dataDir, errInUse)
	if err != nil {
		return err
	}
	lock.Release()
	return nil
}

// errInUse is ErrLocked for the commands that need the connector stopped.
var errInUse = fmt.Errorf("%w; stop it first, or pass --keep-messages", ErrLocked)

// warnLogger shows only warnings and errors, for foreground commands.
func warnLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelWarn}))
}
