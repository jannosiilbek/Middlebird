package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// --- IDs ---
//
// Telegram peers are users, basic groups ("chats") and channels (which
// include supergroups). Middlebird IDs keep the kind so they never collide:
//
//	telegram:user12345   telegram:chat678   telegram:channel9012
//	telegram:channel9012/345                 (message 345 in that channel)

func userID(id int64) string    { return fmt.Sprintf("%s:user%d", ID, id) }
func chatID(id int64) string    { return fmt.Sprintf("%s:chat%d", ID, id) }
func channelID(id int64) string { return fmt.Sprintf("%s:channel%d", ID, id) }

func peerConvID(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return userID(p.UserID)
	case *tg.PeerChat:
		return chatID(p.ChatID)
	case *tg.PeerChannel:
		return channelID(p.ChannelID)
	}
	return ""
}

// parseConvID splits a conversation ID into kind and numeric peer ID.
func parseConvID(id string) (kind string, peer int64, err error) {
	rest, ok := strings.CutPrefix(id, ID+":")
	if !ok {
		return "", 0, fmt.Errorf("%q is not a Telegram conversation ID", id)
	}
	for _, k := range []string{"user", "chat", "channel"} {
		if num, ok := strings.CutPrefix(rest, k); ok {
			n, err := strconv.ParseInt(num, 10, 64)
			if err != nil {
				break
			}
			return k, n, nil
		}
	}
	return "", 0, fmt.Errorf("%q is not a Telegram conversation ID (want telegram:user<id>, telegram:chat<id> or telegram:channel<id>)", id)
}

// --- entities: names, types and access hashes ---

func userName(u *tg.User) string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" && u.Username != "" {
		name = "@" + u.Username
	}
	if name == "" && u.Phone != "" {
		name = "+" + u.Phone
	}
	if u.Deleted && name == "" {
		name = "Deleted account"
	}
	return name
}

// nameRank: for contacts, Telegram returns the name the user saved in
// their address book.
func nameRank(u *tg.User) int {
	if u.Contact {
		return messaging.RankContact
	}
	return messaging.RankPushName
}

// storeEntities records names and access hashes from any API response.
func (c *Connector) storeEntities(ctx context.Context, b *messaging.Batch, users map[int64]*tg.User, chats map[int64]*tg.Chat, channels map[int64]*tg.Channel) error {
	for _, u := range users {
		if u.Self {
			if err := b.SetPersonName(ctx, userID(u.ID), "Saved Messages", messaging.RankContact); err != nil {
				return err
			}
			continue
		}
		if !u.Min && u.AccessHash != 0 {
			if err := c.st.SetUserAccessHash(ctx, c.selfID(), u.ID, u.AccessHash); err != nil {
				return err
			}
		}
		if err := b.SetPersonName(ctx, userID(u.ID), userName(u), nameRank(u)); err != nil {
			return err
		}
		// Phone numbers (of contacts) and usernames link people across networks.
		if u.Phone != "" {
			if err := b.AddIdentifier(ctx, userID(u.ID), messaging.IdentPhone, "+"+u.Phone, ID); err != nil {
				return err
			}
		}
		if u.Username != "" {
			if err := b.AddIdentifier(ctx, userID(u.ID), messaging.IdentUsername, u.Username, ID); err != nil {
				return err
			}
		}
	}
	for _, ch := range chats {
		if err := b.EnsureConversation(ctx, messaging.Conversation{ID: chatID(ch.ID), Type: messaging.Group, Name: ch.Title}, messaging.RankChat); err != nil {
			return err
		}
	}
	for _, ch := range channels {
		if !ch.Min && ch.AccessHash != 0 {
			if err := c.st.SetChannelAccessHash(ctx, c.selfID(), ch.ID, ch.AccessHash); err != nil {
				return err
			}
		}
		if err := b.EnsureConversation(ctx, messaging.Conversation{ID: channelID(ch.ID), Type: channelType(ch), Name: ch.Title}, messaging.RankChat); err != nil {
			return err
		}
	}
	return nil
}

func channelType(ch *tg.Channel) messaging.ConversationType {
	if ch.Broadcast && !ch.Megagroup {
		return messaging.Channel
	}
	return messaging.Group
}

func convTypeOf(id string) messaging.ConversationType {
	switch {
	case strings.HasPrefix(id, ID+":user"):
		return messaging.Direct
	default:
		return messaging.Group // channels are created with their real type by storeEntities
	}
}

// --- messages ---

// toMessage converts a Telegram message. ok is false for service messages
// (joins, pins, calls) and empty messages, which are not indexed.
func (c *Connector) toMessage(m tg.MessageClass) (messaging.Message, bool) {
	msg, ok := m.(*tg.Message)
	if !ok {
		return messaging.Message{}, false
	}
	convID := peerConvID(msg.PeerID)
	if convID == "" {
		return messaging.Message{}, false
	}
	out := messaging.Message{
		ID:             messaging.MessageID(convID, strconv.Itoa(msg.ID)),
		ConversationID: convID,
		FromMe:         msg.Out,
		Timestamp:      time.Unix(int64(msg.Date), 0).UTC(),
		Kind:           messaging.KindText,
		Text:           msg.Message,
		Edited:         msg.EditDate != 0 && !msg.EditHide,
	}
	switch {
	case msg.Out:
		out.SenderID = userID(c.selfID())
	case msg.FromID != nil:
		out.SenderID = peerConvID(msg.FromID)
	default:
		out.SenderID = convID // private chats and channel posts
	}
	// Replies to messages in another chat (quotes across chats) are not linked.
	if h, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok && h.ReplyToMsgID != 0 && h.ReplyToPeerID == nil {
		out.ReplyToID = messaging.MessageID(convID, strconv.Itoa(h.ReplyToMsgID))
	}
	if msg.Media != nil {
		kind, extra, media := mediaOf(msg.Media)
		out.Kind, out.Media = kind, media
		if out.Text == "" {
			out.Text = extra
		}
	}
	if out.Kind == messaging.KindText && out.Text == "" {
		return out, false
	}
	return out, true
}

func mediaOf(m tg.MessageMediaClass) (messaging.Kind, string, *messaging.Media) {
	switch m := m.(type) {
	case *tg.MessageMediaPhoto:
		return messaging.KindImage, "", &messaging.Media{MIMEType: "image/jpeg"}
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return messaging.KindDocument, "", &messaging.Media{}
		}
		md := &messaging.Media{MIMEType: doc.MimeType, SizeBytes: doc.Size}
		kind := messaging.KindDocument
		for _, a := range doc.Attributes {
			switch a := a.(type) {
			case *tg.DocumentAttributeFilename:
				md.FileName = a.FileName
			case *tg.DocumentAttributeAudio:
				md.DurationSeconds = a.Duration
				kind = messaging.KindAudio
				if a.Voice {
					kind = messaging.KindVoice
				}
			case *tg.DocumentAttributeVideo:
				md.DurationSeconds = int(a.Duration)
				kind = messaging.KindVideo
			case *tg.DocumentAttributeSticker:
				kind = messaging.KindSticker
			case *tg.DocumentAttributeAnimated:
				if kind == messaging.KindDocument {
					kind = messaging.KindVideo
				}
			}
		}
		return kind, "", md
	case *tg.MessageMediaGeo, *tg.MessageMediaGeoLive:
		return messaging.KindLocation, "", nil
	case *tg.MessageMediaVenue:
		return messaging.KindLocation, strings.TrimSpace(m.Title + " " + m.Address), nil
	case *tg.MessageMediaContact:
		return messaging.KindContact, strings.TrimSpace(m.FirstName + " " + m.LastName), nil
	case *tg.MessageMediaPoll:
		var opts []string
		for _, a := range m.Poll.Answers {
			if pa, ok := a.(*tg.PollAnswer); ok {
				opts = append(opts, pa.Text.Text)
			}
		}
		return messaging.KindPoll, strings.TrimSpace(m.Poll.Question.Text + " (" + strings.Join(opts, " / ") + ")"), nil
	case *tg.MessageMediaWebPage:
		return messaging.KindText, "", nil
	}
	return messaging.KindOther, "", nil
}

// ingest stores one message. live increments the unread count for incoming
// messages (history ingest takes unread counts from the dialog list).
func (c *Connector) ingest(ctx context.Context, b *messaging.Batch, m tg.MessageClass, live bool) (bool, error) {
	msg, ok := c.toMessage(m)
	if !ok {
		return false, nil
	}
	changed, err := b.PutMessage(ctx, msg, convTypeOf(msg.ConversationID))
	if err != nil {
		return false, err
	}
	if live && c.selfID() != 0 {
		if err := b.RecordArrival(ctx, msg.ID, userID(c.selfID())); err != nil {
			return false, err
		}
	}
	if r, ok := m.(*tg.Message).GetReactions(); ok {
		if err := b.SetReactions(ctx, msg.ID, c.reactions(msg.ConversationID, r)); err != nil {
			return false, err
		}
	}
	if !changed {
		return false, nil
	}
	// Telegram deletes in private chats and basic groups carry only the
	// message ID, so remember which conversation it belongs to.
	if !strings.HasPrefix(msg.ConversationID, ID+":channel") {
		native, _ := strconv.Atoi(messaging.NativeID(msg.ID))
		if err := c.st.IndexMessage(ctx, native, msg.ConversationID); err != nil {
			return false, err
		}
	}
	if live {
		c.dialogs.Store(msg.ConversationID, true) // a chat joined since the last dialog sync
		err = b.Arrived(ctx, msg.ConversationID, msg.FromMe)
	}
	return true, err
}

// reactions converts the reactions to a message of conversation conv, as
// Telegram reports them with the message or on their own. It names who reacted in private chats and small groups;
// in a private chat without names the user's own choice and the rest
// (the other person's) are told apart. Custom emoji show as ✨, paid
// reactions as ⭐.
func (c *Connector) reactions(conv string, r tg.MessageReactions) []messaging.Reaction {
	me := userID(c.selfID())
	var rs []messaging.Reaction
	if len(r.RecentReactions) > 0 {
		for _, p := range r.RecentReactions {
			who := peerConvID(p.PeerID)
			if p.My {
				who = me
			}
			rs = append(rs, messaging.Reaction{SenderID: who, FromMe: who == me, Emoji: emojiOf(p.Reaction)})
		}
		return rs
	}
	if !strings.HasPrefix(conv, ID+":user") {
		return nil
	}
	for _, n := range r.Results {
		count := n.Count
		if _, mine := n.GetChosenOrder(); mine {
			rs, count = append(rs, messaging.Reaction{SenderID: me, FromMe: true, Emoji: emojiOf(n.Reaction)}), count-1
		}
		if count > 0 && conv != me {
			rs = append(rs, messaging.Reaction{SenderID: conv, Emoji: emojiOf(n.Reaction)})
		}
	}
	return rs
}

func emojiOf(r tg.ReactionClass) string {
	switch r := r.(type) {
	case *tg.ReactionEmoji:
		return r.Emoticon
	case *tg.ReactionCustomEmoji:
		return "✨"
	case *tg.ReactionPaid:
		return "⭐"
	}
	return ""
}

// --- live updates ---

func (c *Connector) registerHandlers(d tg.UpdateDispatcher) {
	// message stores a new or edited message, with the entities of a new one,
	// in one batch.
	message := func(ctx context.Context, e *tg.Entities, m tg.MessageClass, live bool) error {
		return c.msgs.Batch(ctx, func(b *messaging.Batch) error {
			if e != nil {
				if err := c.storeEntities(ctx, b, e.Users, e.Chats, e.Channels); err != nil {
					return err
				}
			}
			_, err := c.ingest(ctx, b, m, live)
			return err
		})
	}
	d.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		return c.logErr("new_message", func() error { return message(ctx, &e, u.Message, true) })
	})
	d.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return c.logErr("new_channel_message", func() error { return message(ctx, &e, u.Message, true) })
	})
	d.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		return c.logErr("edit_message", func() error { return message(ctx, nil, u.Message, false) })
	})
	d.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		return c.logErr("edit_channel_message", func() error { return message(ctx, nil, u.Message, false) })
	})
	d.OnMessageReactions(func(ctx context.Context, _ tg.Entities, u *tg.UpdateMessageReactions) error {
		return c.logErr("message_reactions", func() error {
			conv := peerConvID(u.Peer)
			// A message we never saw is fine.
			return messaging.IgnoreNotFound(c.msgs.Batch(ctx, func(b *messaging.Batch) error {
				return b.SetReactions(ctx, messaging.MessageID(conv, strconv.Itoa(u.MsgID)), c.reactions(conv, u.Reactions))
			}))
		})
	})
	d.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		return c.logErr("delete_messages", func() error {
			return c.msgs.Batch(ctx, func(b *messaging.Batch) error {
				for _, id := range u.Messages {
					conv, ok, err := c.st.ConversationOf(ctx, id)
					if err != nil {
						return err
					}
					if ok {
						_ = b.DeleteMessage(ctx, messaging.MessageID(conv, strconv.Itoa(id)))
					}
				}
				return nil
			})
		})
	})
	d.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		return c.logErr("delete_channel_messages", func() error {
			return c.msgs.Batch(ctx, func(b *messaging.Batch) error {
				for _, id := range u.Messages {
					_ = b.DeleteMessage(ctx, messaging.MessageID(channelID(u.ChannelID), strconv.Itoa(id)))
				}
				return nil
			})
		})
	})
	d.OnReadHistoryInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadHistoryInbox) error {
		return c.logErr("read_inbox", func() error { return c.msgs.SetUnread(ctx, peerConvID(u.Peer), u.StillUnreadCount) })
	})
	d.OnReadChannelInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadChannelInbox) error {
		return c.logErr("read_channel_inbox", func() error {
			return c.msgs.SetUnread(ctx, channelID(u.ChannelID), u.StillUnreadCount)
		})
	})
	d.OnUserName(func(ctx context.Context, _ tg.Entities, u *tg.UpdateUserName) error {
		return c.logErr("user_name", func() error {
			return c.msgs.SetPersonName(ctx, userID(u.UserID), strings.TrimSpace(u.FirstName+" "+u.LastName), messaging.RankPushName)
		})
	})
}

// logErr runs fn, logs a failure and returns nil: one bad update must not
// stall the updates engine.
func (c *Connector) logErr(what string, fn func() error) error {
	if err := fn(); err != nil {
		c.log.Error("telegram ingest failed", "update", what, "err", err)
		return err
	}
	return nil
}
