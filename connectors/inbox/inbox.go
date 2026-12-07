// Package inbox is Middlebird's cross-network view of messages. It owns no data
// source: it reads the shared index that the messaging and email connectors
// (WhatsApp, Telegram, LinkedIn, iMessage, Messenger, Gmail) write, runs
// the index's background jobs (person links, the embedding spaces), and
// answers questions across them, such as everything with one contact (see
// the contacts connector) on every network, in one call.
//
// A token sees inbox tools when it may read at least one network
// (<network>:read) or holds inbox:read, and results only include the
// networks it may read; inbox:read alone grants all of them. inbox_reply
// follows the same rule with inbox:send and <network>:send.
package inbox

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/mcpevents"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	// ID is the connector ID.
	ID = "inbox"
	// Version is the connector version.
	Version = "0.1.0"
	// ScopeRead grants every network through the inbox tools.
	ScopeRead = messaging.ScopeRead
)

// Connector implements connector.Connector.
type Connector struct {
	connector.NoStaticResources

	mu    sync.Mutex
	store *messaging.Store
	sem   *messaging.Semantic
	err   error
	// embed makes the spaces' embedders (nil: their configured models);
	// dataDirForTest remembers the data dir, for tests.
	embed          func(messaging.SpaceConfig) messaging.Embedder
	dataDirForTest string
	link           connector.Background
}

// New returns the inbox connector.
func New() *Connector { return &Connector{} }

// UseEmbedder makes the connector embed with embed instead of each space's
// configured model (sim mode). It returns c.
func (c *Connector) UseEmbedder(embed func(messaging.SpaceConfig) messaging.Embedder) *Connector {
	c.embed = embed
	return c
}

// Manifest implements connector.Connector.
func (c *Connector) Manifest() connector.Manifest {
	return connector.Manifest{
		ID:      ID,
		Title:   "Inbox",
		Version: Version,
		Description: "Chats (WhatsApp, Telegram, iMessage, Messenger, LinkedIn, Slack) and Gmail threads as one inbox: unread and awaiting-reply state, " +
			"a contact's history across networks, search, reading, following and replying. " +
			"Start with inbox_list_conversations status=needs_me, or inbox_get_messages contact=….",
		Capabilities: []string{"tools", "resource_templates", "read", "write"},
		Instructions: "When the user names someone, look them up with contacts_list_contacts query=… and pass the contact ID as contact: " +
			"inbox_get_messages contact=… reads everything with them on every network and email, newest first, and inbox_search and inbox_list_conversations take the same contact filter. " +
			"Results only cover networks your token may read. " +
			"For what is unread or who is waiting for the user's reply on every network and email, use inbox_list_conversations with status; " +
			"read a conversation with inbox_get_messages and answer it with inbox_reply (scope inbox:send or the network's <network>:send). " +
			"To follow new messages, call inbox_get_updates once without a cursor and then with the returned cursor. " +
			"inbox_list_accounts shows which networks are connected and how much history each holds. All times are RFC 3339 in UTC. " +
			"Network notes: everything reads the local index, with coverage varying by network (Slack covers selected conversations from setup onward; WhatsApp as far as the phone answers); " +
			"Telegram Saved Messages is the conversation with the user's own handle; iMessage cannot send threaded replies or tapbacks; " +
			"older email beyond the sync window is found with email_search_threads. " +
			"inbox_update_conversations marks conversations read or unread and archives them (scope inbox:write); reading never marks anything read, and nothing reacts or deletes. inbox_get_attachment downloads a message's photo, voice message, document or email attachment (unavailable on Messenger, LinkedIn and Slack).",
	}
}

// Start implements connector.Connector. It opens the shared index next to
// the connectors' data dirs.
func (c *Connector) Start(ctx context.Context, env connector.Env) error {
	dataDir := sqlindex.DataDirOf(env.DataDir)
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := messaging.OpenIndex(ctx, dataDir)
	if errors.Is(err, messaging.ErrNoIndex) {
		c.err = api.Precondition("the shared index does not exist yet; the user has to run `middlebird index merge` (with middlebird serve stopped)")
		return nil
	}
	if err != nil {
		c.err = err
		return err
	}
	c.store, c.err = s, nil
	// Search by meaning: a failure here leaves keyword search working.
	spaces, err := messaging.LoadSpaces(dataDir)
	if err == nil {
		c.sem, err = messaging.NewSemantic(ctx, s, spaces, env.Logger, c.embed)
	}
	if err != nil {
		env.Logger.Warn("embedding spaces are off", "err", err)
		c.err = fmt.Errorf("search by meaning is off: %w", err)
	} else {
		c.sem.Start()
	}
	// Person links, recomputed in the background so lookups only read them.
	c.link.Go(context.Background(), func(ctx context.Context) { s.KeepLinked(ctx, env.Logger) })
	return nil
}

// Stop implements connector.Connector.
func (c *Connector) Stop(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.link.Stop()
	if c.sem != nil {
		c.sem.Stop()
		c.sem = nil
	}
	if c.store == nil {
		return nil
	}
	err := c.store.Close()
	c.store = nil
	return err
}

// Health implements connector.Connector.
func (c *Connector) Health(ctx context.Context) connector.Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		detail := "not started"
		if c.err != nil {
			detail = c.err.Error()
		}
		return connector.Health{Status: connector.StatusDown, Detail: detail}
	}
	if c.sem == nil {
		return connector.Health{Status: connector.StatusDegraded, Detail: c.err.Error()}
	}
	if st, ok := c.sem.Unavailable(ctx); ok {
		return connector.Health{Status: connector.StatusDegraded, Detail: "embedding space " + st.ID + ": " + st.Detail}
	}
	return connector.Health{Status: connector.StatusOK}
}

func (c *Connector) semantic() *messaging.Semantic {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sem
}

func (c *Connector) ready() (*messaging.Store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		if c.err != nil {
			return nil, c.err
		}
		return nil, messaging.ErrNotRunning("inbox")
	}
	return c.store, nil
}

// --- wire types ---

// GetUpdatesInput is the input of inbox_get_updates.
type GetUpdatesInput struct {
	connector.Follow
	Where
	Limit int `json:"limit,omitempty" jsonschema:"Maximum messages, 1 to 500. Default 100."`
}

// GetUpdatesOutput is the output of inbox_get_updates.
type GetUpdatesOutput struct {
	Messages []messaging.MessageInfo `json:"messages" jsonschema:"New, edited or deleted messages, and messages whose reactions changed, on all networks, oldest change first."`
	connector.Followed
}

// --- tools ---

const local = "Reads Middlebird's local index of all messaging networks, so it is fast and contacts nobody. "

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	read := messaging.NetworkScopes("read")
	return []api.Operation{
		c.accountsOp(read),
		api.New(api.Spec{Name: "inbox_preview_event_filter", Route: "GET /v1/inbox/events/preview", Title: "Preview an inbox event filter", Description: "Counts matches among recent eligible local receipts for one authorized account and returns up to three message IDs. Read-only, never starts a task.", Effect: api.Read(false), Scope: ScopeRead}, func(ctx context.Context, in mcpevents.PreviewInput) (messaging.ReceiptPreview, string, error) {
			s, err := c.ready()
			if err != nil {
				return messaging.ReceiptPreview{}, "", err
			}
			out, err := mcpevents.Preview(ctx, s, in)
			return out, fmt.Sprintf("%d of %d recent receipts matched.", out.Matched, out.Examined), err
		}).WithAnyOf(read...),
		c.listOp(read),
		c.messagesOp(read),
		c.searchOp(read),
		c.similarOp(read),
		c.attachmentOp(read),

		api.New(api.Spec{
			Name:  "inbox_get_updates",
			Route: "GET /v1/inbox/updates",
			Title: "Get updates on all networks",
			Description: "Returns messages that arrived, were edited, were deleted or got reactions on any network since the previous call, oldest change first, for agents that follow the user's messages. " +
				connector.FollowHow + local,
			Effect: api.Read(false),
			Input: api.Schema[GetUpdatesInput](api.Refine(api.Bounds("limit", 1, 500, 100), api.Enum("sources", messaging.NetworkOrder...),
				api.Describe("since", "First call only: include messages sent at or after this time. Later changes are returned regardless of the original send time."))),
			Scope: ScopeRead,
		}, c.getUpdates).WithAnyOf(read...),

		c.replyOp(),
		c.updateOp(),
	}
}

// ResourceTemplates implements connector.Connector.
func (c *Connector) ResourceTemplates() []connector.ResourceTemplate {
	return []connector.ResourceTemplate{c.conversationTemplate(messaging.NetworkScopes("read"))}
}

// --- handlers ---

func (c *Connector) getUpdates(ctx context.Context, in GetUpdatesInput) (GetUpdatesOutput, string, error) {
	s, err := c.ready()
	if err != nil {
		return GetUpdatesOutput{}, "", err
	}
	convs, err := in.filter(ctx)
	if err != nil {
		return GetUpdatesOutput{}, "", err
	}
	since, err := connector.ParseBound("since", in.Since, connector.UserZone())
	if err != nil {
		return GetUpdatesOutput{}, "", err
	}
	msgs, cur, more, err := s.Updates(ctx, messaging.UpdatesQuery{Conversations: convs, Cursor: in.Cursor, Since: since, Limit: in.Limit})
	if err != nil {
		return GetUpdatesOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out := GetUpdatesOutput{Messages: messaging.MessageInfosOf(msgs), Cursor: cur, HasMore: more}
	return out, connector.Text(connector.UpdatesSummary(len(msgs), cur, more) + messaging.RenderMessages(out.Messages)), nil
}

// Changes implements connector.Changer: the index's change sequence.
func (c *Connector) Changes(ctx context.Context) (int64, error) {
	s, err := c.ready()
	if err != nil {
		return 0, err
	}
	return s.ChangeSeq(ctx)
}
