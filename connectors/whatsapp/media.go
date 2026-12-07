package whatsapp

import (
	"context"
	"errors"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// mediaRef is what downloading a message's media takes later: the media
// part of the message (URL, direct path, keys and hashes) without its
// thumbnail and context, as a protobuf. Nil when it has no media.
func mediaRef(m *waE2E.Message) []byte {
	ref := &waE2E.Message{}
	switch {
	case m.GetImageMessage() != nil:
		x := proto.CloneOf(m.GetImageMessage())
		x.JPEGThumbnail, x.ContextInfo = nil, nil
		ref.ImageMessage = x
	case m.GetVideoMessage() != nil || m.GetPtvMessage() != nil:
		x := proto.CloneOf(m.GetVideoMessage())
		if x == nil {
			x = proto.CloneOf(m.GetPtvMessage())
		}
		x.JPEGThumbnail, x.ContextInfo = nil, nil
		ref.VideoMessage = x
	case m.GetAudioMessage() != nil:
		x := proto.CloneOf(m.GetAudioMessage())
		x.Waveform, x.ContextInfo = nil, nil
		ref.AudioMessage = x
	case m.GetDocumentMessage() != nil:
		x := proto.CloneOf(m.GetDocumentMessage())
		x.JPEGThumbnail, x.ContextInfo = nil, nil
		ref.DocumentMessage = x
	case m.GetStickerMessage() != nil:
		x := proto.CloneOf(m.GetStickerMessage())
		x.PngThumbnail, x.ContextInfo = nil, nil
		ref.StickerMessage = x
	default:
		return nil
	}
	b, _ := proto.Marshal(ref)
	return b
}

// download fetches and decrypts a message's media from WhatsApp's servers.
// The phone keeps media there for a limited time, so old files may be gone.
func (c *Connector) download(ctx context.Context, m messaging.Message) ([]byte, error) {
	if len(m.Media.Ref) == 0 {
		return nil, errors.New("this message was indexed before Middlebird kept download keys; open it on the phone")
	}
	cl, _, err := c.chat(m.ConversationID)
	if err != nil {
		return nil, err
	}
	var ref waE2E.Message
	if err := proto.Unmarshal(m.Media.Ref, &ref); err != nil {
		return nil, err
	}
	var d whatsmeow.DownloadableMessage
	switch {
	case ref.ImageMessage != nil:
		d = ref.ImageMessage
	case ref.VideoMessage != nil:
		d = ref.VideoMessage
	case ref.AudioMessage != nil:
		d = ref.AudioMessage
	case ref.DocumentMessage != nil:
		d = ref.DocumentMessage
	case ref.StickerMessage != nil:
		d = ref.StickerMessage
	default:
		return nil, errors.New("the message's download key has no media")
	}
	return cl.Download(ctx, d)
}
