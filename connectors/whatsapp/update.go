package whatsapp

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// markRead marks a chat read or unread on every linked device, as the
// phone does, and for read also sends the read receipt for the newest
// message when someone else wrote it.
func (c *Connector) markRead(ctx context.Context, conv messaging.Conversation, read bool, last messaging.Message) error {
	cl, jid, err := c.chat(conv.ID)
	if err != nil {
		return err
	}
	key, sender := lastKey(jid, last)
	if read && key != nil && !last.FromMe {
		if err := cl.MarkRead(ctx, []types.MessageID{key.GetID()}, last.Timestamp, jid, sender); err != nil {
			return err
		}
	}
	return cl.SendAppState(ctx, appstate.BuildMarkChatAsRead(jid, read, last.Timestamp, key))
}

// archive archives a chat, or moves it back out of the archive.
func (c *Connector) archive(ctx context.Context, conv messaging.Conversation, archived bool, last messaging.Message) error {
	cl, jid, err := c.chat(conv.ID)
	if err != nil {
		return err
	}
	key, _ := lastKey(jid, last)
	return cl.SendAppState(ctx, appstate.BuildArchive(jid, archived, last.Timestamp, key))
}

// lastKey is the message key WhatsApp wants for the newest message of a
// chat, and its sender in a group (empty in a one-to-one chat); nil when
// none is indexed.
func lastKey(chat types.JID, last messaging.Message) (*waCommon.MessageKey, types.JID) {
	if last.ID == "" {
		return nil, types.JID{}
	}
	key := &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), FromMe: proto.Bool(last.FromMe), ID: proto.String(messaging.NativeID(last.ID))}
	var sender types.JID
	if chat.Server == types.GroupServer && !last.FromMe {
		if j, err := jidOf(last.SenderID); err == nil {
			sender = j
			key.Participant = proto.String(j.String())
		}
	}
	return key, sender
}
