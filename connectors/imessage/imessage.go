// Package imessage connects Middlebird to iMessage and SMS through Messages.app on
// the Mac Middlebird runs on.
//
// It reads ~/Library/Messages/chat.db read-only (needs Full Disk Access) and
// mirrors it into a local messaging.Store, which the inbox tools
// read. A background loop watches the database's WAL file and picks up new,
// edited and unsent messages within a second or two; a persisted ROWID
// watermark catches up on whatever arrived while Middlebird was down.
//
// inbox_reply (scope inbox:send or imessage:send) drives Messages.app through
// AppleScript (needs Automation permission for Messages) and confirms each
// send by finding the new outgoing row in chat.db, because AppleScript
// reports success even when Messages drops a message.
package imessage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "imessage"
	// Version is the connector version.
	Version = "0.1.0"

	metaRowID    = "imessage.last_rowid"
	metaEditMark = "imessage.edit_mark"
	metaInitial  = "imessage.initial_complete"
	// metaTapbacks marks that tapbacks older than the watermark, from
	// before Middlebird kept them, were indexed.
	metaTapbacks = "imessage.tapbacks_indexed"

	// selfID is the sender_id of the user's own messages. chat.db does not
	// reliably say which of the user's addresses a message went out from.
	selfID = ID + ":me"
)

// Timing of the watch loop. Variables so tests can shorten them.
var (
	pollInterval   = time.Second      // how often the WAL file is checked
	fullSyncEvery  = 30 * time.Second // safety net when file events are missed
	chatSyncEvery  = 5 * time.Minute  // chat names, members, contacts
	retryOpenEvery = 30 * time.Second // while Full Disk Access is missing
)

// Connector implements connector.Connector.
type Connector struct {
	connector.SourceOnly

	log *slog.Logger
	dir string
	// home is the user's home directory; chat.db, the address book and the
	// attachment staging folder are found under it.
	home string
	lock *flock.Lock

	msgs  *messaging.Store
	net   *messaging.NetworkConfig
	write *messaging.WriteConfig
	// runScript runs an AppleScript with arguments (osascript by default).
	runScript func(ctx context.Context, script string, args ...string) error

	mu       sync.Mutex
	db       *chatDB
	contacts *contacts
	status   runState

	sendMu sync.Mutex // one send at a time, so verification finds the right row

	bg connector.Background
}

type runState struct {
	problem       string // why chat.db cannot be read; empty when fine
	noAccess      bool
	lastRowID     int64
	editMark      int64
	initialDone   bool
	lastSyncAt    time.Time
	lastChatsAt   time.Time
	knownChats    map[string]bool
	contactsCount int
}

// New returns the iMessage connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default(), runScript: osascript}
	c.net = &messaging.NetworkConfig{
		Network:  ID,
		Title:    "iMessage",
		Status:   c.accountStatus,
		Download: c.download,
	}
	c.write = c.newWriteConfig()
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "iMessage",
		Version: Version,
		Description: "The user's iMessage and SMS conversations from Messages.app on this Mac: a local, searchable index of their messages, and sending as the user. " +
			"Middlebird reads the Messages database read-only and sends through Messages.app; it never marks messages as read. " +
			"Its messages are read and answered through the inbox_* tools.",
		Capabilities: []string{"messaging_source", "read", "send"},
	}
}

// Start opens Middlebird's index and starts watching chat.db in the background.
// It does not fail when chat.db is unreadable (no Full Disk Access yet): the
// connector reports down and keeps retrying, so a grant takes effect without
// a restart.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	if c.home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		c.home = h
	}
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.net.StartHistory(c.log)
	c.bg.Go(context.Background(), c.watch)
	return nil
}

func (c *Connector) open(ctx context.Context, dir string) error {
	c.dir = dir
	var err error
	if c.lock, c.msgs, err = messaging.OpenConnector(ctx, dir, c.net, c.write, ErrLocked); err != nil {
		return err
	}
	c.loadState(ctx)
	return nil
}

// ErrLocked means another Middlebird process holds the iMessage index.
var ErrLocked = errors.New("the iMessage index is in use by another middlebird process")

func (c *Connector) chatDBPath() string {
	return filepath.Join(c.home, "Library", "Messages", "chat.db")
}

// Stop stops the watcher and closes the databases.
func (c *Connector) Stop(context.Context) error {
	c.bg.Stop()
	c.net.StopHistory()
	c.mu.Lock()
	if c.db != nil {
		_ = c.db.Close()
		c.db = nil
	}
	c.mu.Unlock()
	messaging.Release(c.net, c.write, c.lock, c.msgs)
	c.lock, c.msgs = nil, nil
	return nil
}

// Health implements connector.Connector.
func (c *Connector) Health(context.Context) connector.Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status.conn(c.db != nil).Health
}

func (c *Connector) chat() *chatDB {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.db
}

// errNotReadable explains why chat.db is unavailable, for tool errors.
func (c *Connector) errNotReadable() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.problem != "" {
		return fmt.Errorf("cannot read the Messages database: %s", c.status.problem)
	}
	return errors.New("the Messages database is still being opened; try again in a few seconds")
}

// ChatConfig implements messaging.ChatConnector.
func (c *Connector) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) {
	return c.net, c.write
}
