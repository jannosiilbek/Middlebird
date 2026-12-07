// Package telegram connects Middlebird to the user's own Telegram account through
// the MTProto client API (github.com/gotd/td, pure Go). The Bot API cannot
// read personal chats, so Middlebird logs in as the user, like Telegram Desktop.
//
// inbox_reply (scope inbox:send or telegram:send) sends as the user. On first
// start it indexes every dialog and its
// most recent messages. The rest of the history, which Telegram keeps
// server-side, follows in the background (see messaging.StartHistory), and a
// reader paging past what is indexed fetches it early. Live
// updates go through gotd's updates engine with its state persisted in
// telegram.db, so updates missed while Middlebird was stopped are fetched on the
// next start. Every request passes through flood-wait and rate-limit
// middleware, since Telegram enforces per-method limits.
package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/version"
	"golang.org/x/time/rate"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "telegram"
	// Version is the connector version.
	Version = "0.1.0"
	// DeviceName is shown in Telegram under Settings → Devices.
	DeviceName = "Middlebird"

	stateFile = "telegram.db"

	// recentPerChat is how many recent messages the initial sync indexes per
	// conversation; older ones are fetched on demand.
	recentPerChat = 100
	historyBatch  = 100

	kvSelf = "self"
)

// Connector implements connector.Connector.
type Connector struct {
	connector.SourceOnly
	messaging.Core[runState, syncStats]

	log  *slog.Logger
	dir  string
	lock *flock.Lock

	secrets secrets.Store
	sess    sessionStorage
	msgs    *messaging.Store
	st      *state
	net     *messaging.NetworkConfig

	self  atomic.Int64
	api   atomic.Pointer[tg.Client]
	gaps  atomic.Pointer[updates.Manager]
	write *messaging.WriteConfig
	bfMu  sync.Mutex // one history fetch at a time

	// dialogs holds the conversation IDs of the account's own chats, from the
	// dialog list and live messages; only these get older history.
	dialogs sync.Map

	bg connector.Background
}

type runState struct {
	configured  bool
	loggedIn    bool
	connected   bool
	problem     string
	displayName string
	username    string
	connectedAt time.Time
}

type syncStats struct {
	Dialogs         int       `json:"dialogs"`
	InitialComplete bool      `json:"initial_complete"`
	FinishedAt      time.Time `json:"finished_at"`
}

// New returns the Telegram connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default()}
	c.net = &messaging.NetworkConfig{
		Network:  ID,
		Title:    "Telegram",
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
		Title:   "Telegram",
		Version: Version,
		Description: "The user's Telegram private chats, groups, supergroups and channels: a local, searchable index, and sending as the user. " +
			"Middlebird is logged in as the user (like Telegram Desktop); it never marks messages as read. " +
			"Its messages are read and answered through the inbox_* tools.",
		Capabilities: []string{"messaging_source", "read", "send"},
	}
}

// Start opens the local stores and connects in the background. Until
// Telegram is set up and logged in, it waits for `middlebird telegram setup` and
// `middlebird telegram login` and connects once both are done.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	c.secrets = env.Secrets
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.net.StartHistory(c.log)
	_, _, err := loadCredentials(c.secrets)
	configured, loggedIn := err == nil, c.sess.Has()
	c.SetStatus(func(s *runState) { s.configured, s.loggedIn = configured, configured && loggedIn })
	switch {
	case !configured:
		c.log.Warn("telegram is not set up; run `middlebird telegram setup` and `middlebird telegram login`")
	case !loggedIn:
		c.log.Warn("telegram is not logged in; run `middlebird telegram login`")
	}
	if !configured || !loggedIn {
		// Free the session lock now, so `middlebird telegram login` can run while
		// the daemon keeps serving other connectors (see awaitLogin).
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
	c.sess = newSessionStorage(c.secrets, dir)
	c.loadPersisted(ctx)
	return nil
}

// ErrLocked means another Middlebird process holds the Telegram session.
var ErrLocked = errors.New("the Telegram session is in use by another middlebird process (stop `middlebird serve` first)")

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
	messaging.Release(c.net, c.write, c.lock, c.msgs)
	c.lock, c.msgs = nil, nil
}

func (c *Connector) selfID() int64 { return c.self.Load() }

// newClient builds a gotd client with Middlebird's session storage and the
// flood-wait and rate-limit middleware.
func newClient(appID int, appHash string, sess sessionStorage, handler telegram.UpdateHandler) *telegram.Client {
	return telegram.NewClient(appID, appHash, telegram.Options{
		SessionStorage: sess,
		UpdateHandler:  handler,
		Middlewares: []telegram.Middleware{
			// Waits out FLOOD_WAIT and similar errors (up to 5 minutes) and retries.
			floodwait.NewSimpleWaiter().WithMaxRetries(5).WithMaxWait(5 * time.Minute),
			// Stays well below Telegram's limits to begin with.
			ratelimit.New(rate.Every(250*time.Millisecond), 4),
		},
		Device: telegram.DeviceConfig{
			DeviceModel:    DeviceName,
			SystemVersion:  "macOS",
			AppVersion:     version.String(),
			SystemLangCode: "en",
			LangCode:       "en",
		},
	})
}

var errNotAuthorized = errors.New("not logged in")

// newLoginPoll is how often a connector without a usable login checks for
// a new one.
var newLoginPoll = 15 * time.Second

// awaitLogin waits until Telegram is set up and a session other than dead
// (nil: any) is stored, with the session lock free meanwhile (see
// messaging.AwaitLogin). It returns false when ctx ends first.
func (c *Connector) awaitLogin(ctx context.Context, dead []byte) bool {
	c.lock = messaging.AwaitLogin(ctx, c.dir, c.lock, ErrLocked, newLoginPoll, func() bool {
		_, _, credErr := loadCredentials(c.secrets)
		sess, err := c.sess.Get()
		found := credErr == nil && err == nil && !bytes.Equal(sess, dead)
		c.SetStatus(func(s *runState) {
			s.configured = credErr == nil
			if found {
				s.loggedIn, s.problem = true, ""
			}
		})
		return found
	})
	if c.lock != nil {
		c.log.Info("telegram: new login found; connecting")
	}
	return c.lock != nil
}

// run keeps the connection up until ctx is cancelled, reconnecting with
// backoff. Without credentials or a valid session it waits for a new
// login.
func (c *Connector) run(ctx context.Context) {
	if c.lock == nil && !c.awaitLogin(ctx, nil) {
		return
	}
	b := connector.SessionBackoff()
	for ctx.Err() == nil {
		appID, appHash, err := loadCredentials(c.secrets)
		if err != nil {
			// The credentials were deleted while Middlebird runs.
			c.SetStatus(func(s *runState) { s.configured, s.loggedIn = false, false })
			if !c.awaitLogin(ctx, nil) {
				return
			}
			continue
		}
		start := time.Now()
		err = c.runOnce(ctx, appID, appHash)
		c.SetStatus(func(s *runState) { s.connected = false })
		c.api.Store(nil)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNotAuthorized) || auth.IsUnauthorized(err) || tgerr.Is(err, "AUTH_KEY_UNREGISTERED", "SESSION_REVOKED", "USER_DEACTIVATED") {
			c.SetStatus(func(s *runState) {
				s.loggedIn, s.problem = false, "logged out (the session was ended from another device or expired): run `middlebird telegram login` again"
			})
			c.log.Error("telegram session invalid; waiting for a new `middlebird telegram login`", "err", err)
			dead, _ := c.sess.Get()
			if !c.awaitLogin(ctx, dead) {
				return
			}
			b.Reset()
			continue
		}
		if !b.Retry(ctx, c.net.Pacer(), start, err, c.log, "telegram") {
			return
		}
	}
}

func (c *Connector) runOnce(ctx context.Context, appID int, appHash string) error {
	d := tg.NewUpdateDispatcher()
	c.registerHandlers(d)
	gaps := updates.New(updates.Config{
		Handler:          d,
		Storage:          c.st,
		AccessHasher:     c.st,
		UserAccessHasher: c.st,
		OnChannelTooLong: func(id int64) {
			c.log.Warn("telegram: channel update gap too long; recent messages may be missing until the chat is read", "channel", id)
		},
	})
	client := newClient(appID, appHash, c.sess, gaps)
	c.gaps.Store(gaps)
	defer c.gaps.Store(nil)
	return client.Run(ctx, func(ctx context.Context) error {
		st, err := client.Auth().Status(ctx)
		if err != nil {
			return err
		}
		if !st.Authorized {
			return errNotAuthorized
		}
		c.self.Store(st.User.ID)
		_ = c.st.SetJSON(ctx, kvSelf, st.User.ID)
		c.api.Store(client.API())
		c.SetStatus(func(s *runState) {
			s.connected, s.loggedIn, s.problem, s.connectedAt = true, true, "", time.Now()
			s.displayName, s.username = userName(st.User), st.User.Username
		})
		c.log.Info("telegram connected")
		go c.initialSync(ctx, client.API())
		return gaps.Run(ctx, client.API(), st.User.ID, updates.AuthOptions{})
	})
}

// initialSync indexes all dialogs, then the recent messages of every
// conversation not yet fetched. It is resumable: progress is persisted, and
// a flood wait longer than the middleware sits out pauses it until it is
// over.
func (c *Connector) initialSync(ctx context.Context, api *tg.Client) {
	convs, err := c.syncDialogs(ctx, api)
	for {
		limited, ok := connector.SleepOut(ctx, c.net.Pacer().Observe(err))
		if !limited {
			break
		}
		if !ok {
			return
		}
		convs, err = c.syncDialogs(ctx, api)
	}
	if err != nil {
		if ctx.Err() == nil {
			c.log.Error("telegram: dialog sync failed", "err", err)
		}
		return
	}
	c.SetSync(func(y *syncStats) { y.Dialogs = len(convs) })
	c.SaveSync(ctx, c.st.StateDB)
	// The first batch of each conversation; a rate-limited one is left to
	// the history runner.
	if !connector.ForEachPaced(ctx, convs, func(conv string) error {
		if b, err := c.st.backfill(ctx, conv); err == nil && b.Fetched == 0 && !b.Complete {
			_, err = c.fetchOlder(ctx, api, conv)
			return err
		}
		return nil
	}, func(_ string, err error) { c.log.Warn("telegram: history fetch failed", "err", err) }) {
		return
	}
	c.SetSync(func(y *syncStats) { y.InitialComplete, y.FinishedAt = true, time.Now().UTC() })
	c.SaveSync(ctx, c.st.StateDB)
	c.log.Info("telegram initial sync complete", "dialogs", len(convs))
}

// syncDialogs walks the dialog list, storing conversations with their
// unread counts, archive state, names and latest message, each dialog in one
// batch. It returns the conversation IDs, most recent first.
func (c *Connector) syncDialogs(ctx context.Context, api *tg.Client) ([]string, error) {
	var convs []string
	// Every dialog of a page carries the page's entities; store each once.
	seenUsers, seenChats, seenChannels := map[int64]bool{}, map[int64]bool{}, map[int64]bool{}
	iter := query.GetDialogs(api).BatchSize(100).Iter()
	for iter.Next(ctx) {
		e := iter.Value()
		var convID string
		err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
			if err := c.storeEntities(ctx, b, unseen(seenUsers, e.Entities.Users()), unseen(seenChats, e.Entities.Chats()),
				unseen(seenChannels, e.Entities.Channels())); err != nil {
				return err
			}
			var err error
			convID, err = c.storeDialog(ctx, b, e)
			return err
		})
		if err != nil {
			return nil, err
		}
		if convID != "" {
			c.dialogs.Store(convID, true)
			convs = append(convs, convID)
		}
	}
	return convs, iter.Err()
}

// unseen returns the entities of m whose IDs are not in seen yet, and adds
// them to seen.
func unseen[T any](seen map[int64]bool, m map[int64]T) map[int64]T {
	out := make(map[int64]T, len(m))
	for id, v := range m {
		if !seen[id] {
			seen[id] = true
			out[id] = v
		}
	}
	return out
}

// storeDialog stores a dialog's conversation and latest message and
// returns its conversation ID ("" for dialogs that are not conversations).
func (c *Connector) storeDialog(ctx context.Context, b *messaging.Batch, e dialogs.Elem) (string, error) {
	dlg, ok := e.Dialog.(*tg.Dialog)
	if !ok {
		return "", nil
	}
	convID := peerConvID(dlg.Peer)
	if convID == "" {
		return "", nil
	}
	typ := convTypeOf(convID)
	if ch, ok := dlg.Peer.(*tg.PeerChannel); ok {
		if channel, ok := e.Entities.Channel(ch.ChannelID); ok {
			typ = channelType(channel)
		}
	}
	folder, _ := dlg.GetFolderID()
	conv := messaging.Conversation{ID: convID, Type: typ, UnreadCount: dlg.UnreadCount, Archived: folder == 1}
	if e.Last != nil {
		conv.LastMessageAt = time.Unix(int64(e.Last.GetDate()), 0).UTC()
	}
	if err := b.UpsertConversation(ctx, conv, messaging.RankAddress); err != nil {
		return "", err
	}
	if last, ok := e.Last.(*tg.Message); ok {
		if _, err := c.ingest(ctx, b, last, false); err != nil {
			return "", err
		}
	}
	return convID, nil
}

// backfill is the messaging.NetworkConfig hook: fetch the next older batch.
// The index also has a conversation for every chat a message forwards from or
// mentions (see storeEntities). Those are not the user's chats: fetching them
// would crawl Telegram from channel to channel, so they count as complete.
func (c *Connector) backfill(ctx context.Context, convID string) (int, error) {
	api := c.api.Load()
	if api == nil {
		return 0, messaging.ErrHistoryNotConnected(c.net.Title)
	}
	if _, mine := c.dialogs.Load(convID); !mine {
		return 0, nil
	}
	return c.fetchOlder(ctx, api, convID)
}

// fetchOlder indexes the batch of messages older than the oldest fetched so
// far (the newest batch on the first call) and records progress.
func (c *Connector) fetchOlder(ctx context.Context, api *tg.Client, convID string) (int, error) {
	c.bfMu.Lock()
	defer c.bfMu.Unlock()
	b, err := c.st.backfill(ctx, convID)
	if err != nil || b.Complete {
		return 0, err
	}
	peer, err := c.inputPeer(ctx, convID)
	if err != nil {
		return 0, err
	}
	res, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (tg.MessagesMessagesClass, error) {
		return api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, OffsetID: b.OldestID, Limit: historyBatch})
	})
	if err != nil {
		return 0, err
	}
	msgs, users, chats := unpackMessages(res)
	added := 0
	err = c.msgs.Batch(ctx, func(tx *messaging.Batch) error {
		added = 0
		if err := c.storeEntities(ctx, tx, users, chats.chats, chats.channels); err != nil {
			return err
		}
		for _, m := range msgs {
			ok, err := c.ingest(ctx, tx, m, false)
			if err != nil {
				return err
			}
			if ok {
				added++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, m := range msgs {
		if id := m.GetID(); b.OldestID == 0 || id < b.OldestID {
			b.OldestID = id
		}
	}
	b.Fetched += len(msgs)
	b.Complete = len(msgs) < historyBatch
	if err := c.st.setBackfill(ctx, convID, b); err != nil {
		return added, err
	}
	if added == 0 && !b.Complete {
		// Only service messages in this batch; report progress so callers retry.
		added = len(msgs)
	}
	return added, nil
}

type chatMaps struct {
	chats    map[int64]*tg.Chat
	channels map[int64]*tg.Channel
}

func unpackMessages(res tg.MessagesMessagesClass) ([]tg.MessageClass, map[int64]*tg.User, chatMaps) {
	var msgs []tg.MessageClass
	var users []tg.UserClass
	var chats []tg.ChatClass
	switch r := res.(type) {
	case *tg.MessagesMessages:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesMessagesSlice:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	case *tg.MessagesChannelMessages:
		msgs, users, chats = r.Messages, r.Users, r.Chats
	}
	um := map[int64]*tg.User{}
	for _, u := range users {
		if u, ok := u.(*tg.User); ok {
			um[u.ID] = u
		}
	}
	cm := chatMaps{chats: map[int64]*tg.Chat{}, channels: map[int64]*tg.Channel{}}
	for _, ch := range chats {
		switch ch := ch.(type) {
		case *tg.Chat:
			cm.chats[ch.ID] = ch
		case *tg.Channel:
			cm.channels[ch.ID] = ch
		}
	}
	return msgs, um, cm
}

// inputPeer resolves a conversation ID to an addressable peer.
func (c *Connector) inputPeer(ctx context.Context, convID string) (tg.InputPeerClass, error) {
	kind, id, err := parseConvID(convID)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "user":
		if id == c.selfID() {
			return &tg.InputPeerSelf{}, nil
		}
		h, ok, err := c.st.GetUserAccessHash(ctx, c.selfID(), id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("no access details for %s from Telegram yet; they arrive with the next sync", convID)
		}
		return &tg.InputPeerUser{UserID: id, AccessHash: h}, nil
	case "chat":
		return &tg.InputPeerChat{ChatID: id}, nil
	default:
		h, ok, err := c.st.GetChannelAccessHash(ctx, c.selfID(), id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("no access details for %s from Telegram yet; they arrive with the next sync", convID)
		}
		return &tg.InputPeerChannel{ChannelID: id, AccessHash: h}, nil
	}
}

// pace keeps Middlebird's history requests to Telegram at one per 1 to 1.5
// seconds, on top of the client middleware that keeps every request below
// 4 a second and sits out flood waits of up to 5 minutes. A longer flood
// wait pauses the background for as long as Telegram asked.
var pace = connector.Pace{
	Every: time.Second, Jitter: 0.5,
	Cooldown: 5 * time.Minute, MaxCooldown: 6 * time.Hour,
	Limited: func(err error) (bool, time.Duration) {
		if d, ok := tgerr.AsFloodWait(err); ok {
			return true, d
		}
		return tgerr.Is(err, "PEER_FLOOD"), 0
	},
}

// Telegram's service account (login codes, notices) does not read replies;
// private chats open by user ID.
func init() {
	messaging.RegisterNetwork(ID, messaging.NetworkRules{
		ReadsReplies: func(rest string) bool { return rest != "user777000" },
		AppURL: func(rest string) string {
			if n, ok := strings.CutPrefix(rest, "user"); ok && messaging.IsDigits(n) {
				return "tg://user?id=" + n
			}
			return ""
		},
	})
}

// ChatConfig implements messaging.ChatConnector.
func (c *Connector) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) {
	return c.net, c.write
}
