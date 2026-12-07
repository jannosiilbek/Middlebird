// Package linkedin connects Middlebird to the user's own LinkedIn messages
// through linkedingo (go.mau.fi/mautrix-linkedin/pkg/linkedingo), the Go
// client inside the mautrix-linkedin bridge. LinkedIn has no messaging API
// for personal inboxes, so Middlebird acts as the user's logged-in browser: it
// reuses the cookies of a linkedin.com session the user copies from Chrome
// (`middlebird linkedin login`) and calls the same private Voyager/GraphQL
// endpoints and realtime event stream as the LinkedIn web app.
//
// On first start it indexes every inbox conversation and its most recent
// messages; the rest of the history follows in the background (see
// messaging.StartHistory), and a reader paging back fetches it early. Live
// messages arrive over LinkedIn's realtime stream, and changes made while
// Middlebird was stopped are caught up with LinkedIn's conversations sync token.
// inbox_reply (scope inbox:send or linkedin:send) sends as the user.
package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

const (
	// ID is the connector ID and ID namespace.
	ID = "linkedin"
	// Version is the connector version.
	Version = "0.1.0"

	stateFile = "linkedin.db"

	// historyBatch is how many messages one history request fetches, as the
	// LinkedIn web app does. The initial sync fetches one batch per
	// conversation; older ones are fetched on demand.
	historyBatch = 20
	// sessionPoll is how often a logged-out connector looks for a new
	// session from `middlebird linkedin login`.
	sessionPoll = 15 * time.Second

	kvSyncToken = "sync_token"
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
	write   *messaging.WriteConfig

	bfMu    sync.Mutex // one history fetch at a time
	catchUp chan struct{}

	mu      sync.Mutex
	cli     api
	self    string // Middlebird person ID of the user
	sessRaw string // the session as loaded, to notice a new login

	bg connector.Background
}

type runState struct {
	loggedIn    bool
	connected   bool
	problem     string
	displayName string
	connectedAt time.Time
}

type syncStats struct {
	Conversations   int       `json:"conversations"`
	InitialComplete bool      `json:"initial_complete"`
	IngestVersion   int       `json:"ingest_version"` // see ingestVersion
	FinishedAt      time.Time `json:"finished_at"`
}

// New returns the LinkedIn connector. It does nothing until Start.
func New() *Connector {
	c := &Connector{log: slog.Default(), catchUp: make(chan struct{}, 1)}
	c.net = &messaging.NetworkConfig{
		Network:  ID,
		Title:    "LinkedIn",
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
		Title:   "LinkedIn",
		Version: Version,
		Description: "The user's LinkedIn messages (direct conversations, group conversations and InMail): a local, searchable index, and sending as the user. " +
			"Middlebird uses the user's own linkedin.com browser session; it never marks messages as read. " +
			"Its messages are read and answered through the inbox_* tools.",
		Capabilities: []string{"messaging_source", "read", "send"},
	}
}

// Start opens the local stores and connects in the background. Without a
// session it waits for `middlebird linkedin login` and connects once it has one.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.log = env.Logger
	c.secrets = env.Secrets
	if err := c.open(ctx, env.DataDir); err != nil {
		return err
	}
	c.net.StartHistory(c.log)
	if !c.sess.has() {
		c.log.Warn("linkedin is not logged in; run `middlebird linkedin login`")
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

// ErrLocked means another Middlebird process holds the LinkedIn connector's data.
var ErrLocked = errors.New("the LinkedIn connector is in use by another middlebird process (stop `middlebird serve` first)")

func (c *Connector) loadPersisted(ctx context.Context) {
	c.LoadSync(ctx, c.st.StateDB)
	if s, _, ok, _ := c.sess.load(); ok && s.ProfileID != "" {
		c.self = ID + ":" + s.ProfileID
		c.SetStatus(func(r *runState) { r.displayName = s.Name })
	}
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

func (c *Connector) selfID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self
}

func (c *Connector) client() api {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cli
}

// requestCatchUp asks the connection loop to fetch changed conversations.
func (c *Connector) requestCatchUp() {
	select {
	case c.catchUp <- struct{}{}:
	default:
	}
}

var errLoggedOut = errors.New("logged out")

// run keeps a session connected until ctx is cancelled. Without a valid
// session it polls for a new one, so a login takes effect without a
// restart of `middlebird serve`.
func (c *Connector) run(ctx context.Context) {
	b := connector.SessionBackoff()
	failed := "" // raw form of a session LinkedIn rejected
	for ctx.Err() == nil {
		sess, raw, ok, err := c.sess.load()
		switch {
		case err != nil:
			c.SetStatus(func(s *runState) { s.loggedIn, s.problem = false, err.Error() })
		case !ok:
			c.SetStatus(func(s *runState) { s.loggedIn, s.problem = false, "" })
		case raw == failed:
			// Still the rejected session; wait for a new login.
		default:
			c.mu.Lock()
			c.sessRaw, c.self = raw, ID+":"+sess.ProfileID
			c.mu.Unlock()
			c.SetStatus(func(r *runState) { r.displayName, r.loggedIn, r.problem = sess.Name, true, "" })
			start := time.Now()
			err := c.runSession(ctx, sess)
			c.mu.Lock()
			c.cli = nil
			c.mu.Unlock()
			c.SetStatus(func(r *runState) { r.connected = false })
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errLoggedOut) || isAuthError(err) {
				failed = raw
				c.SetStatus(func(s *runState) {
					s.loggedIn = false
					s.problem = "LinkedIn ended the session (it expired, or you logged out or changed your password): run `middlebird linkedin login` again"
				})
				c.log.Error("linkedin session rejected", "err", err)
				continue
			}
			if err == nil {
				// A new login replaced the session; connect with it right away.
				b.Reset()
				continue
			}
			if !b.Retry(ctx, c.net.Pacer(), start, err, c.log, "linkedin") {
				return
			}
			continue
		}
		if !clock.Sleep(ctx, sessionPoll) {
			return
		}
	}
}

// runSession connects with one session and returns when it ends: nil when
// a newer login replaced it, errLoggedOut or an auth error when LinkedIn
// rejected it, any other error to retry.
func (c *Connector) runSession(ctx context.Context, sess session) error {
	checkpoint, err := c.checkpoint(ctx)
	if err != nil {
		return err
	}
	token := checkpoint.Token
	if checkpoint.Since.IsZero() {
		// Older installs stored only the provider token.
		token, err = c.st.KV(ctx, kvSyncToken)
		if err != nil {
			return err
		}
	}
	ended := make(chan error, 1)
	end := func(err error) {
		select {
		case ended <- err:
		default:
		}
	}
	zctx := c.zerologContext(ctx)
	lc, jar, err := sess.newClient(zctx, token, linkedingo.Handlers{
		ClientConnection: func(context.Context, *linkedingo.ClientConnection) {
			c.SetStatus(func(s *runState) { s.connected, s.connectedAt = true, time.Now() })
			c.log.Info("linkedin connected")
			// Catch up on anything missed while the stream was down.
			c.requestCatchUp()
		},
		TransientDisconnect: func(_ context.Context, err error) {
			c.SetStatus(func(s *runState) { s.connected = false })
			c.log.Warn("linkedin realtime stream interrupted; reconnecting", "err", err)
		},
		BadCredentials: func(_ context.Context, err error) { end(errors.Join(errLoggedOut, err)) },
		UnknownError:   func(_ context.Context, err error) { end(err) },
		DecoratedEvent: c.onDecoratedEvent,
	})
	if err != nil {
		return errLoggedOut
	}
	cli := safeAPI{c: lc, pace: c.net.Pacer()}
	// Check the session before anything else, so a stale login fails fast.
	profile, err := cli.GetCurrentUserProfile(ctx)
	if err != nil {
		return err
	}
	if profile == nil || profile.MiniProfile.EntityURN.ID() != sess.ProfileID {
		return errLoggedOut
	}
	c.mu.Lock()
	c.cli = cli
	c.mu.Unlock()

	sctx, cancel := context.WithCancel(zctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		lc.RealtimeDisconnect()
		wg.Wait()
		cur, raw, ok, _ := c.sess.load()
		c.saveCookies(jar, cur, raw, ok)
	}()
	if err := lc.RealtimeConnect(sctx); err != nil {
		return err
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.syncLoop(sctx, cli); err != nil && sctx.Err() == nil {
			end(err)
		}
	}()

	check := time.NewTicker(sessionPoll)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-ended:
			return err
		case <-check.C:
			cur, raw, ok, _ := c.sess.load()
			if ok && raw != c.loadedRaw() {
				c.log.Info("linkedin: new login found; reconnecting with it")
				return nil
			}
			c.saveCookies(jar, cur, raw, ok)
		}
	}
}

func (c *Connector) loadedRaw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessRaw
}

// saveCookies persists cookies LinkedIn refreshed during the session into
// the stored session cur (raw as loaded, ok whether there is one), unless a
// new login replaced it meanwhile. The caller loads it, so one Keychain read
// per check serves both the new-login check and this.
func (c *Connector) saveCookies(jar *linkedingo.StringCookieJar, cur session, raw string, ok bool) {
	if !ok || raw != c.loadedRaw() {
		return
	}
	h := cookieHeader(jar)
	if h == "" || h == cur.Cookie || jar.GetCookie("li_at") == "" {
		return
	}
	cur.Cookie = h
	newRaw, err := c.sess.store(cur)
	if err != nil {
		c.log.Warn("linkedin: saving refreshed cookies failed", "err", err)
		return
	}
	c.mu.Lock()
	c.sessRaw = newRaw
	c.mu.Unlock()
}

// syncLoop runs the initial sync once, then catches up whenever asked
// (after every realtime (re)connect and on conversation-change events).
func (c *Connector) syncLoop(ctx context.Context, cli api) error {
	if err := c.initialSync(ctx, cli); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.catchUp:
			if err := c.catchUpChanges(ctx, cli); err != nil {
				return err
			}
		}
	}
}

// zerologContext routes linkedingo's warnings and errors into Middlebird's log.
func (c *Connector) zerologContext(ctx context.Context) context.Context {
	zl := zerolog.New(logWriter{c.log}).Level(zerolog.WarnLevel)
	return zl.WithContext(ctx)
}

type logWriter struct{ log *slog.Logger }

func (w logWriter) Write(p []byte) (int, error) {
	if !json.Valid(p) {
		w.log.Warn("linkedingo", "detail", strings.TrimSpace(string(p)))
		return len(p), nil
	}
	var ev map[string]any
	_ = json.Unmarshal(p, &ev)
	msg, _ := ev["message"].(string)
	args := []any{}
	for _, k := range []string{"error", "status", "url"} {
		if v, ok := ev[k]; ok {
			args = append(args, k, v)
		}
	}
	w.log.Warn("linkedingo: "+msg, args...)
	return len(p), nil
}

var _ io.Writer = logWriter{}

// ChatConfig implements messaging.ChatConnector.
func (c *Connector) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) {
	return c.net, c.write
}
