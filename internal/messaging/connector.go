package messaging

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ChatConnector is a chat network's connector, by the configs it plugs
// into the inbox with (see OpenConnector). What the network can do follows
// from them (WriteConfig.Native, NetworkConfig.Backfill and Download), so
// Middlebird's simulator copies a network's capabilities from its connector.
type ChatConnector interface {
	connector.Connector
	ChatConfig() (*NetworkConfig, *WriteConfig)
}

// OpenConnector does the common part of a messaging connector's start: it
// locks the data directory dir (see flock.AcquireDir), opens the network's message
// index, points c at it, keeps attachments to send out of the Middlebird data
// directory (dir's grandparent) and registers the network for the inbox
// tools. Release undoes it.
func OpenConnector(ctx context.Context, dir string, c *NetworkConfig, wc *WriteConfig, errLocked error) (*flock.Lock, *Store, error) {
	lock, err := flock.AcquireDir(dir, errLocked)
	if err != nil {
		return nil, nil, err
	}
	s, err := OpenNetwork(ctx, dir, c.Network)
	if err != nil {
		lock.Release()
		return nil, nil, err
	}
	c.Store = s
	wc.ForbiddenDir = sqlindex.DataDirOf(dir)
	Networks.Register(chatNetwork{c, wc})
	return lock, s, nil
}

// OpenConnectorState opens a chat index and its provider-specific state while
// holding the connector lock. A state-open failure releases the index and lock.
func OpenConnectorState[S any](ctx context.Context, dir string, c *NetworkConfig, wc *WriteConfig, errLocked error, stateFile string, openState func(context.Context, string) (*S, error)) (*flock.Lock, *Store, *S, error) {
	lock, index, err := OpenConnector(ctx, dir, c, wc, errLocked)
	if err != nil {
		return nil, nil, nil, err
	}
	state, err := openState(ctx, filepath.Join(dir, stateFile))
	if err != nil {
		Release(c, wc, lock, index)
		return nil, nil, nil, err
	}
	return lock, index, state, nil
}

// Release stops fetching older history (see StartHistory), unregisters
// the network, closes the message index (if open) and then releases the
// lock (if held), for a connector's stop or failed start.
func Release(c *NetworkConfig, wc *WriteConfig, lock *flock.Lock, s *Store) {
	c.StopHistory()
	Networks.Unregister(chatNetwork{c, wc})
	if s != nil {
		_ = s.Close()
	}
	lock.Release()
}

// AwaitLogin waits for a new login of a connector that is not logged in:
// it releases lock, the connector's data directory lock (nil if not held),
// so `middlebird <network> login` can take it while `middlebird serve` goes on
// serving the other connectors. Every poll it takes the lock back for a
// moment and asks found whether a new login is stored; once found says so,
// it returns the lock, held. It returns nil when ctx ends first.
func AwaitLogin(ctx context.Context, dir string, lock *flock.Lock, errLocked error, poll time.Duration, found func() bool) *flock.Lock {
	lock.Release()
	for clock.Sleep(ctx, poll) {
		l, err := flock.AcquireDir(dir, errLocked)
		if err != nil {
			continue // a login is in progress
		}
		if found() {
			return l
		}
		l.Release()
	}
	return nil
}

// Logout does a chat connector's logout with its data directory dir
// locked (errLocked when another process holds it): end ends and deletes
// the login session, then network's message index is deleted (with
// deleteMessages) and so are the SQLite files named by files in dir.
func Logout(ctx context.Context, dir, network string, errLocked error, deleteMessages bool, end func() error, files ...string) error {
	lock, err := flock.AcquireDir(dir, errLocked)
	if err != nil {
		return err
	}
	defer lock.Release()
	if err := end(); err != nil {
		return err
	}
	if deleteMessages {
		if err := RemoveNetwork(ctx, dir, network); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := sqlindex.Remove(filepath.Join(dir, f)); err != nil {
			return err
		}
	}
	return nil
}

// RunStatus is a chat connector's run state, from which its connection
// state follows.
type RunStatus interface{ Conn() ConnState }

// Core is the bookkeeping the chat connectors share: their run state R and
// sync statistics Y under one mutex. Embedded in a connector, its Health is
// the connector's. Connectors with a state file keep Y there (see LoadSync).
type Core[R RunStatus, Y any] struct {
	mu   sync.Mutex
	run  R
	sync Y
}

// SetStatus changes the run state.
func (c *Core[R, Y]) SetStatus(f func(*R)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.run)
}

// SetSync changes the sync statistics.
func (c *Core[R, Y]) SetSync(f func(*Y)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.sync)
}

// Snapshot returns the run state and sync statistics.
func (c *Core[R, Y]) Snapshot() (R, Y) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.run, c.sync
}

// Health implements connector.Connector.
func (c *Core[R, Y]) Health(context.Context) connector.Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.run.Conn().Health
}

// kvSync is the state file key of the sync statistics.
const kvSync = "sync"

// LoadSync reads the sync statistics saved in the state file st.
func (c *Core[R, Y]) LoadSync(ctx context.Context, st sqlindex.StateDB) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = st.GetJSON(ctx, kvSync, &c.sync)
}

// SaveSync saves the sync statistics in the state file st.
func (c *Core[R, Y]) SaveSync(ctx context.Context, st sqlindex.StateDB) {
	_, y := c.Snapshot()
	_ = st.SetJSON(ctx, kvSync, y)
}
