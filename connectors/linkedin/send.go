package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
	"go.mau.fi/util/jsontime"
)

const (
	// maxAttachment is LinkedIn's attachment size limit in messaging.
	maxAttachment = 20 << 20
	// sendTimeout bounds an upload plus send.
	sendTimeout = 2 * time.Minute
)

func (c *Connector) newWriteConfig() *messaging.WriteConfig {
	return &messaging.WriteConfig{
		MaxAttachmentBytes: maxAttachment,
		Send:               c.sendMessage,
		MarkRead:           c.markRead,
	}
}

// markRead marks a conversation read or unread, as the web app does.
func (c *Connector) markRead(ctx context.Context, conv messaging.Conversation, read bool, _ messaging.Message) error {
	cli := c.client()
	if cli == nil {
		return messaging.ErrNotConnected(c.net.Title)
	}
	urn, err := c.conversationURN(ctx, conv.ID)
	if err != nil {
		return err
	}
	mark := cli.MarkConversationUnread
	if read {
		mark = cli.MarkConversationRead
	}
	if _, err = mark(ctx, urn); isAuthError(err) {
		return errSession
	}
	return err
}

// originToken derives LinkedIn's client-generated message token from the
// idempotency key (a random one without a key), in the UUID form the web
// app uses.
func originToken(key string) string {
	if key == "" {
		return uuid.NewString()
	}
	sum := messaging.IdempotencyDigest(key)
	u, _ := uuid.FromBytes(sum[:16])
	return u.String()
}

func (c *Connector) sendMessage(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	cli := c.client()
	if cli == nil {
		return messaging.Message{}, messaging.ErrNotConnected(c.net.Title)
	}
	conv, err := c.conversationURN(ctx, req.Conversation.ID)
	if err != nil {
		return messaging.Message{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	var rc []linkedingo.SendRenderContent
	body := req.Text
	if a := req.Attachment; a != nil {
		body = a.Caption
		f, err := os.Open(a.Path) // #nosec G304 -- validated by messaging.WriteConfig
		if err != nil {
			return messaging.Message{}, err
		}
		defer func() { _ = f.Close() }()
		// Images go up as photos (shown inline); everything else, video and
		// audio included, as a file the recipient can open.
		typ := linkedingo.MediaUploadTypeFileAttachment
		if a.Kind == messaging.KindImage {
			typ = linkedingo.MediaUploadTypePhotoAttachment
		}
		asset, err := cli.UploadMedia(ctx, typ, a.FileName, a.MIMEType, int(a.Size), f)
		if err != nil {
			return messaging.Message{}, explain(fmt.Errorf("upload failed: %w", err))
		}
		rc = append(rc, linkedingo.SendRenderContent{File: &linkedingo.SendFile{AssetURN: asset, ByteSize: int(a.Size), MediaType: a.MIMEType, Name: a.FileName}})
	}
	if r := req.ReplyTo; r != nil {
		quoted, err := c.repliedMessage(ctx, *r)
		if err != nil {
			return messaging.Message{}, err
		}
		rc = append(rc, linkedingo.SendRenderContent{RepliedMessageContent: quoted})
	}

	resp, err := cli.SendMessage(ctx, conv, linkedingo.SendMessageBody{Text: body}, rc, originToken(req.IdempotencyKey))
	if err != nil {
		return messaging.Message{}, explain(err)
	}
	sent := resp.Data
	if sent.EntityURN.IsEmpty() {
		return messaging.Message{}, errors.New("LinkedIn accepted the message but did not report its ID; it will appear in the index with the next update")
	}
	at := sent.DeliveredAt.Time
	if at.IsZero() {
		at = time.Now()
	}
	m := messaging.SentMessage(req, urnKey(sent.EntityURN), c.selfID(), at)
	_ = c.st.setURN(ctx, m.ID, sent.EntityURN.String())
	return m, nil
}

// repliedMessage describes the quoted message the way LinkedIn expects:
// its URN, sender, time and text.
func (c *Connector) repliedMessage(ctx context.Context, r messaging.Message) (*linkedingo.SendRepliedMessage, error) {
	u, ok, err := c.st.urn(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("cannot reply to %s: its LinkedIn ID is unknown", r.ID)
	}
	sender := strings.TrimPrefix(r.SenderID, ID+":")
	return &linkedingo.SendRepliedMessage{
		OriginalSenderURN:  linkedingo.NewURN(sender).WithPrefix("urn:li:msg_messagingParticipant:urn:li:fsd_profile"),
		OriginalSendAt:     jsontime.UnixMilli{Time: r.Timestamp},
		OriginalMessageURN: linkedingo.NewURN(u),
		MessageBody:        linkedingo.AttributedText{Text: r.Text},
	}, nil
}

// explain turns LinkedIn errors into messages an agent can act on.
// errSession is the error for a request LinkedIn rejected as logged out.
var errSession = errors.New("LinkedIn rejected the session (it expired or was logged out); the user must run `middlebird linkedin login` again")

func explain(err error) error {
	switch {
	case isAuthError(err):
		return errSession
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("timed out waiting for LinkedIn; the message was probably not sent — check inbox_get_messages before retrying, or retry with the same idempotency_key")
	}
	switch statusCode(err) {
	case http.StatusForbidden:
		return errors.New("LinkedIn refused the message (403): the user may not be allowed to message this conversation any more, e.g. an InMail they cannot reply to or a group they left")
	case http.StatusTooManyRequests:
		return errors.New("LinkedIn is rate-limiting this account (429); wait before sending again")
	case http.StatusRequestEntityTooLarge:
		return errors.New("LinkedIn rejected the attachment as too large")
	}
	return err
}
