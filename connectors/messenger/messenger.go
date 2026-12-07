// Package messenger connects Middlebird to the user's own Facebook Messenger
// account through go.mau.fi/mautrix-meta/pkg/messagix (the protocol client
// behind Beeper's Messenger bridge), used as a library. There is no official
// API for a personal Messenger inbox.
//
// Messenger has two transports, and Middlebird merges both into one index:
//
//   - Lightspeed, the sync protocol messenger.com uses, for unencrypted
//     chats and groups: an inbox snapshot when connecting, then live sync
//     tables over a websocket.
//   - End-to-end encrypted chats (the default for one-to-one chats since
//     2023), which run on the WhatsApp protocol through whatsmeow, with
//     Middlebird registered as one of the account's devices.
//
// The user logs in once with `middlebird messenger login` (Messenger Android
// login: email or phone and password, then any 2FA step, all typed in the
// terminal). If they also enter their secure storage PIN, encrypted chat
// history is restored from Messenger's encrypted backup; otherwise
// encrypted chats are indexed from the moment Middlebird is connected.
// History is fetched lazily when a reader pages past what is indexed, after
// an initial sync of the thread list and the recent messages of the most
// recently active conversations.
//
// inbox_reply (scope inbox:send or messenger:send) sends as the user. Middlebird
// never marks chats as read and never sends typing indicators.
package messenger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/wakit"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "messenger"
	// Version is the connector version.
	Version = "0.1.0"

	stateFile   = "messenger.db"
	devicesFile = "e2ee.db"

	// recentChats is how many of the most recently active conversations
	// get their recent messages indexed by the initial sync; others are
	// fetched on demand.
	recentChats = 50
	// maxThreadPages bounds the initial walk of the thread list.
	maxThreadPages = 100
	historyBatch   = 50

	kvSelf = "self"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.SourceOnly
	messaging.Core[runState, syncStats]

	log  *slog.Logger
	dir  string
	lock *flock.Lock

	secrets  secrets.Store
	sessions sessionStorage
	msgs     *messaging.Store
	st       *state
	devices  *sqlstore.Container
	net      *messaging.NetworkConfig
	write    *messaging.WriteConfig

	self   atomic.Int64
	sessMu sync.Mutex
	sess   *session

	cli    atomic.Pointer[messagix.Client]
	e2ee   atomic.Pointer[whatsmeow.Client]
	e2eeMu sync.Mutex
	bfMu   sync.Mutex // one history fetch at a time

	waitMu  sync.Mutex
	waiters map[int64]chan tableResult // history fetches waiting for a message range
	groups  sync.Map                   // encrypted groups whose info was fetched

	bg connector.Background
}

type runState struct {
	loggedIn      bool
	connected     bool
	e2eeConnected bool
	history       bool
	problem       string
	displayName   string
	connectedAt   time.Time
}

type syncStats struct {
	Threads         int       `json:"threads"`
	ThreadsComplete bool      `json:"threads_complete"`
	InitialComplete bool      `json:"initial_complete"`
	FinishedAt      time.Time `json:"finished_at"`
}

// New returns the Messenger connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default(), waiters: map[int64]chan tableResult{}}
	c.net = &messaging.NetworkConfig{
		Network:  ID,
		Title:    "Messenger",
		Status:   c.accountStatus,
		Backfill: c.backfill,
		Pace:     pace,
	}
	c.write = c.newWriteConfig()
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Messenger",
		Version: Version,
		Description: "The user's Facebook Messenger chats and groups, including end-to-end encrypted chats: a local, searchable index, and sending as the user. " +
			"Middlebird is logged in as the user (like the Messenger app on another device); it never marks messages as read. " +
			"Its messages are read and answered through the inbox_* tools.",
		Capabilities: []string{"messaging_source", "read", "send"},
	}
}

// Start opens the local stores and connects in the background. Without a
// session it waits for `middlebird messenger login` and connects once there is one.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	c.secrets = env.Secrets
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.net.StartHistory(c.log)
	sess, err := c.sessions.load()
	switch {
	case err == nil:
		c.setSession(sess)
		c.SetStatus(func(s *runState) { s.loggedIn, s.history, s.displayName = true, sess.historyEnabled(), sess.Name })
	case errors.Is(err, errNoSession):
		c.log.Warn("messenger is not logged in; run `middlebird messenger login`")
	default:
		c.SetStatus(func(s *runState) {
			s.problem = "the stored session cannot be read: run `middlebird messenger logout` and `middlebird messenger login`"
		})
		c.log.Error("messenger session unreadable", "err", err)
	}
	if err != nil {
		// Free the session lock now, so `middlebird messenger login` can run while
		// the daemon keeps serving other connectors (see awaitNewLogin).
		c.lock.Release()
		c.lock = nil
	}
	c.bg.Go(context.Background(), c.run)
	return nil
}

func (c *Connector) open(ctx context.Context, dir string) error {
	c.dir = dir
	var err error
	c.lock, c.msgs, c.st, err = messaging.OpenConnectorState(ctx, dir, c.net, c.write, ErrLocked, stateFile, openState)
	if err != nil {
		return err
	}
	if c.devices, err = wakit.OpenStore(ctx, filepath.Join(dir, devicesFile), "messenger device store"); err != nil {
		c.release()
		return err
	}
	c.sessions = newSessionStorage(c.secrets, dir)
	c.loadPersisted(ctx)
	return nil
}

// ErrLocked means another Middlebird process holds the Messenger session.
var ErrLocked = errors.New("the Messenger session is in use by another middlebird process (stop `middlebird serve` first)")

func (c *Connector) loadPersisted(ctx context.Context) {
	var self int64
	_ = c.st.GetJSON(ctx, kvSelf, &self)
	c.self.Store(self)
	c.LoadSync(ctx, c.st.StateDB)
}

// Stop disconnects and closes the stores.
func (c *Connector) Stop(context.Context) error {
	c.bg.Stop()
	c.release()
	return nil
}

func (c *Connector) release() {
	c.net.StopHistory()
	if c.st != nil {
		_ = c.st.Close()
		c.st = nil
	}
	if c.devices != nil {
		_ = c.devices.Close()
		c.devices = nil
	}
	messaging.Release(c.net, c.write, c.lock, c.msgs)
	c.lock, c.msgs = nil, nil
}

func (c *Connector) selfID() int64 { return c.self.Load() }

func (c *Connector) session() *session {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	return c.sess
}

func (c *Connector) setSession(s *session) {
	c.sessMu.Lock()
	c.sess = s
	c.sessMu.Unlock()
}

// updateSession changes the stored session under the lock and saves it.
func (c *Connector) updateSession(f func(*session)) error {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	if c.sess == nil {
		return errNoSession
	}
	f(c.sess)
	return c.sessions.store(c.sess)
}

// --- connection ---

// Errors that end the connection loop for good: the user must act.
var (
	errNoAnswer   = errors.New("messenger did not send the requested messages")
	errLoggedOut  = errors.New("logged out")
	errCheckpoint = errors.New("facebook requires a security check")
	errReconnect  = errors.New("reconnect requested")
)

// run keeps the connection up until ctx is cancelled, reconnecting with
// backoff. Without a valid session it waits for a new login; it stops for
// good when Facebook wants a security check.
func (c *Connector) run(ctx context.Context) {
	if c.session() == nil && !c.awaitNewLogin(ctx) {
		return
	}
	b := connector.SessionBackoff()
	for ctx.Err() == nil {
		start := time.Now()
		err := c.runOnce(ctx)
		c.SetStatus(func(s *runState) { s.connected, s.e2eeConnected = false, false })
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, errLoggedOut):
			c.SetStatus(func(s *runState) {
				s.loggedIn, s.problem = false, "logged out (the session was ended from Facebook or expired): run `middlebird messenger login` again"
			})
			c.log.Error("messenger session invalid; waiting for a new `middlebird messenger login`", "err", err)
			if !c.awaitNewLogin(ctx) {
				return
			}
			b.Reset()
			continue
		case errors.Is(err, errCheckpoint):
			c.SetStatus(func(s *runState) {
				s.problem = "Facebook wants the account owner to confirm a security check: open facebook.com or the Messenger app, complete it, then restart `middlebird serve`"
			})
			c.log.Error("messenger checkpoint", "err", err)
			return
		}
		if errors.Is(err, errReconnect) {
			b.Reset()
		}
		if !b.Retry(ctx, c.net.Pacer(), start, err, c.log, "messenger") {
			return
		}
	}
}

// newLoginPoll is how often a logged-out connector checks for a new login.
var newLoginPoll = 15 * time.Second

func sessionKey(s *session) string {
	if s == nil {
		return ""
	}
	b, _ := json.Marshal(s.Cookies)
	return string(b)
}

// awaitNewLogin waits until a session other than the current one (if
// any) is stored, with the session lock free meanwhile (see
// messaging.AwaitLogin), and takes it up. It returns false when ctx ends
// first.
func (c *Connector) awaitNewLogin(ctx context.Context) bool {
	dead := sessionKey(c.session())
	c.lock = messaging.AwaitLogin(ctx, c.dir, c.lock, ErrLocked, newLoginPoll, func() bool {
		sess, err := c.sessions.load()
		if err != nil || sessionKey(sess) == dead {
			return false
		}
		c.setSession(sess)
		c.SetStatus(func(s *runState) {
			s.loggedIn, s.problem, s.history, s.displayName = true, "", sess.historyEnabled(), sess.Name
		})
		c.log.Info("messenger: new login found; connecting")
		return true
	})
	return c.lock != nil
}

// loadErr classifies an error from loading the inbox page.
func loadErr(err error) error {
	switch {
	case errors.Is(err, httpclient.ErrTokenInvalidated), errors.Is(err, httpclient.ErrUserIDIsZero):
		return fmt.Errorf("%w: %w", errLoggedOut, err)
	case errors.Is(err, httpclient.ErrCheckpointRequired), errors.Is(err, httpclient.ErrChallengeRequired),
		errors.Is(err, httpclient.ErrConsentRequired), errors.Is(err, httpclient.ErrAccountSuspended):
		return fmt.Errorf("%w: %w", errCheckpoint, err)
	}
	return err
}

// newClient makes a messagix client for sess.
func (c *Connector) newClient(sess *session) *messagix.Client {
	cli := messagix.NewClient(sess.cookies(), zlog(c.log), &messagix.Config{})
	if cli.MessengerLite != nil {
		cli.MessengerLite.SetNativeSession(sess.NativeSession)
	}
	return cli
}

func (c *Connector) runOnce(ctx context.Context) error {
	sess := c.session()
	cli := c.newClient(sess)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fatal := make(chan error, 1)
	stop := func(err error) {
		select {
		case fatal <- err:
		default:
		}
	}
	cli.SetEventHandler(func(_ context.Context, evt any) { c.handleMetaEvent(ctx, cli, evt, stop) })

	user, tbl, err := cli.LoadMessagesPage(ctx)
	if err != nil {
		return loadErr(err)
	}
	self := user.GetFBID()
	c.self.Store(self)
	_ = c.st.SetJSON(ctx, kvSelf, self)
	_ = c.updateSession(func(s *session) { s.Cookies, s.UserID, s.Name = cli.GetCookies(), self, user.GetName() })
	_ = c.msgs.SetPersonName(ctx, personID(self), user.GetName(), messaging.RankContact)
	c.SetStatus(func(s *runState) { s.displayName = user.GetName() })
	if _, err := c.ingestTable(ctx, tbl, false); err != nil {
		c.log.Warn("messenger: indexing the inbox snapshot failed", "err", err)
	}

	c.cli.Store(cli)
	defer func() {
		cancel() // ends a connectE2EE retry before disconnectE2EE waits for it
		c.cli.Store(nil)
		cli.SetEventHandler(nil)
		cli.Disconnect()
		c.disconnectE2EE()
	}()
	if err := cli.Connect(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-fatal:
		return err
	}
}

// handleMetaEvent handles events from the Lightspeed socket. It runs on the
// socket's goroutine, so it must not wait for socket requests itself.
func (c *Connector) handleMetaEvent(ctx context.Context, cli *messagix.Client, evt any, stop func(error)) {
	switch e := evt.(type) {
	case *table.LSTable:
		res, err := c.ingestTable(ctx, e, true)
		if err != nil {
			stop(fmt.Errorf("indexing Lightspeed update: %w", err))
			return
		}
		c.notifyWaiters(res)
		cli.PostHandlePublishResponse(e)
	case *messagix.ConnectedEvent:
		c.connected()
		c.log.Info("messenger connected")
		go c.connectE2EE(ctx, cli, stop)
		go c.initialSync(ctx, cli)
	case *messagix.ReconnectedEvent:
		c.connected()
		c.log.Info("messenger reconnected")
		go c.connectE2EE(ctx, cli, stop)
	case *messagix.TransientDisconnectEvent:
		c.SetStatus(func(s *runState) { s.connected = false })
	case *messagix.PermanentErrorEvent:
		if websocket.CloseStatus(e.Err) == dgw.CloseStatusUnauthorized {
			stop(fmt.Errorf("%w: %w", errLoggedOut, e.Err))
		} else {
			stop(e.Err)
		}
	}
}

func (c *Connector) connected() {
	c.SetStatus(func(s *runState) { s.connected, s.problem, s.connectedAt = true, "", time.Now() })
}

// --- encrypted chats ---

// ensureDevice sets the client's encrypted-chat device, registering a new
// one with Messenger if Middlebird has none yet.
func (c *Connector) ensureDevice(ctx context.Context, cli *messagix.Client) error {
	sess := c.session()
	self := c.selfID()
	if sess.WADeviceID != 0 {
		dev, err := c.devices.GetDevice(ctx, waTypes.JID{User: strconv.FormatInt(self, 10), Device: sess.WADeviceID, Server: waTypes.MessengerServer})
		if err != nil {
			return err
		}
		if dev != nil {
			cli.SetDevice(dev)
			return nil
		}
		c.log.Warn("messenger: encrypted-chat device missing from the store; registering a new one")
	}
	dev := c.devices.NewDevice()
	if ns := sess.NativeSession; ns != nil {
		dev.FacebookUUID = ns.DeviceID
	}
	cli.SetDevice(dev)
	if err := cli.RegisterE2EE(ctx, self); err != nil {
		return fmt.Errorf("register encrypted-chat device: %w", err)
	}
	if err := dev.Save(ctx); err != nil {
		return err
	}
	if err := c.updateSession(func(s *session) { s.WADeviceID = dev.ID.Device }); err != nil {
		return err
	}
	c.log.Info("messenger: registered encrypted-chat device")
	return nil
}

// connectE2EE connects the encrypted chats, retrying with backoff until it
// works or ctx ends (e.g. while the network is down). A call while another
// one is connecting, or once connected, does nothing.
func (c *Connector) connectE2EE(ctx context.Context, cli *messagix.Client, stop func(error)) {
	if !c.e2eeMu.TryLock() {
		return
	}
	defer c.e2eeMu.Unlock()
	b := connector.Backoff{First: 10 * time.Second, Max: 5 * time.Minute}
	for c.e2ee.Load() == nil {
		err := c.dialE2EE(ctx, cli, stop)
		if err == nil || ctx.Err() != nil {
			return
		}
		c.log.Error("messenger: encrypted chats unavailable; retrying", "err", err, "in", b.Delay())
		if !b.Wait(ctx) {
			return
		}
	}
}

// dialE2EE makes one attempt to connect the encrypted chats.
func (c *Connector) dialE2EE(ctx context.Context, cli *messagix.Client, stop func(error)) error {
	if err := c.ensureDevice(ctx, cli); err != nil {
		return err
	}
	wa, err := cli.PrepareE2EEClient()
	if err != nil {
		return err
	}
	wa.SynchronousAck = true
	wa.AddEventHandlerWithSuccessStatus(func(evt any) bool { return c.handleE2EE(ctx, evt, stop) })
	if err := wa.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	c.e2ee.Store(wa)
	return nil
}

func (c *Connector) disconnectE2EE() {
	c.e2eeMu.Lock()
	defer c.e2eeMu.Unlock()
	if wa := c.e2ee.Swap(nil); wa != nil {
		wa.Disconnect()
	}
}

// resetDevice forgets the encrypted-chat device after Messenger rejected it,
// so the next connection registers a new one.
func (c *Connector) resetDevice(ctx context.Context) {
	if wa := c.e2ee.Load(); wa != nil && wa.Store != nil {
		_ = wa.Store.Delete(ctx)
	}
	_ = c.updateSession(func(s *session) { s.WADeviceID = 0 })
}

func (c *Connector) handleE2EE(ctx context.Context, evt any, stop func(error)) bool {
	switch e := evt.(type) {
	case *events.FBMessage:
		if _, err := c.ingestFB(ctx, e); err != nil {
			c.log.Warn("messenger: indexing an encrypted message failed", "err", err)
			return false
		}
	case *events.Connected:
		c.SetStatus(func(s *runState) { s.e2eeConnected = true })
		c.log.Info("messenger encrypted chats connected")
	case *events.Disconnected:
		c.SetStatus(func(s *runState) { s.e2eeConnected = false })
	case *events.CATRefreshError:
		stop(fmt.Errorf("%w: encrypted chat token refresh failed: %w", errReconnect, e.Error))
	case *events.LoggedOut:
		c.resetDevice(ctx)
		stop(fmt.Errorf("%w: encrypted-chat device was logged out", errReconnect))
	case *events.ConnectFailure:
		if e.Reason == events.ConnectFailureNotFound || e.Reason == events.ConnectFailureClientUnknown {
			c.resetDevice(ctx)
		}
		stop(fmt.Errorf("%w: encrypted chats: %s", errReconnect, e.PermanentDisconnectDescription()))
	case events.PermanentDisconnect:
		stop(fmt.Errorf("%w: encrypted chats: %s", errReconnect, e.PermanentDisconnectDescription()))
	}
	return true
}

// maybeFetchGroupInfo names an encrypted group the first time it is seen
// without a name.
func (c *Connector) maybeFetchGroupInfo(jid waTypes.JID) {
	if _, done := c.groups.LoadOrStore(jid.User, true); done {
		return
	}
	go func() {
		conv, _, _, _ := fbConversation(jid)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if v, err := c.msgs.GetConversation(ctx, conv); err == nil && v.Name != "" {
			return
		}
		wa := c.e2ee.Load()
		if wa == nil {
			return
		}
		info, err := wa.GetGroupInfo(ctx, jid)
		if err != nil {
			return
		}
		_ = c.msgs.SetConversationName(ctx, conv, info.Name, messaging.RankChat)
		for _, p := range info.Participants {
			if key, err := strconv.ParseInt(p.JID.User, 10, 64); err == nil {
				_ = c.st.addMember(ctx, conv, personID(key), p.IsAdmin || p.IsSuperAdmin)
			}
		}
		_ = c.syncMembers(ctx, conv)
	}()
}

// --- initial sync and history ---

// initialSync walks the whole thread list, then indexes the recent messages
// of the most recently active conversations not yet fetched. It is
// resumable: progress is persisted.
func (c *Connector) initialSync(ctx context.Context, cli *messagix.Client) {
	if _, sy := c.Snapshot(); !sy.ThreadsComplete {
		pages := 0
		for ; pages < maxThreadPages && ctx.Err() == nil; pages++ {
			var ks *socket.KeyStoreData
			tbl, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (*table.LSTable, error) {
				k, t, err := cli.FetchMoreThreads(ctx, 1)
				ks = k
				return t, err
			})
			if limited, ok := connector.SleepOut(ctx, err); limited {
				if !ok {
					return
				}
				continue
			}
			if err != nil {
				c.log.Warn("messenger: fetching the thread list failed", "err", err)
				return
			}
			if tbl == nil {
				break
			}
			if _, err := c.ingestTable(ctx, tbl, false); err != nil {
				c.log.Warn("messenger: indexing threads failed", "err", err)
			}
			if ks == nil || !ks.HasMoreBefore {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		c.SetSync(func(y *syncStats) { y.ThreadsComplete = true })
		c.SaveSync(ctx, c.st.StateDB)
	}
	convs, err := c.msgs.ListConversations(ctx, messaging.ConversationQuery{Networks: []string{ID}, Limit: recentChats})
	if err != nil {
		return
	}
	threads := len(convs)
	if st, err := c.msgs.Stats(ctx, ID); err == nil {
		threads = st.Conversations
	}
	c.SetSync(func(y *syncStats) { y.Threads = threads })
	// The first batch of each conversation; a rate-limited one is left to
	// the history runner.
	if !connector.ForEachPaced(ctx, convs, func(conv messaging.Conversation) error {
		if b, err := c.st.backfill(ctx, conv.ID); err == nil && b.Fetched == 0 && !b.Complete {
			_, err = c.fetchOlder(ctx, conv.ID)
			return err
		}
		return nil
	}, func(_ messaging.Conversation, err error) { c.log.Warn("messenger: history fetch failed", "err", err) }) {
		return
	}
	c.SetSync(func(y *syncStats) { y.InitialComplete, y.FinishedAt = true, time.Now().UTC() })
	c.SaveSync(ctx, c.st.StateDB)
	c.log.Info("messenger initial sync complete")
}

// backfill is the messaging.NetworkConfig hook: fetch the next older batch.
func (c *Connector) backfill(ctx context.Context, convID string) (int, error) {
	if c.cli.Load() == nil {
		return 0, messaging.ErrHistoryNotConnected(c.net.Title)
	}
	return c.fetchOlder(ctx, convID)
}

// fetchOlder indexes the batch of messages older than the oldest fetched so
// far (the newest batch on the first call) and records progress. An
// encrypted chat's history is in two places: the encrypted backup, read
// with the secure storage PIN, and the unencrypted thread the chat was
// before Messenger encrypted it, which needs no PIN.
func (c *Connector) fetchOlder(ctx context.Context, convID string) (int, error) {
	c.bfMu.Lock()
	defer c.bfMu.Unlock()
	key, err := parseKey(convID)
	if err != nil {
		return 0, err
	}
	cli := c.cli.Load()
	if cli == nil {
		return 0, errors.New("not connected to Messenger")
	}
	t, _, err := c.st.thread(ctx, convID)
	if err != nil {
		return 0, err
	}
	if !t.E2EE {
		return c.fetchFacebook(ctx, cli, convID, key, ownThread)
	}
	b, err := c.st.backfill(ctx, convID)
	if err != nil {
		return 0, err
	}
	if !b.Complete && c.session().historyEnabled() {
		if n, err := c.fetchEncrypted(ctx, cli, convID, key, t, b); err != nil || n > 0 {
			return n, err
		}
	}
	open, err := c.st.openKey(ctx, key, t)
	if err != nil || open == 0 {
		return 0, err
	}
	return c.fetchFacebook(ctx, cli, convID, open, openThread)
}

// fetchFacebook indexes the next older batch of unencrypted thread
// threadKey into conversation conv (the thread itself, or the encrypted
// chat it became), keeping progress in the progress table (ownThread or openThread).
func (c *Connector) fetchFacebook(ctx context.Context, cli *messagix.Client, conv string, threadKey int64, progress string) (int, error) {
	b, err := c.st.progress(ctx, progress, conv)
	if err != nil || b.Complete {
		return 0, err
	}
	// The thread's messages arrive under the conversation's key.
	key := c.st.mapKey(ctx, threadKey)
	ch := make(chan tableResult, 4)
	c.waitMu.Lock()
	c.waiters[key] = ch
	c.waitMu.Unlock()
	defer func() {
		c.waitMu.Lock()
		delete(c.waiters, key)
		c.waitMu.Unlock()
	}()
	// The first batch of a thread is asked for as Messenger's own clients
	// do, by opening the thread; later ones page back from the oldest.
	var task socket.Task = &socket.CreateThreadTask{ThreadFBID: threadKey, SyncGroup: 1}
	if b.OldestID != "" {
		task = &socket.FetchMessagesTask{ThreadKey: threadKey, ReferenceTimestampMs: b.OldestTS, ReferenceMessageId: b.OldestID, SyncGroup: 1, Cursor: cli.GetCursor(1)}
	}
	resp, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (*table.LSTable, error) { return cli.ExecuteTasks(ctx, task) })
	if err != nil {
		return 0, err
	}
	res, err := c.ingestTable(ctx, resp, false)
	if err != nil {
		return 0, err
	}
	added, rng := res.added[conv], res.ranges[key]
	// The messages usually arrive as a separate sync update; ask once more
	// if they are slow.
	retry, deadline := time.After(10*time.Second), time.After(30*time.Second)
	for rng == nil {
		select {
		case r := <-ch:
			added += r.added[conv]
			rng = r.ranges[key]
		case <-retry:
			if _, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (*table.LSTable, error) { return cli.ExecuteTasks(ctx, task) }); err != nil {
				return added, err
			}
		case <-deadline:
			// Counted as a failure, so the runner gives up on a thread
			// Messenger never answers for instead of asking every hour.
			return added, errNoAnswer
		case <-ctx.Done():
			return added, ctx.Err()
		}
	}
	moved := rng.MinMessageId != b.OldestID
	b.OldestTS, b.OldestID = rng.MinTimestampMs, rng.MinMessageId
	b.Complete = !rng.HasMoreBefore || !moved
	b.Fetched += added
	if err := c.st.setProgress(ctx, progress, conv, b); err != nil {
		return added, err
	}
	if added == 0 && !b.Complete {
		added = 1 // only admin messages in this batch; report progress so callers retry
	}
	return added, nil
}

func (c *Connector) notifyWaiters(res tableResult) {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	for key := range res.ranges {
		if ch, ok := c.waiters[key]; ok {
			select {
			case ch <- res:
			default:
			}
		}
	}
}

// platform is the login flow Middlebird uses: Messenger Android, the only one
// that registers push for encrypted chats.
const platform = types.MessengerLiteAndroid

// ChatConfig implements messaging.ChatConnector.
func (c *Connector) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) {
	return c.net, c.write
}
