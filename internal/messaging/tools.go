package messaging

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// NetworkConfig is one chat network as the inbox tools reach it: its
// index, how to fetch older history and how to report its status. A
// connector creates it in New; Store is set once the connector has opened
// its index in Start.
type NetworkConfig struct {
	// Network is the ID namespace, e.g. "whatsapp".
	Network string
	// Title is the network's display name, e.g. "WhatsApp".
	Title string
	Store *Store
	// MultiAccount supplies workspace-specific identities for multi-account chat networks.
	MultiAccount interface {
		ReplyReady(context.Context) bool
		Accounts(context.Context) ([]AccountStatus, error)
		AccountIdentity(context.Context, string) (AccountStatus, error)
	}
	// Backfill, if set, fetches the next batch of older messages of a
	// conversation from the network into Store and reports how many it
	// added (0 when the history is complete or cannot be fetched). It
	// keeps its own progress, so calls for a complete conversation are
	// cheap. Only the history runner calls it (see StartHistory): reading a
	// conversation past its oldest indexed message asks the runner for it
	// instead of waiting. Networks that keep history (on a server, or on
	// the phone for WhatsApp) set it; iMessage, which reads the whole
	// history from disk, leaves it nil.
	Backfill func(ctx context.Context, conversationID string) (int, error)
	// Pace is how gently the connector talks to the network (see
	// connector.Pace), declared by every connector that has Backfill.
	// Backfill and the connector's own syncs make each request through
	// Pacer, and Account reports its pauses.
	Pace connector.Pace
	// Status reports the connection and sync state (see AccountStatus;
	// Index is filled in from Store). Required.
	Status func(ctx context.Context) AccountStatus
	// Download fetches the bytes of a message's media (m.Media is set, with
	// the Ref stored at ingest when there was one), from the network or the
	// disk. Nil when the network cannot.
	Download func(ctx context.Context, m Message) ([]byte, error)

	history  connector.Background // StartHistory's runner
	pacer    *connector.Pacer     // made from Pace by StartHistory
	wantOnce sync.Once
	want     chan string // conversations reads asked for (see Want)
}

// The inbox tools that find and read conversations, for error messages.
const (
	findTool = "inbox_list_conversations"
	readTool = "inbox_get_messages"
)

// ConversationURIPrefix is the resource URI prefix of a conversation on
// any network (the inbox's conversation template).
const ConversationURIPrefix = "middlebird://inbox/conversations/"

// --- wire types (shared by every messaging connector) ---

// ConversationInfo describes a conversation in tool output.
type ConversationInfo struct {
	ID            string `json:"id" jsonschema:"Conversation ID. Pass it as conversation_id to the other tools."`
	Network       string `json:"source" jsonschema:"Source the conversation is on, e.g. whatsapp or gmail."`
	Type          string `json:"type" jsonschema:"direct for a one-to-one chat, group for a group chat, channel for a broadcast channel, email for an email thread."`
	Name          string `json:"name" jsonschema:"Display name: the contact's name for direct chats, the subject for groups. Falls back to the phone number when no name is known."`
	UnreadCount   int    `json:"unread_count" jsonschema:"Unread messages as last reported by the network. Best effort; may lag behind the phone."`
	Archived      bool   `json:"archived" jsonschema:"Whether the user archived this conversation."`
	LastMessageAt string `json:"last_message_at,omitempty" jsonschema:"Time of the newest indexed message, RFC 3339 in UTC. Omitted if none."`
	ResourceURI   string `json:"resource_uri" jsonschema:"MCP resource URI with this conversation's details and recent messages."`
	AppURL        string `json:"app_url,omitempty" jsonschema:"Link that opens the conversation in its network's own app or website (wa.me, tg://, sms:, messenger.com, linkedin.com, Gmail). Omitted when the network has none for it, e.g. WhatsApp and iMessage groups."`
}

// ParticipantInfo is a member of a conversation in tool output.
type ParticipantInfo struct {
	ID      string `json:"id" jsonschema:"Handle ID of the member, as sender_id of their messages."`
	Name    string `json:"name" jsonschema:"Best-known name; empty when unknown."`
	IsAdmin bool   `json:"is_admin,omitempty" jsonschema:"True for group admins (networks that have them)."`
}

// MediaInfo describes an attachment in tool output; the file itself comes
// from inbox_get_attachment.
type MediaInfo struct {
	MIMEType        string `json:"mime_type,omitempty" jsonschema:"MIME type of the attachment, e.g. image/jpeg."`
	FileName        string `json:"file_name,omitempty" jsonschema:"Original file name, for documents."`
	SizeBytes       int64  `json:"size_bytes,omitempty" jsonschema:"File size in bytes."`
	DurationSeconds int    `json:"duration_seconds,omitempty" jsonschema:"Length in seconds, for audio, voice and video."`
}

// MessageInfo describes a message in tool output.
type MessageInfo struct {
	ID             string         `json:"id" jsonschema:"Message ID, unique across Middlebird."`
	ConversationID string         `json:"conversation_id" jsonschema:"ID of the conversation the message belongs to."`
	SenderID       string         `json:"sender_id" jsonschema:"Handle ID of the sender (e.g. whatsapp:12025550153@s.whatsapp.net), as in a contact's handles; pass it to contacts_list_contacts as query for the contact."`
	SenderName     string         `json:"sender_name" jsonschema:"Best-known name of the sender; may be empty or a phone number."`
	FromMe         bool           `json:"from_me" jsonschema:"True if the user sent this message (from any of their devices)."`
	Time           string         `json:"time" jsonschema:"When the message was sent, RFC 3339 in UTC."`
	Kind           string         `json:"kind" jsonschema:"Content kind: text, image, video, audio, voice, document, sticker, location, contact, poll or other."`
	Text           string         `json:"text" jsonschema:"Message text, or the caption for media. Empty for media without caption and for deleted messages."`
	ReplyToID      string         `json:"reply_to_id,omitempty" jsonschema:"ID of the message this one replies to, if any."`
	Media          *MediaInfo     `json:"media,omitempty" jsonschema:"Attachment metadata, present for media messages; download the file with inbox_get_attachment."`
	Edited         bool           `json:"edited" jsonschema:"True if the sender edited the message; text is the latest version."`
	Deleted        bool           `json:"deleted" jsonschema:"True if the sender deleted the message for everyone; its content is erased."`
	Reactions      []ReactionInfo `json:"reactions,omitempty" jsonschema:"Reactions to the message, one per person (an emoji; a tapback on iMessage, a like on LinkedIn). A reaction is not a reply: it never makes a conversation await one."`
	Email          *EmailInfo     `json:"email,omitempty" jsonschema:"Email headers and state, for messages in email threads."`
}

// ReactionInfo is one person's reaction to a message.
type ReactionInfo struct {
	Emoji      string `json:"emoji" jsonschema:"The reaction, as an emoji."`
	SenderID   string `json:"sender_id" jsonschema:"Handle ID of the person who reacted, as sender_id of a message."`
	SenderName string `json:"sender_name" jsonschema:"Best-known name of that person; empty for the user and when unknown."`
	FromMe     bool   `json:"from_me" jsonschema:"True if the user reacted."`
}

// EmailInfo is what an email has beyond a chat message.
type EmailInfo struct {
	Subject         string           `json:"subject" jsonschema:"Subject line."`
	To              []string         `json:"to" jsonschema:"To recipients as Name <address>."`
	Cc              []string         `json:"cc" jsonschema:"Cc recipients as Name <address>."`
	Bcc             []string         `json:"bcc,omitempty" jsonschema:"Bcc recipients, only known for mail the user sent."`
	ReplyTo         []string         `json:"reply_to,omitempty" jsonschema:"Reply-To addresses, when they differ from the sender."`
	Labels          []string         `json:"labels" jsonschema:"Labels by name, e.g. INBOX, UNREAD, STARRED, SENT, DRAFT or a user label."`
	Unread          bool             `json:"unread" jsonschema:"True if the message is unread."`
	Starred         bool             `json:"starred" jsonschema:"True if the message is starred."`
	BodyFromHTML    bool             `json:"body_from_html" jsonschema:"True if the message body was converted from the HTML part, so layout is approximate."`
	BodyTruncated   bool             `json:"body_truncated" jsonschema:"True if the message body was cut short; a higher max_body_chars reads more."`
	QuotedTrimmed   bool             `json:"quoted_trimmed" jsonschema:"True if quoted earlier messages (On … wrote:, > lines) were removed from the message body."`
	Attachments     []AttachmentInfo `json:"attachments" jsonschema:"Attachment metadata, in order; download one with inbox_get_attachment and its index."`
	MessageIDHeader string           `json:"message_id_header,omitempty" jsonschema:"The RFC 5322 Message-ID header."`
	InReplyTo       string           `json:"in_reply_to,omitempty" jsonschema:"The In-Reply-To header: Message-ID of the message this one answers."`
}

// AttachmentInfo describes an email attachment in tool output; the file
// itself comes from inbox_get_attachment.
type AttachmentInfo struct {
	FileName  string `json:"file_name,omitempty" jsonschema:"File name of the attachment."`
	MIMEType  string `json:"mime_type,omitempty" jsonschema:"MIME type, e.g. application/pdf."`
	SizeBytes int64  `json:"size_bytes,omitempty" jsonschema:"Size in bytes."`
	Inline    bool   `json:"inline,omitempty" jsonschema:"True for inline parts such as images in a signature."`
}

// The email system labels the messaging layer reads; package email has
// the rest.
const (
	LabelInbox = "INBOX"
	LabelDraft = "DRAFT"
)

// EmailConversation is an email thread as a conversation: named after its
// subject, archived when no message is in the inbox.
func EmailConversation(network, thread, subject string, unread int, labels []string) Conversation {
	if subject == "" {
		subject = "(no subject)"
	}
	return Conversation{ID: thread, Network: network, Type: Email, Name: subject,
		UnreadCount: unread, Archived: !slices.Contains(labels, LabelInbox)}
}

// EmailHandle is the handle of an email address on an email network.
func EmailHandle(network, address string) string {
	return network + ":" + strings.ToLower(strings.TrimSpace(address))
}

// ConversationInfoOf describes a conversation for tool output.
func ConversationInfoOf(v Conversation) ConversationInfo {
	net := v.Network
	if net == "" {
		net = NetworkOf(v.ID)
	}
	out := ConversationInfo{
		ID: v.ID, Network: net, Type: string(v.Type), Name: v.Name, UnreadCount: v.UnreadCount, Archived: v.Archived,
		LastMessageAt: connector.RFC3339(v.LastMessageAt), ResourceURI: ConversationURIPrefix + v.ID,
	}
	if n, ok := Networks.Lookup(net); ok {
		out.AppURL = n.AppURL(v.ID)
	}
	return out
}

// MessageInfoOf describes a message for tool output.
func MessageInfoOf(m Message) MessageInfo {
	out := MessageInfo{
		ID: m.ID, ConversationID: m.ConversationID, SenderID: m.SenderID, SenderName: m.SenderName, FromMe: m.FromMe,
		Time: connector.RFC3339(m.Timestamp), Kind: string(m.Kind), Text: m.Text, ReplyToID: m.ReplyToID, Edited: m.Edited, Deleted: m.Deleted,
	}
	if m.Media != nil {
		out.Media = &MediaInfo{MIMEType: m.Media.MIMEType, FileName: m.Media.FileName, SizeBytes: m.Media.SizeBytes, DurationSeconds: m.Media.DurationSeconds}
	}
	for _, r := range m.Reactions {
		out.Reactions = append(out.Reactions, ReactionInfo{Emoji: r.Emoji, SenderID: r.SenderID, SenderName: r.SenderName, FromMe: r.FromMe})
	}
	return out
}

// MessageInfosOf describes messages for tool output (never nil).
func MessageInfosOf(ms []Message) []MessageInfo {
	out := make([]MessageInfo, 0, len(ms))
	for _, m := range ms {
		out = append(out, MessageInfoOf(m))
	}
	return out
}

// --- reading a conversation ---

// MessagesRequest asks for a page of one conversation's messages, newest
// first (inbox_get_messages).
type MessagesRequest struct {
	ConversationID string
	Before, After  time.Time
	Limit          int
	Cursor         string
	// KeepQuoted keeps quoted earlier messages in email bodies, and
	// MaxBodyChars cuts each email body (0: the default); chats ignore both.
	KeepQuoted   bool
	MaxBodyChars int
}

// MessagesResult is a page of a conversation's messages.
type MessagesResult struct {
	Conversation ConversationInfo
	// Participants are a group's members or an email thread's senders;
	// nil for one-to-one chats.
	Participants []ParticipantInfo
	// Messages are newest first.
	Messages []MessageInfo
	// NextCursor continues further back; empty on the last page.
	NextCursor string
	// Summary is the network's own text rendering of the page.
	Summary string
}

// --- handlers ---

func (c *NetworkConfig) ready() error {
	if c.Store == nil {
		return ErrNotRunning(c.Title)
	}
	return nil
}

func (c *NetworkConfig) checkConversationID(id string) error {
	if NetworkOf(id) != c.Network {
		return api.Invalid("conversation_id %q is not a %s conversation ID; IDs look like %s:<id> (use %s to find them)", id, c.Title, c.Network, findTool)
	}
	return nil
}

// conversation returns the conversation id names on this network, from the
// index.
func (c *NetworkConfig) conversation(ctx context.Context, id string) (Conversation, error) {
	if err := c.ready(); err != nil {
		return Conversation{}, err
	}
	if err := c.checkConversationID(id); err != nil {
		return Conversation{}, err
	}
	conv, err := c.Store.GetConversation(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Conversation{}, api.NotFound("conversation %q not found; use %s to find the conversation_id", id, findTool)
	}
	return conv, err
}

// messages reads a page of one conversation from the index, newest first.
// When the page reaches the oldest indexed message, the history runner is
// asked for older ones (see Want); they arrive through the index.
func (c *NetworkConfig) messages(ctx context.Context, in MessagesRequest) (MessagesResult, error) {
	conv, err := c.conversation(ctx, in.ConversationID)
	if err != nil {
		return MessagesResult{}, err
	}
	q := MessageQuery{ConversationID: in.ConversationID, Before: in.Before, After: in.After, Limit: in.Limit, Cursor: in.Cursor}
	msgs, next, err := c.Store.ListMessages(ctx, q)
	if err != nil {
		return MessagesResult{}, connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	if next == "" {
		c.Want(in.ConversationID)
	}
	out := MessagesResult{Conversation: ConversationInfoOf(conv), Messages: MessageInfosOf(msgs), NextCursor: next}
	if conv.Type == Group {
		ps, err := c.Store.Participants(ctx, conv.ID)
		if err != nil {
			return MessagesResult{}, err
		}
		out.Participants = make([]ParticipantInfo, 0, len(ps))
		for _, p := range ps {
			out.Participants = append(out.Participants, ParticipantInfo{ID: p.PersonID, Name: p.Name, IsAdmin: p.IsAdmin})
		}
	}
	out.Summary = fmt.Sprintf("%s (%s)\n", conv.Name, conv.ID) + connector.Summary(len(msgs), "message", next) + RenderMessages(out.Messages)
	return out, nil
}

// --- text rendering ---

// SenderLabel names a message's sender for text output: "me", the
// sender's name, or else its handle.
func SenderLabel(m MessageInfo) string {
	switch {
	case m.FromMe:
		return "me"
	case m.SenderName != "":
		return m.SenderName
	default:
		return m.SenderID
	}
}

// RenderMessages is the plain-text rendering of messages used by the tools.
func RenderMessages(ms []MessageInfo) string {
	var b strings.Builder
	for _, m := range ms {
		body := m.Text
		switch {
		case m.Deleted:
			body = "[deleted]"
		case m.Kind != string(KindText):
			body = strings.TrimSpace("[" + m.Kind + "] " + body)
		}
		if m.Edited {
			body += " (edited)"
		}
		fmt.Fprintf(&b, "[%s] %s: %s\n", m.Time, SenderLabel(m), body)
	}
	return b.String()
}
