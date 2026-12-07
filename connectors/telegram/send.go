package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

const (
	// maxAttachment is Telegram's file size limit for regular accounts.
	maxAttachment = 2000 << 20
	// sendTimeout bounds a send including any flood wait, so a rate-limited
	// send fails with a clear error instead of hanging.
	sendTimeout = 60 * time.Second
)

func (c *Connector) newWriteConfig() *messaging.WriteConfig {
	return &messaging.WriteConfig{
		MaxAttachmentBytes: maxAttachment,
		SelfConversationID: func() string {
			if id := c.selfID(); id != 0 {
				return userID(id)
			}
			return ""
		},
		Send:     c.sendMessage,
		MarkRead: c.markRead,
		Archive:  c.archive,
	}
}

// randomIDFor derives Telegram's random_id from an idempotency key, so
// Telegram itself rejects a duplicate of a retried send.
func randomIDFor(key string) (int64, error) {
	var b [8]byte
	if key == "" {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
	} else {
		sum := messaging.IdempotencyDigest(key)
		copy(b[:], sum[:8])
	}
	return int64(binary.LittleEndian.Uint64(b[:])), nil // #nosec G115 -- any 64-bit value is a valid random_id
}

func (c *Connector) sendMessage(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	api, peer, err := c.peerOf(ctx, req.Conversation.ID)
	if err != nil {
		return messaging.Message{}, err
	}
	rid, err := randomIDFor(req.IdempotencyKey)
	if err != nil {
		return messaging.Message{}, err
	}
	var replyTo tg.InputReplyToClass
	if r := req.ReplyTo; r != nil {
		n, err := strconv.Atoi(messaging.NativeID(r.ID))
		if err != nil {
			return messaging.Message{}, fmt.Errorf("invalid reply_to_message_id")
		}
		replyTo = &tg.InputReplyToMessage{ReplyToMsgID: n}
	}

	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	var upd tg.UpdatesClass
	if a := req.Attachment; a != nil {
		file, err := uploader.NewUploader(api).FromPath(ctx, a.Path)
		if err != nil {
			return messaging.Message{}, c.explain(fmt.Errorf("upload failed: %w", err))
		}
		var media tg.InputMediaClass
		if a.Kind == messaging.KindImage {
			media = &tg.InputMediaUploadedPhoto{File: file}
		} else {
			media = &tg.InputMediaUploadedDocument{File: file, MimeType: a.MIMEType,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: a.FileName}}}
		}
		upd, err = api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{Peer: peer, Media: media, Message: a.Caption, RandomID: rid, ReplyTo: replyTo})
		if err != nil {
			return messaging.Message{}, c.explain(err)
		}
	} else {
		upd, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: peer, Message: req.Text, RandomID: rid, ReplyTo: replyTo})
		if err != nil {
			return messaging.Message{}, c.explain(err)
		}
	}
	id, date := sentID(upd, rid)
	if id == 0 {
		return messaging.Message{}, errors.New("telegram accepted the message but did not report its ID; it will appear in the index with the next update")
	}
	if g := c.gaps.Load(); g != nil {
		// Keep the updates engine's sequence in step with what we just caused.
		_ = g.Handle(ctx, upd)
	}
	return messaging.SentMessage(req, strconv.Itoa(id), userID(c.selfID()), time.Unix(int64(date), 0)), nil
}

// explain turns Telegram errors into messages an agent can act on.
func (c *Connector) explain(err error) error {
	err = c.net.Pacer().Observe(err) // a rate limit on a user request pauses the background too
	if d, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("telegram rate limit: wait %s before sending again", d.Round(time.Second))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("timed out waiting for Telegram (possibly a rate limit); the message was probably not sent — check inbox_get_messages before retrying, or retry with the same idempotency_key")
	}
	switch {
	case tgerr.Is(err, "RANDOM_ID_DUPLICATE"):
		return errors.New("already sent with this idempotency_key")
	case tgerr.Is(err, "CHAT_WRITE_FORBIDDEN", "CHAT_ADMIN_REQUIRED", "CHAT_SEND_PLAIN_FORBIDDEN", "CHAT_SEND_MEDIA_FORBIDDEN"):
		return errors.New("the user is not allowed to post in this chat (e.g. a channel they do not admin, or media is disabled)")
	case tgerr.Is(err, "USER_IS_BLOCKED", "YOU_BLOCKED_USER"):
		return errors.New("this chat is blocked")
	case tgerr.Is(err, "PEER_FLOOD"):
		return errors.New("telegram has limited this account from messaging non-contacts for now")
	}
	return err
}

// sentID finds the new message's ID and date in the response to a send.
func sentID(upd tg.UpdatesClass, rid int64) (id, date int) {
	var list []tg.UpdateClass
	switch u := upd.(type) {
	case *tg.UpdateShortSentMessage:
		return u.ID, u.Date
	case *tg.Updates:
		list, date = u.Updates, u.Date
	case *tg.UpdatesCombined:
		list, date = u.Updates, u.Date
	}
	for _, u := range list {
		if m, ok := u.(*tg.UpdateMessageID); ok && m.RandomID == rid {
			id = m.ID
		}
	}
	for _, u := range list {
		var msg tg.MessageClass
		switch v := u.(type) {
		case *tg.UpdateNewMessage:
			msg = v.Message
		case *tg.UpdateNewChannelMessage:
			msg = v.Message
		}
		if m, ok := msg.(*tg.Message); ok && m.Out && (id == 0 || m.ID == id) {
			id, date = m.ID, m.Date
		}
	}
	return id, date
}
