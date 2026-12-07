package whatsapp

import (
	"context"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// handleEvent receives every whatsmeow event. With SynchronousAck, messages
// are acknowledged only after this returns.
func (c *Connector) handleEvent(evt any) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	switch e := evt.(type) {
	case *events.Message:
		err = c.msgs.Batch(ctx, func(b *messaging.Batch) error { return c.ingestMessage(ctx, b, e, false) })
	case *events.HistorySync:
		err = c.ingestHistory(ctx, e.Data)
		if err == nil && e.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			c.onDemandAnswered(e.Data)
		}
		c.background(c.joinLIDs) // history teaches phone numbers of LIDs
	case *events.PushName:
		err = c.msgs.SetPersonName(ctx, c.personID(ctx, e.JID), e.NewPushName, messaging.RankPushName)
	case *events.Contact:
		if name := e.Action.GetFullName(); name != "" {
			err = c.msgs.SetPersonName(ctx, c.personID(ctx, e.JID), name, messaging.RankContact)
		} else if name := e.Action.GetFirstName(); name != "" {
			err = c.msgs.SetPersonName(ctx, c.personID(ctx, e.JID), name, messaging.RankContact)
		}
	case *events.GroupInfo:
		if e.Name != nil {
			err = c.msgs.SetConversationName(ctx, c.conversationID(ctx, e.JID), e.Name.Name, messaging.RankChat)
		}
		if len(e.Join) > 0 || len(e.Leave) > 0 {
			jid := e.JID
			c.background(func(ctx context.Context) { c.refreshGroup(ctx, jid) })
		}
	case *events.JoinedGroup:
		err = c.msgs.Batch(ctx, func(b *messaging.Batch) error { return c.storeGroup(ctx, b, &e.GroupInfo) })
	case *events.Receipt:
		// The user read a chat on another device.
		if e.IsFromMe && (e.Type == types.ReceiptTypeRead || e.Type == types.ReceiptTypeReadSelf) {
			err = c.msgs.SetUnread(ctx, c.conversationID(ctx, e.Chat), 0)
		}
	case *events.MarkChatAsRead:
		if e.Action.GetRead() {
			err = c.msgs.SetUnread(ctx, c.conversationID(ctx, e.JID), 0)
		}
	case *events.PairSuccess:
		c.SetStatus(func(r *runState) {
			r.linked, r.account, r.pushName, r.problem = true, e.ID.ToNonAD(), e.BusinessName, ""
		})
	case *events.Connected:
		c.setConnected(true)
		c.background(c.refreshDirectory)
		c.background(c.joinLIDs)
	case *events.Disconnected:
		c.setConnected(false)
	case *events.LoggedOut:
		c.setProblem("logged out from the phone (" + e.Reason.String() + "): run `middlebird whatsapp link` again")
	case *events.StreamReplaced:
		c.setProblem("another client took over this WhatsApp session")
	case *events.TemporaryBan:
		c.setProblem("WhatsApp temporarily banned this account: " + e.String())
	case *events.ClientOutdated:
		c.setProblem("WhatsApp rejected this client version: update Middlebird (go get -u go.mau.fi/whatsmeow)")
	}
	if err != nil {
		c.log.Error("whatsapp ingest failed", "event", eventName(evt), "err", err)
	}
	return err == nil
}

func eventName(evt any) string {
	switch evt.(type) {
	case *events.Message:
		return "message"
	case *events.HistorySync:
		return "history_sync"
	default:
		return "other"
	}
}

// setConnected records the connection state; connecting clears the
// problem.
func (c *Connector) setConnected(connected bool) {
	c.SetStatus(func(r *runState) {
		r.connected = connected
		if connected {
			r.lastConnectedAt = time.Now()
			r.problem = ""
		}
	})
}

func (c *Connector) setProblem(p string) {
	c.SetStatus(func(r *runState) { r.problem, r.connected = p, false })
	c.log.Error("whatsapp session unusable", "detail", p)
}

// --- identity normalisation ---

// canonical maps a JID to the form used in Middlebird IDs: device part stripped,
// and LID (privacy) addresses replaced by the phone-number JID when known,
// so a person has one ID across chats.
func (c *Connector) canonical(ctx context.Context, j types.JID) types.JID {
	j = j.ToNonAD()
	if j.Server == types.HiddenUserServer && c.client != nil {
		if pn, err := c.client.Store.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD()
		}
	}
	return j
}

// jidOf parses the JID of a Middlebird person or conversation ID.
func jidOf(id string) (types.JID, error) { return types.ParseJID(strings.TrimPrefix(id, ID+":")) }

func (c *Connector) conversationID(ctx context.Context, chat types.JID) string {
	return ID + ":" + c.canonical(ctx, chat).String()
}

func (c *Connector) personID(ctx context.Context, j types.JID) string {
	return ID + ":" + c.canonical(ctx, j).String()
}

// skipChat drops chats that are not conversations: status updates,
// broadcast lists and channels.
func skipChat(chat types.JID) bool {
	switch chat.Server {
	case types.BroadcastServer, types.NewsletterServer:
		return true
	}
	return chat == types.StatusBroadcastJID
}

func convType(chat types.JID) messaging.ConversationType {
	if chat.Server == types.GroupServer {
		return messaging.Group
	}
	return messaging.Direct
}

// --- messages ---

func (c *Connector) ingestMessage(ctx context.Context, b *messaging.Batch, e *events.Message, history bool) error {
	chat := e.Info.Chat
	if skipChat(chat) || e.Message == nil {
		return nil
	}
	convID := c.conversationID(ctx, chat)

	if pm := e.Message.GetProtocolMessage(); pm != nil {
		target := messaging.MessageID(convID, pm.GetKey().GetID())
		var err error
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			err = b.DeleteMessage(ctx, target)
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			text, _, _, _ := content(pm.GetEditedMessage())
			err = b.EditMessage(ctx, target, text)
		}
		return messaging.IgnoreNotFound(err) // edit or delete of a message we never saw
	}

	sender := c.senderID(ctx, e.Info.Sender, e.Info.IsFromMe)
	if r := e.Message.GetReactionMessage(); r != nil {
		return c.react(ctx, b, convID, r.GetKey().GetID(), sender, e.Info.IsFromMe, r.GetText())
	}
	text, kind, replyTo, media := content(e.Message)
	if kind == "" {
		return nil // poll votes, key distribution and other non-messages
	}
	if media != nil {
		media.Ref = mediaRef(e.Message)
	}
	m := messaging.Message{
		ID:             messaging.MessageID(convID, e.Info.ID),
		ConversationID: convID,
		SenderID:       sender,
		FromMe:         e.Info.IsFromMe,
		Timestamp:      e.Info.Timestamp.UTC(),
		Kind:           kind,
		Text:           text,
		Media:          media,
		Edited:         e.IsEdit,
	}
	if replyTo != "" {
		m.ReplyToID = messaging.MessageID(convID, replyTo)
	}
	if !e.Info.IsFromMe {
		m.SenderName = e.Info.PushName
	}
	changed, err := b.PutMessage(ctx, m, convType(chat))
	if err == nil && !history {
		st, _ := c.Snapshot()
		if st.linked {
			err = b.RecordArrival(ctx, m.ID, ID+":"+st.account.String())
		}
	}
	if err != nil || !changed {
		return err
	}
	if err := fillAddressName(ctx, b, convID); err != nil {
		return err
	}
	if m.SenderName == "" && !m.FromMe {
		if err := fillAddressName(ctx, b, m.SenderID); err != nil {
			return err
		}
	}
	if history {
		return nil
	}
	// Live message: keep the unread count roughly in step with the phone.
	if !e.Info.IsFromMe && e.Info.PushName != "" {
		if err := b.SetPersonName(ctx, m.SenderID, e.Info.PushName, messaging.RankPushName); err != nil {
			return err
		}
	}
	return b.Arrived(ctx, convID, e.Info.IsFromMe)
}

// senderID is the handle of a message's sender: for the user's own
// messages their own device's account, whichever device sent it.
func (c *Connector) senderID(ctx context.Context, sender types.JID, fromMe bool) string {
	if fromMe && c.client != nil && c.client.Store.ID != nil {
		sender = *c.client.Store.ID
	}
	return c.personID(ctx, sender)
}

// react sets (or with an empty emoji takes back) a reaction to message
// target of a conversation.
func (c *Connector) react(ctx context.Context, b *messaging.Batch, convID, target, sender string, fromMe bool, emoji string) error {
	err := b.React(ctx, messaging.MessageID(convID, target), messaging.Reaction{SenderID: sender, FromMe: fromMe, Emoji: emoji})
	return messaging.IgnoreNotFound(err) // a reaction to a message we never saw
}

// content extracts text, kind, reply target and media metadata. An empty
// kind means the message carries nothing worth indexing.
func content(m *waE2E.Message) (text string, kind messaging.Kind, replyTo string, media *messaging.Media) {
	if m == nil {
		return "", "", "", nil
	}
	ctxInfo := func(ci *waE2E.ContextInfo) string { return ci.GetStanzaID() }
	switch {
	case m.GetConversation() != "":
		return m.GetConversation(), messaging.KindText, "", nil
	case m.GetExtendedTextMessage() != nil:
		x := m.GetExtendedTextMessage()
		return x.GetText(), messaging.KindText, ctxInfo(x.GetContextInfo()), nil
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		return x.GetCaption(), messaging.KindImage, ctxInfo(x.GetContextInfo()), &messaging.Media{MIMEType: x.GetMimetype(), SizeBytes: int64(x.GetFileLength())} // #nosec G115 -- file sizes fit int64
	case m.GetVideoMessage() != nil || m.GetPtvMessage() != nil:
		x := m.GetVideoMessage()
		if x == nil {
			x = m.GetPtvMessage()
		}
		return x.GetCaption(), messaging.KindVideo, ctxInfo(x.GetContextInfo()), &messaging.Media{MIMEType: x.GetMimetype(), SizeBytes: int64(x.GetFileLength()), DurationSeconds: int(x.GetSeconds())} // #nosec G115
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		k := messaging.KindAudio
		if x.GetPTT() {
			k = messaging.KindVoice
		}
		return "", k, ctxInfo(x.GetContextInfo()), &messaging.Media{MIMEType: x.GetMimetype(), SizeBytes: int64(x.GetFileLength()), DurationSeconds: int(x.GetSeconds())} // #nosec G115
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		t := x.GetCaption()
		if t == "" {
			t = x.GetTitle()
		}
		return t, messaging.KindDocument, ctxInfo(x.GetContextInfo()), &messaging.Media{MIMEType: x.GetMimetype(), FileName: x.GetFileName(), SizeBytes: int64(x.GetFileLength())} // #nosec G115
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		return "", messaging.KindSticker, ctxInfo(x.GetContextInfo()), &messaging.Media{MIMEType: x.GetMimetype(), SizeBytes: int64(x.GetFileLength())} // #nosec G115
	case m.GetLocationMessage() != nil:
		x := m.GetLocationMessage()
		return strings.TrimSpace(x.GetName() + " " + x.GetAddress()), messaging.KindLocation, ctxInfo(x.GetContextInfo()), nil
	case m.GetLiveLocationMessage() != nil:
		return m.GetLiveLocationMessage().GetCaption(), messaging.KindLocation, ctxInfo(m.GetLiveLocationMessage().GetContextInfo()), nil
	case m.GetContactMessage() != nil:
		return m.GetContactMessage().GetDisplayName(), messaging.KindContact, ctxInfo(m.GetContactMessage().GetContextInfo()), nil
	case m.GetContactsArrayMessage() != nil:
		return m.GetContactsArrayMessage().GetDisplayName(), messaging.KindContact, "", nil
	case m.GetPollCreationMessage() != nil || m.GetPollCreationMessageV3() != nil:
		x := m.GetPollCreationMessage()
		if x == nil {
			x = m.GetPollCreationMessageV3()
		}
		opts := make([]string, 0, len(x.GetOptions()))
		for _, o := range x.GetOptions() {
			opts = append(opts, o.GetOptionName())
		}
		return strings.TrimSpace(x.GetName() + " (" + strings.Join(opts, " / ") + ")"), messaging.KindPoll, ctxInfo(x.GetContextInfo()), nil
	}
	return "", "", "", nil
}

// addressName is the fallback display name for a person: their phone
// number in international format. LID (privacy) IDs have no number.
func addressName(id string) string {
	j, err := jidOf(id)
	if err != nil || j.Server != types.DefaultUserServer || j.User == "" {
		return ""
	}
	return "+" + j.User
}

// fillAddressName sets the phone-number fallback name for a person or
// direct conversation; it never replaces a real name.
func fillAddressName(ctx context.Context, b *messaging.Batch, id string) error {
	if name := addressName(id); name != "" {
		return b.SetPersonName(ctx, id, name, messaging.RankAddress)
	}
	return nil
}

// --- history sync ---

// ingestHistory indexes one history-sync chunk in one batch.
func (c *Connector) ingestHistory(ctx context.Context, h *waHistorySync.HistorySync) error {
	if h == nil {
		return nil
	}
	var nConv, nMsg int
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		var err error
		nConv, nMsg, err = c.ingestChunk(ctx, b, h)
		return err
	})
	if err != nil {
		return err
	}
	c.recordSync(ctx, h.GetSyncType().String(), int(h.GetProgress()), nConv, nMsg)
	return nil
}

// ingestChunk writes a history-sync chunk to b and returns how many
// conversations and messages it held.
func (c *Connector) ingestChunk(ctx context.Context, b *messaging.Batch, h *waHistorySync.HistorySync) (nConv, nMsg int, err error) {
	for _, p := range h.GetPushnames() {
		if j, err := types.ParseJID(p.GetID()); err == nil && p.GetPushname() != "" {
			if err := b.SetPersonName(ctx, c.personID(ctx, j), p.GetPushname(), messaging.RankPushName); err != nil {
				return nConv, nMsg, err
			}
		}
	}
	for _, conv := range h.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil || skipChat(chat) {
			continue
		}
		// Prefer the phone-number JID the history gives for LID chats.
		if chat.Server == types.HiddenUserServer {
			if pn, err := types.ParseJID(conv.GetPnJID()); err == nil && !pn.IsEmpty() {
				chat = pn
			}
		}
		convID := c.conversationID(ctx, chat)
		name := conv.GetName()
		if name == "" {
			name = conv.GetDisplayName()
		}
		mc := messaging.Conversation{
			ID: convID, Type: convType(chat), Name: name, UnreadCount: int(conv.GetUnreadCount()), Archived: conv.GetArchived(),
			LastMessageAt: unixTime(conv.GetConversationTimestamp()),
		}
		// An on-demand answer (older messages, see backfill) carries no
		// current unread or archived state.
		upsert := b.UpsertConversation
		if h.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			upsert = b.EnsureConversation
		}
		if err := upsert(ctx, mc, messaging.RankChat); err != nil {
			return nConv, nMsg, err
		}
		if err := fillAddressName(ctx, b, convID); err != nil {
			return nConv, nMsg, err
		}
		nConv++
		for _, hm := range conv.GetMessages() {
			if hm.GetMessage() == nil || c.client == nil {
				continue
			}
			evt, err := c.client.ParseWebMessage(chat, hm.GetMessage())
			if err != nil {
				continue
			}
			if err := c.ingestMessage(ctx, b, evt, true); err != nil {
				return nConv, nMsg, err
			}
			// History carries a message's reactions with it.
			for _, r := range hm.GetMessage().GetReactions() {
				k := r.GetKey()
				who := chat
				if p, err := types.ParseJID(k.GetParticipant()); err == nil && k.GetParticipant() != "" {
					who = p
				}
				if err := c.react(ctx, b, convID, evt.Info.ID, c.senderID(ctx, who, k.GetFromMe()), k.GetFromMe(), r.GetText()); err != nil {
					return nConv, nMsg, err
				}
			}
			nMsg++
		}
	}
	return nConv, nMsg, nil
}

func unixTime(sec uint64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(int64(sec), 0).UTC() // #nosec G115 -- WhatsApp timestamps fit int64
}

// --- directory: contacts and groups ---

// refreshDirectory loads contact names and groups after connecting; each
// list is stored in one batch.
func (c *Connector) refreshDirectory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if c.client == nil || !c.client.IsConnected() {
		return
	}
	contacts, err := c.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		c.log.Warn("whatsapp: load contacts", "err", err)
	}
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for j, info := range contacts {
			id := c.personID(ctx, j)
			switch {
			case info.FullName != "":
				_ = b.SetPersonName(ctx, id, info.FullName, messaging.RankContact)
			case info.FirstName != "":
				_ = b.SetPersonName(ctx, id, info.FirstName, messaging.RankContact)
			case info.BusinessName != "":
				_ = b.SetPersonName(ctx, id, info.BusinessName, messaging.RankPushName)
			case info.PushName != "":
				_ = b.SetPersonName(ctx, id, info.PushName, messaging.RankPushName)
			}
		}
		return nil
	}); err != nil {
		c.log.Warn("whatsapp: store contacts", "err", err)
	}
	groups, err := c.client.GetJoinedGroups(ctx)
	if err != nil {
		c.log.Warn("whatsapp: load groups", "err", err)
		return
	}
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, g := range groups {
			if err := c.storeGroup(ctx, b, g); err != nil {
				c.log.Warn("whatsapp: store group", "err", err)
			}
		}
		return nil
	}); err != nil {
		c.log.Warn("whatsapp: store groups", "err", err)
	}
	c.log.Info("whatsapp directory refreshed", "contacts", len(contacts), "groups", len(groups))
}

// joinLIDs gives each LID handle (a person first seen by their privacy
// address, in a group) the phone number WhatsApp has since told for it,
// so the linker joins it to the phone-number handle of the same person;
// handles written once the number is known use it directly (canonical).
func (c *Connector) joinLIDs(ctx context.Context) {
	if c.client == nil || !c.lidMu.TryLock() {
		return
	}
	defer c.lidMu.Unlock()
	lids, err := c.msgs.HandleIDs(ctx, ID+":", "@"+types.HiddenUserServer)
	if err != nil {
		c.log.Warn("whatsapp: list LID handles", "err", err)
		return
	}
	n := 0
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, h := range lids {
			j, err := jidOf(h)
			if err != nil {
				continue
			}
			pn, err := c.client.Store.LIDs.GetPNForLID(ctx, j)
			if err != nil || pn.IsEmpty() {
				continue
			}
			if err := b.AddIdentifier(ctx, h, messaging.IdentPhone, "+"+pn.User, ID); err != nil {
				return err
			}
			n++
		}
		return nil
	}); err != nil {
		c.log.Warn("whatsapp: join LID handles to phone numbers", "err", err)
		return
	}
	c.log.Debug("whatsapp: LID handles with a known phone number", "handles", len(lids), "known", n)
}

func (c *Connector) refreshGroup(ctx context.Context, j types.JID) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if c.client == nil || !c.client.IsConnected() {
		return
	}
	g, err := c.client.GetGroupInfo(ctx, j)
	if err != nil {
		c.log.Warn("whatsapp: group info", "err", err)
		return
	}
	_ = c.msgs.Batch(ctx, func(b *messaging.Batch) error { return c.storeGroup(ctx, b, g) })
}

func (c *Connector) storeGroup(ctx context.Context, b *messaging.Batch, g *types.GroupInfo) error {
	convID := c.conversationID(ctx, g.JID)
	if err := b.EnsureConversation(ctx, messaging.Conversation{ID: convID, Type: messaging.Group, Name: g.Name}, messaging.RankChat); err != nil {
		return err
	}
	ps := make([]messaging.Participant, 0, len(g.Participants))
	for _, p := range g.Participants {
		j := p.JID
		if !p.PhoneNumber.IsEmpty() {
			j = p.PhoneNumber
		}
		ps = append(ps, messaging.Participant{PersonID: c.personID(ctx, j), Name: p.DisplayName, IsAdmin: p.IsAdmin || p.IsSuperAdmin})
	}
	return b.SetParticipants(ctx, convID, ps)
}
