package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// download fetches a message again for its file reference (they expire)
// and downloads its photo or document.
func (c *Connector) download(ctx context.Context, m messaging.Message) ([]byte, error) {
	rpc, peer, err := c.peerOf(ctx, m.ConversationID)
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(messaging.NativeID(m.ID))
	if err != nil {
		return nil, fmt.Errorf("invalid message ID %q", m.ID)
	}
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: n}}
	var res tg.MessagesMessagesClass
	if ch, ok := peer.(*tg.InputPeerChannel); ok {
		res, err = rpc.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}, ID: ids})
	} else {
		res, err = rpc.MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return nil, c.explain(err)
	}
	msgs, _, _ := unpackMessages(res)
	if len(msgs) == 0 {
		return nil, errors.New("telegram no longer has the message")
	}
	msg, ok := msgs[0].(*tg.Message)
	if !ok {
		return nil, errors.New("telegram no longer has the message")
	}
	loc, size, err := fileLocation(msg.Media)
	if err != nil {
		return nil, err
	}
	if err := api.CheckFileSize(size, "in Telegram"); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := downloader.NewDownloader().Download(rpc, loc).Stream(ctx, &buf); err != nil {
		return nil, c.explain(err)
	}
	return buf.Bytes(), nil
}

// fileLocation is where a message's photo (its largest size) or document
// is, and its size in bytes when known.
func fileLocation(media tg.MessageMediaClass) (tg.InputFileLocationClass, int64, error) {
	switch md := media.(type) {
	case *tg.MessageMediaPhoto:
		if p, ok := md.Photo.(*tg.Photo); ok {
			typ, size := "", 0
			for _, s := range p.Sizes {
				switch s := s.(type) {
				case *tg.PhotoSize:
					if s.Size > size {
						typ, size = s.Type, s.Size
					}
				case *tg.PhotoSizeProgressive:
					if n := len(s.Sizes); n > 0 && s.Sizes[n-1] > size {
						typ, size = s.Type, s.Sizes[n-1]
					}
				}
			}
			if typ != "" {
				return &tg.InputPhotoFileLocation{ID: p.ID, AccessHash: p.AccessHash, FileReference: p.FileReference, ThumbSize: typ}, int64(size), nil
			}
		}
	case *tg.MessageMediaDocument:
		if d, ok := md.Document.(*tg.Document); ok {
			return &tg.InputDocumentFileLocation{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference}, d.Size, nil
		}
	}
	return nil, 0, errors.New("the message has no downloadable photo or file (any more)")
}
