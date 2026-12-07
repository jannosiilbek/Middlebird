package messaging

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Network is one messaging network (a chat network or an email provider)
// as the inbox tools reach it: its accounts' status, reading a
// conversation and answering one, each through the network's own code,
// with its checks, idempotency and indexing.
type Network interface {
	// Name is the network, the prefix of its conversation IDs.
	Name() string
	// Title is the network's display name, e.g. WhatsApp.
	Title() string
	// Accounts reports the network's accounts: one per workspace, mailbox, or single-account chat network.
	Accounts(ctx context.Context) ([]AccountStatus, error)
	// AccountIdentity reads the current handle and connection state without computing index statistics.
	AccountIdentity(ctx context.Context, id string) (AccountStatus, error)
	// Messages reads a page of one conversation, newest first.
	Messages(ctx context.Context, req MessagesRequest) (MessagesResult, error)
	// Reply answers a conversation.
	Reply(ctx context.Context, req ReplyRequest) (ReplyResult, error)
	// Update marks a conversation read or unread and archives it or moves
	// it out of the archive, and returns it as changed.
	Update(ctx context.Context, req UpdateRequest) (ConversationInfo, error)
	// Attachment downloads a message's attachment from the network.
	Attachment(ctx context.Context, req AttachmentRequest) (api.File, error)
	// AppURL is a link that opens a conversation in the network's own app
	// or website, or "".
	AppURL(conversationID string) string
}

// AttachmentRequest names a message's attachment (inbox_get_attachment):
// a chat message has one, its media; an email has its attachments in
// order.
type AttachmentRequest struct {
	MessageID string
	Index     int
}

// Networks holds the running networks. Connectors register in Start.
var Networks = &sources.Registry[Network]{Order: NetworkOrder}

// AccountStatus is a network's view of one of its accounts
// (inbox_list_accounts). State uses the account states of package sources
// (ok, starting, syncing, auth_error, error, not_logged_in), so every
// domain reports accounts alike.
type AccountStatus struct {
	// ID is the network for single-account chats, gmail:<alias> for mail,
	// or slack:<team-id> for a Slack workspace.
	ID string
	// Alias is the email account alias or Slack workspace display name.
	Alias string
	// Name is the user on the network: their name, phone number or email.
	Name string
	// Handle is the user's own ID on the network, the sender_id of what
	// they send. Empty when unknown.
	Handle string
	State  string
	// Detail explains the state and, for problems, what the user can do.
	Detail       string
	LastSyncedAt time.Time
	// Sync is one line on how far the sync of history has got.
	Sync string
	// SyncComplete is true once the history Middlebird indexes is all there.
	SyncComplete bool
	Index        IndexSummary
	// SendAs are the addresses an email account can send from, the default
	// first.
	SendAs []string
	// MiddlebirdOnly are the changes the network cannot make, which Middlebird keeps
	// in its index only (see WriteConfig.Native).
	MiddlebirdOnly         []Change
	CanDownloadAttachments bool
}

// ReplyRequest is an answer to a conversation on any network (inbox_reply).
type ReplyRequest struct {
	ConversationID   string
	Text             string
	ReplyToMessageID string
	// ReplyAll answers everyone on an email; a chat message always reaches
	// the whole conversation.
	ReplyAll bool
	// Attachments are absolute paths of local files.
	Attachments    []string
	IdempotencyKey string
}

// ReplyResult is a sent message or an asynchronous acceptance from the provider.
type ReplyResult struct {
	// Message is the sent message as the inbox tools show it.
	Message   MessageInfo
	Duplicate bool
	// Accepted means the provider accepted submission without returning a sent message.
	Accepted bool
	// Summary is the network's own one-line report, e.g. "Sent to Ann …".
	Summary string
}

// chatNetwork is a chat network's Network.
type chatNetwork struct {
	c  *NetworkConfig
	wc *WriteConfig
}

func (n chatNetwork) Name() string  { return n.c.Network }
func (n chatNetwork) Title() string { return n.c.Title }

func (n chatNetwork) AppURL(id string) string {
	if r, rest := rulesOf(id); r.AppURL != nil {
		return r.AppURL(rest)
	}
	return ""
}

func (n chatNetwork) AccountIdentity(ctx context.Context, id string) (AccountStatus, error) {
	if n.c.MultiAccount != nil {
		return n.c.MultiAccount.AccountIdentity(ctx, id)
	}
	if id != n.Name() {
		return AccountStatus{}, ErrNotFound
	}
	if err := n.c.ready(); err != nil {
		return AccountStatus{}, err
	}
	st := n.c.Status(ctx)
	st.ID = id
	return st, nil
}

func (n chatNetwork) Accounts(ctx context.Context) ([]AccountStatus, error) {
	if n.c.MultiAccount != nil {
		return n.c.MultiAccount.Accounts(ctx)
	}
	st, err := n.c.Account(ctx)
	if err != nil {
		return nil, err
	}
	st.MiddlebirdOnly = n.wc.MiddlebirdOnly()
	return []AccountStatus{st}, nil
}

// ReplyReady checks local setup without fetching messages or user credentials.
func (n chatNetwork) ReplyReady(ctx context.Context) bool {
	if n.c.ready() != nil || n.wc == nil || n.wc.Send == nil {
		return false
	}
	if n.c.MultiAccount != nil {
		return n.c.MultiAccount.ReplyReady(ctx)
	}
	return n.c.Status(ctx).State == sources.AccountOK
}

// AttachmentDownloadsReady uses local connector state only during discovery.
func (n chatNetwork) AttachmentDownloadsReady(ctx context.Context) bool {
	return n.c.Download != nil && n.c.ready() == nil && n.c.downloadAvailable(n.c.Status(ctx))
}

func (c *NetworkConfig) downloadAvailable(st AccountStatus) bool {
	return c.Download != nil && st.State == sources.AccountOK
}

// Account is a chat network's one account with its index summary.
func (c *NetworkConfig) Account(ctx context.Context) (AccountStatus, error) {
	st := c.Status(ctx)
	st.ID = c.Network
	st.CanDownloadAttachments = c.downloadAvailable(st)
	if note := c.pacer.Note(); note != "" {
		st.Detail = JoinNonEmpty(" ", st.Detail, note)
	}
	if err := c.ready(); err != nil {
		return st, err
	}
	idx, err := Summarize(ctx, c.Store, c.Network)
	st.Index = idx
	return st, err
}

// ReadAccount is `middlebird <network> status`: it opens the network's index in
// the connector's data directory dir without taking the lock, so it works
// while `middlebird serve` runs, lets load restore the connector's state (and
// release whatever load opened afterwards, if not nil), and reports the
// account. Only the running daemon knows whether a stored login connects,
// so a starting account says so.
func ReadAccount(ctx context.Context, dir string, c *NetworkConfig, load func(*Store) (release func(), err error)) (AccountStatus, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return AccountStatus{}, err
	}
	s, err := OpenNetwork(ctx, dir, c.Network)
	if err != nil {
		return AccountStatus{}, err
	}
	defer func() { _ = s.Close() }()
	c.Store = s
	release, err := load(s)
	if err != nil {
		return AccountStatus{}, err
	}
	if release != nil {
		defer release()
	}
	st, err := c.Account(ctx)
	if st.State == sources.AccountStarting {
		st.Detail = "Set up. Only the running daemon knows whether " + c.Title + " is connected (see inbox_list_accounts)."
	}
	return st, err
}

// InitialSync is the Sync line of a network that indexes the recent
// messages of every conversation first (n of them, as noun) and then
// fetches the older history in the background (see StartHistory): fetched
// have their recent history, complete their whole history.
func InitialSync(n int, noun, recent string, fetched, complete int) string {
	return fmt.Sprintf("Initial sync: %d %s, %d with recent history (%s), %d complete; the rest of the history is fetched in the background.",
		n, noun, fetched, recent, complete)
}

func (n chatNetwork) Messages(ctx context.Context, req MessagesRequest) (MessagesResult, error) {
	return n.c.messages(ctx, req)
}

func (n chatNetwork) Reply(ctx context.Context, q ReplyRequest) (ReplyResult, error) {
	if q.ReplyAll {
		return ReplyResult{}, api.Invalid("reply_all is for email; a %s message always reaches the whole conversation", n.c.Title)
	}
	in := sendInput{ConversationID: q.ConversationID, Text: q.Text, ReplyToMessageID: q.ReplyToMessageID, IdempotencyKey: q.IdempotencyKey}
	switch len(q.Attachments) {
	case 0:
	case 1:
		in.Attachment = q.Attachments[0]
	default:
		return ReplyResult{}, api.Invalid("%s sends one attachment per message; send the others one at a time", n.c.Title)
	}
	return n.c.send(ctx, n.wc, in)
}
