package messenger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // register decoders for image dimensions
	_ "image/jpeg"
	"image/png"
	"os"
	"strconv"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/methods"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	// maxAttachment is Messenger's file size limit.
	maxAttachment = 25 << 20
	// sendTimeout bounds a send including upload and connection waits, so a
	// stuck send fails with a clear error instead of hanging.
	sendTimeout = 90 * time.Second
)

// e2eeWait is how long a send waits for encrypted chats to (re)connect.
var e2eeWait = 15 * time.Second

func (c *Connector) newWriteConfig() *messaging.WriteConfig {
	return &messaging.WriteConfig{
		MaxAttachmentBytes: maxAttachment,
		Send:               c.sendMessage,
		MarkRead:           c.markRead,
		NoMarkUnread:       true,
	}
}

// lightspeed returns the client for unencrypted chats once it can send.
func (c *Connector) lightspeed(ctx context.Context) (*messagix.Client, error) {
	cli := c.cli.Load()
	if cli == nil || cli.WaitUntilCanSendMessages(ctx, 30*time.Second) != nil {
		return nil, messaging.ErrNotConnected(c.net.Title)
	}
	return cli, nil
}

// encrypted returns the client for encrypted chats, waiting a moment for
// it to (re)connect.
func (c *Connector) encrypted(ctx context.Context) (*whatsmeow.Client, error) {
	wa := c.e2ee.Load()
	deadline := time.Now().Add(e2eeWait)
	for wa == nil || !wa.IsConnected() {
		if time.Now().After(deadline) || !clock.Sleep(ctx, 200*time.Millisecond) {
			return nil, errors.New("encrypted chats are not connected right now; check inbox_list_accounts")
		}
		wa = c.e2ee.Load()
	}
	return wa, nil
}

func (c *Connector) sendMessage(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	key, err := parseKey(req.Conversation.ID)
	if err != nil {
		return messaging.Message{}, err
	}
	t, _, err := c.st.thread(ctx, req.Conversation.ID)
	if err != nil {
		return messaging.Message{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	var data []byte
	if a := req.Attachment; a != nil {
		if data, err = os.ReadFile(a.Path); err != nil {
			return messaging.Message{}, err
		}
	}
	var sent messaging.Message
	if t.E2EE {
		sent, err = c.sendEncrypted(ctx, req, key, t, data)
	} else {
		sent, err = c.sendLightspeed(ctx, req, key, data)
	}
	if err != nil {
		return sent, c.explain(err)
	}
	return sent, nil
}

// sendLightspeed sends to an unencrypted chat or group.
func (c *Connector) sendLightspeed(ctx context.Context, req messaging.SendRequest, key int64, data []byte) (messaging.Message, error) {
	cli, err := c.lightspeed(ctx)
	if err != nil {
		return messaging.Message{}, err
	}
	otid := methods.GenerateEpochID()
	task := &socket.SendMessageTask{
		ThreadId:         key,
		Otid:             otid,
		Source:           table.MESSENGER_INBOX_IN_THREAD,
		InitiatingSource: table.FACEBOOK_INBOX,
		SendType:         table.TEXT,
		SyncGroup:        1,
		Text:             req.Text,
	}
	if r := req.ReplyTo; r != nil {
		task.ReplyMetaData = &socket.ReplyMetaData{ReplyMessageId: messaging.NativeID(r.ID), ReplySourceType: 1}
	}
	if a := req.Attachment; a != nil {
		resp, err := cli.GetHTTP().SendMercuryUploadRequest(ctx, key, &httpclient.MercuryUploadMedia{Filename: a.FileName, MimeType: a.MIMEType, MediaData: data})
		if err != nil {
			return messaging.Message{}, fmt.Errorf("upload failed: %w", err)
		}
		id := resp.Payload.RealMetadata.GetFbId()
		if id == 0 {
			return messaging.Message{}, errors.New("upload failed: Messenger returned no attachment ID")
		}
		task.SendType, task.AttachmentFBIds, task.Text = table.MEDIA, []int64{id}, a.Caption
	}
	resp, err := cli.ExecuteTasks(ctx, task)
	if err != nil {
		return messaging.Message{}, err
	}
	otidStr := strconv.FormatInt(otid, 10)
	var msgID string
	for _, r := range resp.LSReplaceOptimsiticMessage {
		if r.OfflineThreadingId == otidStr {
			msgID = r.MessageId
		}
	}
	if msgID == "" {
		for _, f := range resp.LSMarkOptimisticMessageFailed {
			return messaging.Message{}, fmt.Errorf("rejected: %s", f.Message)
		}
		for _, f := range resp.LSHandleFailedTask {
			return messaging.Message{}, fmt.Errorf("rejected: %s", f.Message)
		}
		return messaging.Message{}, errors.New("messenger did not confirm the message; it may still have been sent — check inbox_get_messages before retrying, or retry with the same idempotency_key")
	}
	at := time.Now()
	if ts, err := methods.ParseMessageID(msgID); err == nil && time.Since(time.UnixMilli(ts)).Abs() < time.Hour {
		at = time.UnixMilli(ts)
	}
	_ = c.st.IndexMessageKeep(ctx, msgID, req.Conversation.ID)
	return messaging.SentMessage(req, msgID, personID(c.selfID()), at), nil
}

// sendEncrypted sends to an end-to-end encrypted chat.
func (c *Connector) sendEncrypted(ctx context.Context, req messaging.SendRequest, key int64, t threadInfo, data []byte) (messaging.Message, error) {
	wa, err := c.encrypted(ctx)
	if err != nil {
		return messaging.Message{}, err
	}
	content := &waConsumerApplication.ConsumerApplication_Content{}
	if a := req.Attachment; a != nil {
		media, err := encryptedMedia(ctx, wa, a, data)
		if err != nil {
			return messaging.Message{}, err
		}
		content.Content = media
	} else {
		content.Content = &waConsumerApplication.ConsumerApplication_Content_MessageText{MessageText: &waCommon.MessageText{Text: proto.String(req.Text)}}
	}
	msg := &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: content},
		},
	}
	meta := &waMsgApplication.MessageApplication_Metadata{}
	if r := req.ReplyTo; r != nil {
		sender, err := parseKey(r.SenderID)
		if err == nil {
			meta.QuotedMessage = &waMsgApplication.MessageApplication_Metadata_QuotedMessage{
				StanzaID:    proto.String(messaging.NativeID(r.ID)),
				Participant: proto.String(waTypes.NewJID(strconv.FormatInt(sender, 10), waTypes.MessengerServer).String()),
			}
		}
	}
	id := strconv.FormatInt(methods.GenerateEpochID(), 10)
	resp, err := wa.SendFBMessage(ctx, e2eeJID(key, t), msg, meta, whatsmeow.SendRequestExtra{ID: id})
	if err != nil {
		return messaging.Message{}, err
	}
	return messaging.SentMessage(req, id, personID(c.selfID()), resp.Timestamp), nil
}

// encryptedMedia uploads a file for an encrypted chat and wraps it as the
// matching message type.
func encryptedMedia(ctx context.Context, wa *whatsmeow.Client, a *messaging.Attachment, data []byte) (waConsumerApplication.ConsumerApplication_Content_Content, error) {
	mime := a.MIMEType
	var w, h int
	if a.Kind == messaging.KindImage {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			w, h = cfg.Width, cfg.Height
		}
		if mime == "image/png" {
			data = nrgbaPNG(data) // Messenger rejects some PNG color models
		}
	}
	mt := whatsmeow.MediaDocument
	switch a.Kind {
	case messaging.KindImage:
		mt = whatsmeow.MediaImage
	case messaging.KindVideo:
		mt = whatsmeow.MediaVideo
	case messaging.KindAudio:
		mt = whatsmeow.MediaAudio
	}
	up, err := wa.Upload(ctx, data, mt)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	// Messenger apps refuse to show media without a thumbnail size.
	tw, th := clamp400(w, h)
	if tw == 0 && a.Kind == messaging.KindImage {
		tw, th = 400, 400
	}
	transport := &waMediaTransport.WAMediaTransport{
		Integral: &waMediaTransport.WAMediaTransport_Integral{
			FileSHA256:        up.FileSHA256,
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			DirectPath:        proto.String(up.DirectPath),
			MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
		},
		Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{
			FileLength: proto.Uint64(uint64(len(data))),
			Mimetype:   proto.String(mime),
			Thumbnail: &waMediaTransport.WAMediaTransport_Ancillary_Thumbnail{
				ThumbnailWidth:  proto.Uint32(uint32(tw)), // #nosec G115 -- clamped to 400
				ThumbnailHeight: proto.Uint32(uint32(th)), // #nosec G115
			},
			ObjectID: proto.String(up.ObjectID),
		},
	}
	var caption *waCommon.MessageText
	if a.Caption != "" {
		caption = &waCommon.MessageText{Text: proto.String(a.Caption)}
	}
	switch a.Kind {
	case messaging.KindImage:
		m := &waConsumerApplication.ConsumerApplication_ImageMessage{Caption: caption}
		err = m.Set(&waMediaTransport.ImageTransport{
			Integral:  &waMediaTransport.ImageTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.ImageTransport_Ancillary{Width: proto.Uint32(uint32(w)), Height: proto.Uint32(uint32(h))}, // #nosec G115 -- image dimensions
		})
		return &waConsumerApplication.ConsumerApplication_Content_ImageMessage{ImageMessage: m}, err
	case messaging.KindVideo:
		m := &waConsumerApplication.ConsumerApplication_VideoMessage{Caption: caption}
		err = m.Set(&waMediaTransport.VideoTransport{
			Integral:  &waMediaTransport.VideoTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.VideoTransport_Ancillary{},
		})
		return &waConsumerApplication.ConsumerApplication_Content_VideoMessage{VideoMessage: m}, err
	case messaging.KindAudio:
		m := &waConsumerApplication.ConsumerApplication_AudioMessage{PTT: proto.Bool(false)}
		err = m.Set(&waMediaTransport.AudioTransport{
			Integral:  &waMediaTransport.AudioTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.AudioTransport_Ancillary{},
		})
		return &waConsumerApplication.ConsumerApplication_Content_AudioMessage{AudioMessage: m}, err
	}
	m := &waConsumerApplication.ConsumerApplication_DocumentMessage{FileName: proto.String(a.FileName)}
	err = m.Set(&waMediaTransport.DocumentTransport{
		Integral:  &waMediaTransport.DocumentTransport_Integral{Transport: transport},
		Ancillary: &waMediaTransport.DocumentTransport_Ancillary{},
	})
	return &waConsumerApplication.ConsumerApplication_Content_DocumentMessage{DocumentMessage: m}, err
}

func clamp400(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	if w > h && w > 400 {
		return 400, h * 400 / w
	}
	if h > 400 {
		return w * 400 / h, 400
	}
	return w, h
}

// nrgbaPNG re-encodes a PNG as NRGBA, or returns it unchanged if that fails
// or is unnecessary.
func nrgbaPNG(data []byte) []byte {
	if cfg, err := png.DecodeConfig(bytes.NewReader(data)); err != nil || cfg.ColorModel == color.NRGBAModel {
		return data
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	out := image.NewNRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return data
	}
	return buf.Bytes()
}

// explain turns Messenger errors into messages an agent can act on.
func (c *Connector) explain(err error) error {
	err = c.net.Pacer().Observe(err) // a rate limit on a user request pauses the background too
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("timed out waiting for Messenger; the message was probably not sent — check inbox_get_messages before retrying, or retry with the same idempotency_key")
	case errors.Is(err, httpclient.ErrTokenInvalidated):
		return errors.New("the Messenger session has expired; the user must run `middlebird messenger login` again")
	case errors.Is(err, messagix.ErrClientIsNil), errors.Is(err, whatsmeow.ErrNotConnected):
		return messaging.ErrNotConnected(c.net.Title)
	}
	return err
}
