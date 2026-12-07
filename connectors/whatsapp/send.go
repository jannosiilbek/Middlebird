package whatsapp

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	// maxAttachment keeps uploads within what WhatsApp accepts for media.
	maxAttachment = 100 << 20
)

func (c *Connector) newWriteConfig() *messaging.WriteConfig {
	return &messaging.WriteConfig{
		MaxAttachmentBytes: maxAttachment,
		SelfConversationID: func() string {
			if st, _ := c.Snapshot(); st.linked {
				return ID + ":" + st.account.String()
			}
			return ""
		},
		Send:     c.sendMessage,
		MarkRead: c.markRead,
		Archive:  c.archive,
	}
}

// chat returns the connected client and the JID of a conversation.
func (c *Connector) chat(conversationID string) (*whatsmeow.Client, types.JID, error) {
	cl := c.client
	if cl == nil || !cl.IsLoggedIn() || !cl.IsConnected() {
		return nil, types.JID{}, messaging.ErrNotConnected(c.net.Title)
	}
	jid, err := jidOf(conversationID)
	if err != nil {
		return nil, types.JID{}, fmt.Errorf("invalid conversation ID: %w", err)
	}
	return cl, jid, nil
}

// messageIDFor derives a WhatsApp message ID from an idempotency key, so a
// retried send reuses the same ID; otherwise a fresh random one is used.
func messageIDFor(cl *whatsmeow.Client, key string) types.MessageID {
	if key == "" {
		return cl.GenerateMessageID()
	}
	sum := messaging.IdempotencyDigest(key)
	return "3EB0" + strings.ToUpper(hex.EncodeToString(sum[:9]))
}

func (c *Connector) sendMessage(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	cl, to, err := c.chat(req.Conversation.ID)
	if err != nil {
		return messaging.Message{}, err
	}

	var quote *waE2E.ContextInfo
	if r := req.ReplyTo; r != nil {
		quote = &waE2E.ContextInfo{
			StanzaID:      proto.String(messaging.NativeID(r.ID)),
			Participant:   proto.String(strings.TrimPrefix(r.SenderID, ID+":")),
			QuotedMessage: &waE2E.Message{Conversation: proto.String(r.Text)},
		}
	}

	var msg *waE2E.Message
	if a := req.Attachment; a != nil {
		if msg, err = c.mediaMessage(ctx, a, quote); err != nil {
			return messaging.Message{}, err
		}
	} else if quote != nil {
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(req.Text), ContextInfo: quote}}
	} else {
		msg = &waE2E.Message{Conversation: proto.String(req.Text)}
	}

	resp, err := cl.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: messageIDFor(cl, req.IdempotencyKey)})
	if err != nil {
		return messaging.Message{}, c.net.Pacer().Observe(err) // a rate limit here pauses the background too
	}
	sender := ID + ":" + c.canonical(ctx, *cl.Store.ID).String()
	return messaging.SentMessage(req, resp.ID, sender, resp.Timestamp), nil
}

func (c *Connector) mediaMessage(ctx context.Context, a *messaging.Attachment, quote *waE2E.ContextInfo) (*waE2E.Message, error) {
	data, err := os.ReadFile(a.Path)
	if err != nil {
		return nil, err
	}
	kind := a.Kind
	if kind == messaging.KindImage && a.MIMEType == "image/webp" {
		kind = messaging.KindDocument // WhatsApp treats webp images as stickers
	}
	if kind == messaging.KindAudio && a.Caption != "" {
		kind = messaging.KindDocument // audio messages cannot carry a caption
	}
	mediaType := map[messaging.Kind]whatsmeow.MediaType{
		messaging.KindImage: whatsmeow.MediaImage, messaging.KindVideo: whatsmeow.MediaVideo,
		messaging.KindAudio: whatsmeow.MediaAudio, messaging.KindDocument: whatsmeow.MediaDocument,
	}[kind]
	up, err := c.client.Upload(ctx, data, mediaType)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	size := uint64(len(data))
	caption := proto.String(a.Caption)
	switch kind {
	case messaging.KindImage:
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: caption, Mimetype: proto.String(a.MIMEType), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: quote}}, nil
	case messaging.KindVideo:
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: caption, Mimetype: proto.String(a.MIMEType), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: quote}}, nil
	case messaging.KindAudio:
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String(a.MIMEType), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: quote}}, nil
	default:
		return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: caption, Mimetype: proto.String(a.MIMEType), FileName: proto.String(a.FileName),
			Title: proto.String(a.FileName), URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256,
			FileSHA256: up.FileSHA256, FileLength: &size, ContextInfo: quote}}, nil
	}
}
