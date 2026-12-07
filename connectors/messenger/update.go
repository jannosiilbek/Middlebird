package messenger

import (
	"context"
	"strconv"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	waTypes "go.mau.fi/whatsmeow/types"
)

// markRead marks a chat read up to its newest message, as opening it in
// the app does. Messenger has no way to mark a chat unread again
// (WriteConfig.NoMarkUnread), so read is always true.
func (c *Connector) markRead(ctx context.Context, conv messaging.Conversation, _ bool, last messaging.Message) error {
	key, err := parseKey(conv.ID)
	if err != nil {
		return err
	}
	t, _, err := c.st.thread(ctx, conv.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	at := last.Timestamp
	if at.IsZero() {
		at = time.Now()
	}
	if !t.E2EE {
		cli, err := c.lightspeed(ctx)
		if err != nil {
			return err
		}
		_, err = cli.ExecuteTasks(ctx, &socket.ThreadMarkReadTask{ThreadId: key, LastReadWatermarkTs: at.UnixMilli(), SyncGroup: 1})
		return c.explain(err)
	}
	if last.ID == "" || last.FromMe {
		return nil // nothing someone else wrote to acknowledge
	}
	wa, err := c.encrypted(ctx)
	if err != nil {
		return err
	}
	var sender waTypes.JID // set in groups only
	if table.ThreadType(t.Type) == table.ENCRYPTED_OVER_WA_GROUP {
		if s, err := parseKey(last.SenderID); err == nil {
			sender = waTypes.NewJID(strconv.FormatInt(s, 10), waTypes.MessengerServer)
		}
	}
	return c.explain(wa.MarkRead(ctx, []waTypes.MessageID{messaging.NativeID(last.ID)}, at, e2eeJID(key, t), sender))
}
