// Package whatsapp connects Middlebird to the user's WhatsApp account as a linked
// device (like WhatsApp Web), using the whatsmeow library.
//
// Messages from history sync and live traffic are indexed into a local
// messaging.Store, which the inbox tools read; inbox_reply (scope inbox:send
// or whatsapp:send) sends on the user's behalf. Middlebird never sends presence,
// typing indicators or read receipts, so the phone keeps its notifications and
// unread state.
package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/wakit"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "whatsapp"
	// Version is the connector version.
	Version = "0.1.0"
	// DeviceName is shown on the phone under Settings → Linked devices.
	DeviceName = "Middlebird"

	sessionFile = "session.db"

	metaSync = "whatsapp.history_sync"
)

func init() {
	store.SetOSInfo(DeviceName, [3]uint32{0, 2, 0})
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	store.DeviceProps.RequireFullSync = proto.Bool(true)
}

// Connector implements connector.Connector.
type Connector struct {
	connector.SourceOnly
	messaging.Core[runState, syncStats]

	log  *slog.Logger
	dir  string
	lock *flock.Lock

	sessions *sqlstore.Container
	msgs     *messaging.Store
	client   *whatsmeow.Client
	net      *messaging.NetworkConfig
	write    *messaging.WriteConfig

	bfMu     sync.Mutex       // one history request at a time (see backfill)
	odMu     sync.Mutex       // guards onDemand
	lidMu    sync.Mutex       // one joinLIDs at a time
	onDemand *onDemandRequest // the history request waiting for the phone

	// Background work (directory refreshes) is cancelled and awaited on Stop.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bg       sync.WaitGroup
}

type runState struct {
	linked          bool
	connected       bool
	account         types.JID
	pushName        string
	lastConnectedAt time.Time
	problem         string // set when the session is unusable (logged out, banned, replaced)
}

// New returns the WhatsApp connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default()}
	c.net = &messaging.NetworkConfig{
		Network:  ID,
		Title:    "WhatsApp",
		Status:   c.accountStatus,
		Backfill: c.backfill,
		Download: c.download,
		Pace:     pace,
	}
	c.write = c.newWriteConfig()
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "WhatsApp",
		Version: Version,
		Description: "The user's WhatsApp chats and groups: a local, searchable index of their messages, and sending as the user. " +
			"Middlebird is linked to the user's WhatsApp account as a device; it never marks chats as read or shows the user online. " +
			"Its messages are read and answered through the inbox_* tools.",
		Capabilities: []string{"messaging_source", "read", "send"},
	}
}

// Start opens the stores and, if a device is linked, connects in the
// background. It never blocks on the network.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.net.StartHistory(c.log)
	c.background(func(ctx context.Context) {
		if n, err := c.msgs.FillAddressNames(ctx, ID, addressName); err != nil {
			c.log.Warn("whatsapp: fill fallback names", "err", err)
		} else if n > 0 {
			c.log.Info("whatsapp: gave unnamed chats and senders their phone number as name", "count", n)
		}
	})
	dev, err := c.sessions.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("load whatsapp session: %w", err)
	}
	if dev.ID == nil {
		c.log.Warn("whatsapp is not linked; run `middlebird whatsapp link`")
		return nil
	}
	c.newClient(dev)
	// Retry a first connection that fails for network reasons in the
	// background, like a dropped one; other failures are final.
	c.client.InitialAutoReconnect = true
	c.background(func(ctx context.Context) {
		if err := c.client.ConnectContext(ctx); err != nil {
			c.log.Error("whatsapp connect failed", "err", err)
		}
	})
	return nil
}

// open acquires the session lock and opens both databases.
func (c *Connector) open(ctx context.Context, dir string) error {
	c.dir = dir
	c.bgCtx, c.bgCancel = context.WithCancel(context.Background())
	var err error
	if c.lock, c.msgs, err = messaging.OpenConnector(ctx, dir, c.net, c.write, ErrLocked); err != nil {
		c.release()
		return err
	}
	c.sessions, err = wakit.OpenStore(ctx, filepath.Join(dir, sessionFile), "whatsapp session store")
	if err != nil {
		c.release()
		return err
	}
	c.loadSyncStats(ctx)
	return nil
}

func (c *Connector) newClient(dev *store.Device) {
	c.client = whatsmeow.NewClient(dev, wakit.Logger(c.log))
	c.client.EnableAutoReconnect = true
	// Ack messages only after they are stored, so nothing is lost on a crash.
	c.client.SynchronousAck = true
	c.client.AddEventHandlerWithSuccessStatus(c.handleEvent)
	if dev.ID != nil { // nil while pairing; set on events.PairSuccess
		c.SetStatus(func(r *runState) { r.linked, r.account, r.pushName = true, dev.ID.ToNonAD(), dev.PushName })
	}
}

// background runs fn in a goroutine that Stop cancels and waits for.
func (c *Connector) background(fn func(ctx context.Context)) {
	if c.bgCtx == nil || c.bgCtx.Err() != nil {
		return
	}
	c.bg.Add(1)
	go func() {
		defer c.bg.Done()
		fn(c.bgCtx)
	}()
}

// Stop disconnects and closes the stores.
func (c *Connector) Stop(context.Context) error {
	if c.client != nil {
		c.client.Disconnect()
	}
	c.release()
	return nil
}

func (c *Connector) release() {
	if c.bgCancel != nil {
		c.bgCancel()
		c.bg.Wait()
	}
	c.net.StopHistory()
	if c.sessions != nil {
		_ = c.sessions.Close()
		c.sessions = nil
	}
	messaging.Release(c.net, c.write, c.lock, c.msgs)
	c.lock, c.msgs = nil, nil
}

// ErrLocked means another Middlebird process holds the WhatsApp session.
var ErrLocked = errors.New("the WhatsApp session is in use by another middlebird process (stop `middlebird serve` first)")

// ChatConfig implements messaging.ChatConnector.
func (c *Connector) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) {
	return c.net, c.write
}
