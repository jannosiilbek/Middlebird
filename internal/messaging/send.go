package messaging

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// SendRequest is a validated request handed to a connector's Send function.
type SendRequest struct {
	Conversation Conversation
	Text         string
	// ReplyTo is the message being replied to, if any (same conversation).
	ReplyTo    *Message
	Attachment *Attachment
	// IdempotencyKey is the client's retry key, if given. Connectors may use
	// it to derive a network-level message ID so the network deduplicates too.
	IdempotencyKey string
}

// Attachment is a local file to send.
type Attachment struct {
	Path     string
	FileName string
	MIMEType string
	Kind     Kind // image, video, audio or document
	Size     int64
	Caption  string
}

// WriteConfig is how a chat network changes things on the network: sending
// messages (inbox_reply) and marking conversations read or archived
// (inbox_update_conversations).
type WriteConfig struct {
	// MaxAttachmentBytes is the largest file the network accepts.
	MaxAttachmentBytes int64
	// SelfConversationID returns the user's own "notes to self" conversation
	// (WhatsApp "Message yourself", Telegram "Saved Messages"), which may be
	// sent to even before it appears in the index. Optional.
	SelfConversationID func() string
	// ForbiddenDir is never read from (Middlebird's own data: sessions, keys).
	ForbiddenDir string
	// Send delivers the message and returns it as stored: ID assigned by the
	// network, timestamp, sender. Middlebird writes it to the index.
	Send func(ctx context.Context, req SendRequest) (Message, error)
	// MarkRead marks the conversation read up to its newest indexed
	// message last (zero when none is indexed), or unread, on the network
	// and the user's other devices. Nil when the network cannot.
	MarkRead func(ctx context.Context, conv Conversation, read bool, last Message) error
	// NoMarkUnread is set when MarkRead can only mark read.
	NoMarkUnread bool
	// Archive archives the conversation or moves it back out of the
	// archive. Nil when the network cannot.
	Archive func(ctx context.Context, conv Conversation, archived bool, last Message) error
}

// Change is a change inbox_update_conversations makes to a conversation.
type Change string

// The changes, in the order they are listed.
const (
	ChangeRead    Change = "read"
	ChangeUnread  Change = "unread"
	ChangeArchive Change = "archive"
)

// Changes are all the changes.
var Changes = []Change{ChangeRead, ChangeUnread, ChangeArchive}

// Native reports whether the network makes ch itself, so the user's phone
// and other devices show it too. Middlebird keeps the others in its index only
// (see shownUnread).
func (wc *WriteConfig) Native(ch Change) bool {
	switch ch {
	case ChangeRead:
		return wc.MarkRead != nil
	case ChangeUnread:
		return wc.MarkRead != nil && !wc.NoMarkUnread
	case ChangeArchive:
		return wc.Archive != nil
	}
	return false
}

// MiddlebirdOnly lists the changes the network cannot make, which Middlebird
// keeps in its index only.
func (wc *WriteConfig) MiddlebirdOnly() []Change {
	var out []Change
	for _, ch := range Changes {
		if !wc.Native(ch) {
			out = append(out, ch)
		}
	}
	return out
}

// sendInput is a message to send to an existing conversation.
type sendInput struct {
	ConversationID   string
	Text             string
	ReplyToMessageID string
	// Attachment is the absolute path of a local file; Text is its caption.
	Attachment     string
	IdempotencyKey string
}

// IdempotencyMetaKey is the meta key under which a write of kind ("send",
// or an email write such as "draft") with idempotency key key on network
// records its result.
func IdempotencyMetaKey(kind, network, key string) string {
	return kind + "_idempotency:" + network + ":" + key
}

// IdempotencyDigest is the digest connectors derive a network's
// client-generated message ID from, so a retried send with the same
// idempotency key reuses the ID. Changing it breaks dedup across upgrades.
// The prefix is part of the original on-wire ID format.
func IdempotencyDigest(key string) [32]byte { return sha256.Sum256([]byte("gatey:" + key)) }

// send sends a message through wc.Send and indexes it.
func (c *NetworkConfig) send(ctx context.Context, wc *WriteConfig, in sendInput) (ReplyResult, error) {
	if err := c.ready(); err != nil {
		return ReplyResult{}, err
	}
	if err := c.checkConversationID(in.ConversationID); err != nil {
		return ReplyResult{}, err
	}
	namespace := c.Network
	if c.MultiAccount != nil {
		namespace, _, _ = strings.Cut(in.ConversationID, "/")
	}
	if in.IdempotencyKey != "" {
		if prev, _ := c.Store.Meta(ctx, IdempotencyMetaKey("send", namespace, in.IdempotencyKey)); prev != "" {
			m, err := c.Store.GetMessage(ctx, prev)
			if err == nil {
				if c.MultiAccount != nil && m.ConversationID != in.ConversationID {
					return ReplyResult{}, api.Conflict("this idempotency key was already used in another conversation")
				}
				mi := MessageInfoOf(m)
				return ReplyResult{Message: mi, Duplicate: true, Summary: "Not sent again: idempotency_key matches message " + m.ID + " sent at " + mi.Time + "."}, nil
			}
		}
	}

	conv, err := c.Store.GetConversation(ctx, in.ConversationID)
	if errors.Is(err, ErrNotFound) && wc.SelfConversationID != nil && in.ConversationID == wc.SelfConversationID() {
		conv, err = Conversation{ID: in.ConversationID, Network: c.Network, Type: Direct}, nil
	}
	if errors.Is(err, ErrNotFound) {
		return ReplyResult{}, api.NotFound("conversation %q not found; use %s to find the conversation_id (new conversations cannot be started)", in.ConversationID, findTool)
	}
	if err != nil {
		return ReplyResult{}, err
	}

	req := SendRequest{Conversation: conv, Text: strings.TrimSpace(in.Text), IdempotencyKey: in.IdempotencyKey}
	if in.ReplyToMessageID != "" {
		m, err := c.Store.GetMessage(ctx, in.ReplyToMessageID)
		if err != nil || m.ConversationID != conv.ID {
			return ReplyResult{}, api.Invalid("reply_to_message_id %q is not a message in conversation %s; take the ID from %s", in.ReplyToMessageID, conv.ID, readTool)
		}
		if m.Deleted {
			return ReplyResult{}, api.Conflict("message %q was deleted and cannot be replied to", in.ReplyToMessageID)
		}
		req.ReplyTo = &m
	}
	if in.Attachment != "" {
		att, err := wc.inspect(in.Attachment, req.Text)
		if err != nil {
			return ReplyResult{}, err
		}
		req.Attachment, req.Text = att, ""
	} else if req.Text == "" {
		return ReplyResult{}, api.Invalid("nothing to send: give text or an attachment")
	}

	sent, err := wc.Send(ctx, req)
	if err != nil {
		return ReplyResult{}, fmt.Errorf("%s did not accept the message: %w", c.Title, err)
	}
	// The message and its idempotency key are committed together.
	if err := c.Store.Batch(ctx, func(b *Batch) error {
		if _, err := b.PutMessage(ctx, sent, conv.Type); err != nil {
			return err
		}
		_ = b.SetUnread(ctx, conv.ID, 0)
		if in.IdempotencyKey != "" {
			_ = b.SetMeta(ctx, IdempotencyMetaKey("send", namespace, in.IdempotencyKey), sent.ID)
		}
		return nil
	}); err != nil {
		return ReplyResult{}, fmt.Errorf("message was sent (id %s) but could not be indexed: %w", sent.ID, err)
	}
	if stored, err := c.Store.GetMessage(ctx, sent.ID); err == nil {
		sent = stored
	}
	mi := MessageInfoOf(sent)
	return ReplyResult{Message: mi, Summary: fmt.Sprintf("Sent to %s (%s) at %s. Message ID: %s", orID(conv), conv.ID, mi.Time, sent.ID)}, nil
}

func orID(c Conversation) string {
	if c.Name != "" {
		return c.Name
	}
	return c.ID
}

// inspect validates an attachment and determines its kind.
func (wc *WriteConfig) inspect(path, caption string) (*Attachment, error) {
	f, err := connector.CheckLocalFile("attachment", path, wc.ForbiddenDir, wc.MaxAttachmentBytes)
	if err != nil {
		return nil, err
	}
	kind := KindDocument
	switch mt := f.MIMEType; {
	case mt == "image/jpeg" || mt == "image/png" || mt == "image/webp":
		kind = KindImage
	case strings.HasPrefix(mt, "video/"):
		kind = KindVideo
	case strings.HasPrefix(mt, "audio/"):
		kind = KindAudio
	}
	return &Attachment{Path: f.Path, FileName: f.Name, MIMEType: f.MIMEType, Kind: kind, Size: f.Size, Caption: caption}, nil
}

// SentMessage builds the Message a connector returns from Send.
func SentMessage(req SendRequest, nativeID, senderID string, at time.Time) Message {
	m := Message{
		ID:             MessageID(req.Conversation.ID, nativeID),
		ConversationID: req.Conversation.ID,
		SenderID:       senderID,
		FromMe:         true,
		Timestamp:      at.UTC(),
		Kind:           KindText,
		Text:           req.Text,
	}
	if req.ReplyTo != nil {
		m.ReplyToID = req.ReplyTo.ID
	}
	if a := req.Attachment; a != nil {
		m.Kind, m.Text = a.Kind, a.Caption
		m.Media = &Media{MIMEType: a.MIMEType, FileName: a.FileName, SizeBytes: a.Size}
	}
	return m
}

// NativeID returns the network's own ID of a message (the part after "/").
func NativeID(messageID string) string {
	return messageID[strings.LastIndexByte(messageID, '/')+1:]
}
