package slack

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	sdk "github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

// Connector manages one app socket and a user authorization per workspace.
type Connector struct {
	connector.SourceOnly
	net             messaging.NetworkConfig
	write           messaging.WriteConfig
	dir             string
	keys            secrets.Store
	log             *slog.Logger
	lock            *flock.Lock
	socket, history connector.Background
	online          atomic.Bool
	memberships     sync.Map // team ID to immutable *memberSnapshot
	client          func(workspace) *sdk.Client
}

// New creates a Slack source without opening network connections.
func New() *Connector {
	c := &Connector{}
	c.net.Network, c.net.Title, c.net.MultiAccount = ID, "Slack", c
	c.client = func(w workspace) *sdk.Client { return sdk.New(w.Token, sdk.OptionHTTPClient(httpClient)) }
	c.write.Send = c.send
	return c
}

// Manifest describes the Slack source.
func (*Connector) Manifest() connector.Manifest {
	return connector.Manifest{ID: ID, Title: "Slack", Version: "0.1.0", Description: "Slack conversations across authorized workspaces, read and answered as the signed-in member.", Capabilities: []string{"read", "send"}}
}

// Start opens the index and starts Socket Mode and history catch-up.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	c.keys, c.dir, c.log = env.Secrets, env.DataDir, env.Logger
	lock, _, err := messaging.OpenConnector(ctx, c.dir, &c.net, &c.write, errors.New("another Slack connector is already running"))
	if err != nil {
		return err
	}
	c.lock = lock
	c.socket.Go(context.Background(), c.runSocket)
	c.history.Go(context.Background(), c.reconcile)
	return nil
}

// Stop joins the workers before releasing the index.
func (c *Connector) Stop(context.Context) error {
	c.socket.Stop()
	c.history.Stop()
	messaging.Release(&c.net, &c.write, c.lock, c.net.Store)
	return nil
}

// Health reports the app socket status.
func (c *Connector) Health(context.Context) connector.Health {
	if c.online.Load() {
		return connector.Health{Status: connector.StatusOK, Detail: "Slack Socket Mode connected"}
	}
	return connector.Health{Status: connector.StatusDegraded, Detail: "Slack socket offline or unconfigured; see middlebird slack --help"}
}

// ReplyReady reports whether at least one configured workspace can send.
func (c *Connector) ReplyReady(context.Context) bool {
	// Sending uses Web API; a temporary socket outage does not prevent replies.
	teams, err := teamIDs(c.dir)
	return err == nil && len(teams) > 0
}

// Accounts lists individually authorized workspaces.
func (c *Connector) Accounts(ctx context.Context) ([]messaging.AccountStatus, error) {
	teams, err := teamIDs(c.dir)
	if err != nil {
		return nil, err
	}
	var result []messaging.AccountStatus
	if len(teams) == 0 {
		return result, nil
	}
	summaries, err := c.net.Store.AccountSummaries(ctx, ID)
	if err != nil {
		return nil, err
	}
	for _, team := range teams {
		account := ID + ":" + team
		st, err := c.AccountIdentity(ctx, account)
		if err != nil {
			st = messaging.AccountStatus{ID: account, State: sources.AccountError, Detail: "workspace credentials unavailable; check the system keychain or reconnect"}
		}
		st.Index = summaries[account]
		result = append(result, st)
	}
	return result, nil
}

// AccountIdentity identifies the member entitled to events for a workspace.
func (c *Connector) AccountIdentity(_ context.Context, id string) (messaging.AccountStatus, error) {
	team, ok := strings.CutPrefix(id, ID+":")
	if !ok {
		return messaging.AccountStatus{}, messaging.ErrNotFound
	}
	w, err := load(c.keys, team)
	if err != nil {
		return messaging.AccountStatus{}, err
	}
	state := sources.AccountOK
	detail := w.coverage() + "; read only"
	if w.writable() {
		detail = w.coverage() + "; replies as " + w.User
	}
	if !c.online.Load() {
		state = sources.AccountStarting
		detail += "; socket offline"
	}
	if w.Disabled {
		state = sources.AccountAuthError
		detail = "access revoked; reconnect this Slack workspace"
	}
	return messaging.AccountStatus{ID: w.account(), Alias: w.Name, Name: w.Name, Handle: w.handle(), State: state, Detail: detail, MiddlebirdOnly: c.write.MiddlebirdOnly()}, nil
}
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (c *Connector) runSocket(ctx context.Context) {
	for ctx.Err() == nil {
		var app settings
		if err := getSecret(c.keys, settingsKey, &app); err == nil {
			cl := socketmode.New(sdk.New("", sdk.OptionAppLevelToken(app.AppToken), sdk.OptionHTTPClient(httpClient)))
			c.listen(ctx, cl)
		}
		c.online.Store(false)
		if !pause(ctx, 15*time.Second) {
			return
		}
	}
}
func (c *Connector) listen(ctx context.Context, cl *socketmode.Client) {
	done := make(chan error, 1)
	go func() { done <- cl.RunContext(ctx) }()
	for {
		select {
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				c.log.Warn("Slack socket disconnected; retrying")
			}
			return
		case e := <-cl.Events:
			switch e.Type {
			case socketmode.EventTypeConnected:
				c.online.Store(true)
			case socketmode.EventTypeDisconnect, socketmode.EventTypeConnecting, socketmode.EventTypeInvalidAuth:
				c.online.Store(false)
			case socketmode.EventTypeEventsAPI:
				if e.Request == nil {
					continue
				}
				if err := c.ingest(ctx, e.Request.Payload); err != nil {
					c.log.Warn("Slack event was not committed")
					continue
				}
				if err := cl.AckCtx(ctx, e.Request.EnvelopeID, nil); err != nil {
					c.log.Debug("Slack event acknowledgement deferred")
				}
			}
		}
	}
}
func (c *Connector) send(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	account, channel, ok := strings.Cut(req.Conversation.ID, "/")
	team, qualified := strings.CutPrefix(account, ID+":")
	if !ok || !qualified || !channelID.MatchString(channel) {
		return messaging.Message{}, api.Invalid("invalid Slack conversation ID")
	}
	if req.Attachment != nil {
		return messaging.Message{}, api.Invalid("Slack supports text replies only")
	}
	w, err := authorized(ctx, c.dir, c.keys, team)
	if err != nil {
		return messaging.Message{}, err
	}
	if !w.writable() {
		return messaging.Message{}, api.PermissionDenied("this Slack workspace has not authorized replies")
	}
	channels, err := c.conversationIDs(ctx, w)
	if err != nil {
		return messaging.Message{}, err
	}
	if !slices.Contains(channels, channel) {
		return messaging.Message{}, api.PermissionDenied("this Slack workspace has not authorized sending to this conversation")
	}
	options := []sdk.MsgOption{sdk.MsgOptionText(req.Text, true), sdk.MsgOptionDisableLinkUnfurl(), sdk.MsgOptionDisableMediaUnfurl()}
	var thread string
	if req.ReplyTo != nil {
		parent := req.ReplyTo.ID
		if req.ReplyTo.ReplyToID != "" {
			parent = req.ReplyTo.ReplyToID
		}
		thread, ok = strings.CutPrefix(parent, req.Conversation.ID+"/")
		if !ok || !stampPattern.MatchString(thread) {
			return messaging.Message{}, api.Invalid("invalid Slack thread parent")
		}
		options = append(options, sdk.MsgOptionTS(thread))
	}
	// Reserve the caller's retry key before contacting Slack. An ambiguous timeout or
	// crash leaves the reservation in place so a retry cannot send a second message.
	key := ""
	if req.IdempotencyKey != "" {
		digest := messaging.IdempotencyDigest(req.IdempotencyKey)
		key = fmt.Sprintf("%s/send/%x", w.account(), digest)
		if err := c.net.Store.Batch(ctx, func(b *messaging.Batch) error {
			ok, err := b.ReserveMeta(ctx, key, req.Conversation.ID)
			if err != nil {
				return err
			}
			if !ok {
				return api.Conflict("a send with this key is pending or uncertain; check the conversation before sending again")
			}
			return nil
		}); err != nil {
			return messaging.Message{}, err
		}
	}
	target, ts, err := c.client(w).PostMessageContext(ctx, channel, options...)
	if err != nil {
		var rejected sdk.SlackErrorResponse
		var limited *sdk.RateLimitedError
		if key != "" && (errors.As(err, &rejected) || errors.As(err, &limited)) {
			if clearErr := c.net.Store.Batch(ctx, func(b *messaging.Batch) error {
				return b.ReleaseMeta(ctx, key)
			}); clearErr != nil {
				return messaging.Message{}, errors.Join(err, clearErr)
			}
		}
		return messaging.Message{}, err
	}
	at, ok := timestamp(ts)
	if !ok || target != channel {
		return messaging.Message{}, errors.New("unexpected message receipt from Slack")
	}
	m := messaging.SentMessage(req, ts, w.handle(), at)
	if thread != "" {
		m.ReplyToID = messaging.MessageID(req.Conversation.ID, thread)
	}
	return m, nil
}
