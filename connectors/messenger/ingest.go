package messenger

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// --- IDs ---
//
// Messenger keys a one-to-one thread by the other person's Facebook ID and a
// group by its thread ID, and an encrypted chat by the same number (its
// WhatsApp-protocol JID is <number>@msgr or <number>@g.us). So one numeric
// key identifies a conversation however it is transported, and a direct
// conversation's ID equals the other person's ID, as the shared store
// expects.

func convID(key int64) string    { return ID + ":" + strconv.FormatInt(key, 10) }
func personID(fbid int64) string { return ID + ":" + strconv.FormatInt(fbid, 10) }

// parseKey returns the numeric key of a conversation or person ID.
func parseKey(id string) (int64, error) {
	rest, ok := strings.CutPrefix(id, ID+":")
	if !ok {
		return 0, fmt.Errorf("%q is not a Messenger ID", id)
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a Messenger ID", id)
	}
	return n, nil
}

func convType(tt table.ThreadType) messaging.ConversationType {
	switch {
	case tt.IsOneToOne():
		return messaging.Direct
	case tt == table.DISCOVERABLE_PUBLIC_BROADCAST_CHAT || tt == table.DISCOVERABLE_PUBLIC_BROADCAST_CHAT_UNJOINED ||
		tt == table.COMMUNITY_BROADCAST_JOINED_THREAD:
		return messaging.Channel
	}
	return messaging.Group
}

// e2eeJID is the encrypted-chat address of a conversation.
func e2eeJID(key int64, t threadInfo) waTypes.JID {
	if table.ThreadType(t.Type) == table.ENCRYPTED_OVER_WA_GROUP {
		return waTypes.NewJID(strconv.FormatInt(key, 10), waTypes.GroupServer)
	}
	return waTypes.NewJID(strconv.FormatInt(key, 10), waTypes.MessengerServer)
}

func archivedFolder(f string) bool {
	return f == "archived" || f == "e2ee_cutover_archived"
}

// skipFolder lists folders whose threads are not indexed.
func skipFolder(f string) bool { return f == "spam" || f == "hidden" || f == "blocked" }

// --- Lightspeed tables (the unencrypted Messenger sync protocol) ---

// tableResult is what ingesting a table found, for backfill callers.
type tableResult struct {
	ranges map[int64]*table.LSInsertNewMessageRange // by (mapped) thread key
	added  map[string]int                           // new messages by conversation
	// members are the conversations whose member lists changed.
	members map[string]bool
}

// ingestTable indexes everything Middlebird keeps from a sync table: contacts,
// threads, membership, messages, edits and deletions, in one batch. live
// marks a table pushed by the server (new activity) rather than one fetched
// on request. Group member lists are written after the batch, since naming
// a group reads them back.
func (c *Connector) ingestTable(ctx context.Context, tbl *table.LSTable, live bool) (tableResult, error) {
	var res tableResult
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		var err error
		res, err = c.writeTable(ctx, b, tbl, live)
		return err
	})
	if err != nil {
		return tableResult{}, err
	}
	for conv := range res.members {
		if err := c.syncMembers(ctx, conv); err != nil {
			return res, err
		}
	}
	return res, nil
}

// writeTable writes a sync table to b (see ingestTable).
func (c *Connector) writeTable(ctx context.Context, b *messaging.Batch, tbl *table.LSTable, live bool) (tableResult, error) {
	res := tableResult{ranges: map[int64]*table.LSInsertNewMessageRange{}, added: map[string]int{}, members: map[string]bool{}}
	// The types of the threads in this table, for their messages: reads do
	// not see the batch.
	types := map[string]messaging.ConversationType{}
	for _, ct := range tbl.LSDeleteThenInsertContact {
		if err := b.SetPersonName(ctx, personID(ct.GetFBID()), ct.GetName(), messaging.RankContact); err != nil {
			return res, err
		}
	}
	for _, ct := range tbl.LSVerifyContactRowExists {
		if err := b.SetPersonName(ctx, personID(ct.GetFBID()), ct.GetName(), messaging.RankContact); err != nil {
			return res, err
		}
	}
	for _, m := range tbl.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID {
		if err := c.st.setHybrid(ctx, m.ThreadKey, m.ThreadJID); err != nil {
			return res, err
		}
	}
	for _, m := range tbl.LSCreateOpenToE2EEThreadLink {
		if err := c.st.setHybrid(ctx, m.OpenThreadID, m.ArmadilloThreadID); err != nil {
			return res, err
		}
	}
	for _, m := range tbl.LSVerifyHybridThreadExists {
		if err := c.st.setHybrid(ctx, m.ThreadKey, m.ThreadJID); err != nil {
			return res, err
		}
		if err := c.st.markE2EE(ctx, convID(m.ThreadJID), int64(m.ThreadType)); err != nil {
			return res, err
		}
	}

	skipped := map[int64]bool{}
	for _, t := range tbl.LSDeleteThenInsertThread {
		if t.ThreadType == table.FOLDER || skipFolder(t.FolderName) {
			skipped[t.ThreadKey] = true
			continue
		}
		key := c.st.mapKey(ctx, t.ThreadKey)
		// The thread an encrypted chat was before only fills gaps: its
		// folder and unread count are the old thread's, not the chat's.
		typ, err := c.upsertThread(ctx, b, key, t.ThreadType, t.ThreadName, t.FolderName, t.LastActivityTimestampMs, int(t.UnreadMessageCount), key == t.ThreadKey)
		if err != nil {
			return res, err
		}
		types[convID(key)] = typ
	}
	for _, t := range tbl.LSUpdateOrInsertThread {
		if t.ThreadType == table.FOLDER || skipFolder(t.FolderName) {
			skipped[t.ThreadKey] = true
			continue
		}
		key := c.st.mapKey(ctx, t.ThreadKey)
		typ, err := c.upsertThread(ctx, b, key, t.ThreadType, t.ThreadName, t.FolderName, t.LastActivityTimestampMs, 0, false)
		if err != nil {
			return res, err
		}
		types[convID(key)] = typ
	}
	for _, t := range tbl.LSSyncUpdateThreadName {
		if err := b.SetConversationName(ctx, convID(c.st.mapKey(ctx, t.ThreadKey)), t.ThreadName, messaging.RankChat); err != nil {
			return res, err
		}
	}

	for _, p := range tbl.LSAddParticipantIdToGroupThread {
		conv := convID(c.st.mapKey(ctx, p.ThreadKey))
		if err := c.st.addMember(ctx, conv, personID(p.ContactId), p.IsAdmin || p.IsSuperAdmin); err != nil {
			return res, err
		}
		res.members[conv] = true
	}
	for _, p := range tbl.LSRemoveParticipantFromThread {
		conv := convID(c.st.mapKey(ctx, p.ThreadKey))
		if err := c.st.removeMember(ctx, conv, personID(p.ParticipantId)); err != nil {
			return res, err
		}
		res.members[conv] = true
	}

	upserts, inserts := tbl.WrapMessages()
	for key, u := range upserts {
		if skipped[key] {
			continue
		}
		mapped := c.st.mapKey(ctx, key)
		if u.Range != nil {
			res.ranges[mapped] = u.Range
		}
		for _, w := range u.Messages {
			ok, err := c.ingestLS(ctx, b, w, false, types)
			if err != nil {
				return res, err
			}
			if ok {
				res.added[convID(mapped)]++
			}
		}
	}
	for _, w := range inserts {
		if skipped[w.ThreadKey] {
			continue
		}
		ok, err := c.ingestLS(ctx, b, w, live, types)
		if err != nil {
			return res, err
		}
		if ok {
			res.added[convID(c.st.mapKey(ctx, w.ThreadKey))]++
		}
	}

	for _, e := range tbl.LSEditMessage {
		conv, ok, err := c.st.ConversationOf(ctx, e.MessageID)
		if err != nil {
			return res, err
		}
		if ok {
			if err := messaging.IgnoreNotFound(b.EditMessage(ctx, messaging.MessageID(conv, e.MessageID), e.Text)); err != nil {
				return res, err
			}
		}
	}
	for _, d := range tbl.LSDeleteMessage {
		if err := messaging.IgnoreNotFound(b.DeleteMessage(ctx, messaging.MessageID(convID(c.st.mapKey(ctx, d.ThreadKey)), d.MessageId))); err != nil {
			return res, err
		}
	}
	for _, d := range tbl.LSDeleteThenInsertMessage {
		if d.IsUnsent {
			if err := messaging.IgnoreNotFound(b.DeleteMessage(ctx, messaging.MessageID(convID(c.st.mapKey(ctx, d.ThreadKey)), d.MessageId))); err != nil {
				return res, err
			}
		}
	}
	for _, r := range tbl.LSUpsertReaction {
		if err := c.react(ctx, b, r.ThreadKey, r.MessageId, r.ActorId, r.Reaction); err != nil {
			return res, err
		}
	}
	for _, r := range tbl.LSDeleteReaction {
		if err := c.react(ctx, b, r.ThreadKey, r.MessageId, r.ActorId, ""); err != nil {
			return res, err
		}
	}
	for _, r := range tbl.LSMarkThreadReadV2 {
		// The user read the chat on another device.
		if err := b.SetUnread(ctx, convID(c.st.mapKey(ctx, r.ThreadKey)), 0); err != nil {
			return res, err
		}
	}
	return res, nil
}

// upsertThread stores a thread and returns its conversation type.
func (c *Connector) upsertThread(ctx context.Context, b *messaging.Batch, key int64, tt table.ThreadType, name, folder string, lastActivity int64, unread int, full bool) (messaging.ConversationType, error) {
	conv := convID(key)
	t := threadInfo{Type: int64(tt), E2EE: tt.IsWhatsApp()}
	if !t.E2EE {
		// A thread moved to encryption keeps being reported under its old
		// type by some tables; never downgrade.
		if prev, ok, err := c.st.thread(ctx, conv); err == nil && ok && prev.E2EE {
			t = prev
		}
	}
	if err := c.st.setThread(ctx, conv, t); err != nil {
		return "", err
	}
	typ := convType(tt)
	if tt == table.UNKNOWN_THREAD_TYPE {
		typ = messaging.Direct
	}
	v := messaging.Conversation{ID: conv, Type: typ, Archived: archivedFolder(folder), UnreadCount: unread, LastMessageAt: sqlindex.FromMS(max(lastActivity, 0))}
	if typ != messaging.Direct {
		v.Name = name
	}
	if full {
		return typ, b.UpsertConversation(ctx, v, messaging.RankChat)
	}
	return typ, b.EnsureConversation(ctx, v, messaging.RankChat)
}

// syncMembers writes a group's member list from state to the store and,
// for a group without a name, names it after its members as Messenger does.
func (c *Connector) syncMembers(ctx context.Context, conv string) error {
	ms, err := c.st.members(ctx, conv)
	if err != nil {
		return err
	}
	ps := make([]messaging.Participant, 0, len(ms))
	for _, m := range ms {
		ps = append(ps, messaging.Participant{PersonID: m.PersonID, IsAdmin: m.Admin})
	}
	if err := c.msgs.SetParticipants(ctx, conv, ps); err != nil {
		return err
	}
	v, err := c.msgs.GetConversation(ctx, conv)
	if err != nil || v.Type == messaging.Direct || v.Name != "" {
		return nil //nolint:nilerr // naming is best effort
	}
	named, err := c.msgs.Participants(ctx, conv)
	if err != nil {
		return nil //nolint:nilerr // naming is best effort
	}
	self := personID(c.selfID())
	var names []string
	for _, p := range named {
		if p.PersonID != self && p.Name != "" {
			names = append(names, strings.Fields(p.Name)[0])
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	if len(names) > 4 {
		names = append(names[:4], fmt.Sprintf("%d others", len(names)-4))
	}
	return c.msgs.SetConversationName(ctx, conv, strings.Join(names, ", "), messaging.RankAddress)
}

// lsMessage converts a Lightspeed message. ok is false for admin messages
// (joins, renames, calls) and empty messages, which are not indexed.
func (c *Connector) lsMessage(ctx context.Context, w *table.WrappedMessage) (messaging.Message, bool) {
	if w.IsAdminMessage {
		return messaging.Message{}, false
	}
	conv := convID(c.st.mapKey(ctx, w.ThreadKey))
	m := messaging.Message{
		ID:             messaging.MessageID(conv, w.MessageId),
		ConversationID: conv,
		SenderID:       personID(w.SenderId),
		FromMe:         w.SenderId == c.selfID(),
		Timestamp:      sqlindex.FromMS(max(w.TimestampMs, 0)),
		Kind:           messaging.KindText,
		Text:           w.Text,
		Deleted:        w.IsUnsent,
	}
	if w.ReplySourceId != "" {
		m.ReplyToID = messaging.MessageID(conv, w.ReplySourceId)
	}
	switch {
	case len(w.BlobAttachments) > 0:
		a := w.BlobAttachments[0]
		m.Kind = attachmentKind(a.AttachmentType, a.Filename)
		m.Media = &messaging.Media{MIMEType: a.AttachmentMimeType, FileName: a.Filename, SizeBytes: a.Filesize, DurationSeconds: int(a.PlayableDurationMs / 1000)}
	case len(w.Attachments) > 0:
		a := w.Attachments[0]
		m.Kind = attachmentKind(a.AttachmentType, a.Filename)
		m.Media = &messaging.Media{MIMEType: a.AttachmentMimeType, FileName: a.Filename, SizeBytes: a.Filesize, DurationSeconds: int(a.PlayableDurationMs / 1000)}
		if m.Text == "" {
			m.Text = messaging.JoinNonEmpty(" — ", a.TitleText, a.SubtitleText)
		}
	case len(w.Stickers) > 0 || w.StickerId != 0:
		m.Kind = messaging.KindSticker
	case len(w.XMAAttachments) > 0:
		// Shared links, posts, locations and similar previews.
		x := w.XMAAttachments[0]
		if m.Text == "" {
			m.Kind = messaging.KindOther
			m.Text = messaging.JoinNonEmpty(" — ", x.TitleText, x.SubtitleText)
		}
	}
	if m.Kind == messaging.KindText && m.Text == "" && !m.Deleted {
		return m, false
	}
	return m, true
}

func attachmentKind(t table.AttachmentType, fileName string) messaging.Kind {
	switch t {
	case table.AttachmentTypeImage, table.AttachmentTypeAnimatedImage, table.AttachmentTypeEphemeralImage:
		return messaging.KindImage
	case table.AttachmentTypeVideo, table.AttachmentTypeEphemeralVideo:
		return messaging.KindVideo
	case table.AttachmentTypeAudio, table.AttachmentTypeSoundBite:
		if strings.HasPrefix(fileName, "audioclip") {
			return messaging.KindVoice
		}
		return messaging.KindAudio
	case table.AttachmentTypeSticker, table.AttachmentTypeSelfieSticker, table.AttachmentTypeThirdPartySticker:
		return messaging.KindSticker
	case table.AttachmentTypeFile:
		return messaging.KindDocument
	}
	return messaging.KindOther
}

// ingestLS stores a Lightspeed message; types has the conversation types
// of threads written in the same batch.
func (c *Connector) ingestLS(ctx context.Context, b *messaging.Batch, w *table.WrappedMessage, live bool, types map[string]messaging.ConversationType) (bool, error) {
	m, ok := c.lsMessage(ctx, w)
	if !ok {
		return false, nil
	}
	if err := c.st.IndexMessageKeep(ctx, w.MessageId, m.ConversationID); err != nil {
		return false, err
	}
	typ, known := types[m.ConversationID]
	if !known {
		typ = messaging.Direct
		if v, err := c.msgs.GetConversation(ctx, m.ConversationID); err == nil {
			typ = v.Type
		}
	}
	return c.put(ctx, b, m, typ, live)
}

// react sets (or with an empty emoji takes back) actor's reaction to a
// message of an open chat.
func (c *Connector) react(ctx context.Context, b *messaging.Batch, thread int64, msgID string, actor int64, emoji string) error {
	r := messaging.Reaction{SenderID: personID(actor), FromMe: actor != 0 && actor == c.selfID(), Emoji: emoji}
	return messaging.IgnoreNotFound(b.React(ctx, messaging.MessageID(convID(c.st.mapKey(ctx, thread)), msgID), r))
}

// put stores a message of a conversation of type typ and keeps the unread
// count in step for live ones.
func (c *Connector) put(ctx context.Context, b *messaging.Batch, m messaging.Message, typ messaging.ConversationType, live bool) (bool, error) {
	changed, err := b.PutMessage(ctx, m, typ)
	if err == nil && live && c.selfID() != 0 {
		err = b.RecordArrival(ctx, m.ID, personID(c.selfID()))
	}
	if err != nil || !changed {
		return false, err
	}
	if live {
		err = b.Arrived(ctx, m.ConversationID, m.FromMe)
	}
	return true, err
}

// --- encrypted chats (WhatsApp protocol, via whatsmeow) ---

// fbAction is what an encrypted-chat event does to the index.
type fbAction int

const (
	fbIgnore fbAction = iota
	fbNew
	fbEdit
	fbDelete
	fbReact
)

// fbConversation returns the conversation of an encrypted chat.
func fbConversation(chat waTypes.JID) (string, int64, messaging.ConversationType, bool) {
	key, err := strconv.ParseInt(chat.User, 10, 64)
	if err != nil || key <= 0 {
		return "", 0, "", false
	}
	switch chat.Server {
	case waTypes.GroupServer:
		return convID(key), int64(table.ENCRYPTED_OVER_WA_GROUP), messaging.Group, true
	case waTypes.MessengerServer, waTypes.DefaultUserServer:
		return convID(key), int64(table.ENCRYPTED_OVER_WA_ONE_TO_ONE), messaging.Direct, true
	}
	return "", 0, "", false
}

// fbMessage converts an encrypted-chat message. For edits, deletions and
// reactions it returns the target message ID (and the new text, or the
// emoji, in m.Text).
func (c *Connector) fbMessage(evt *events.FBMessage) (m messaging.Message, action fbAction, target string) {
	conv, _, _, ok := fbConversation(evt.Info.Chat)
	if !ok {
		return m, fbIgnore, ""
	}
	sender, _ := strconv.ParseInt(evt.Info.Sender.User, 10, 64)
	m = messaging.Message{
		ID:             messaging.MessageID(conv, evt.Info.ID),
		ConversationID: conv,
		SenderID:       personID(sender),
		FromMe:         evt.Info.IsFromMe || (sender != 0 && sender == c.selfID()),
		Timestamp:      evt.Info.Timestamp.UTC(),
		Kind:           messaging.KindText,
	}
	if q := evt.FBApplication.GetMetadata().GetQuotedMessage(); q.GetStanzaID() != "" {
		m.ReplyToID = messaging.MessageID(conv, q.GetStanzaID())
	}
	switch msg := evt.Message.(type) {
	case *waConsumerApplication.ConsumerApplication:
		p := msg.GetPayload()
		if rv := p.GetApplicationData().GetRevoke(); rv != nil {
			return m, fbDelete, messaging.MessageID(conv, rv.GetKey().GetID())
		}
		content := p.GetContent()
		if content == nil {
			return m, fbIgnore, ""
		}
		if e := content.GetEditMessage(); e != nil {
			m.Text = e.GetMessage().GetText()
			return m, fbEdit, messaging.MessageID(conv, e.GetKey().GetID())
		}
		if r := content.GetReactionMessage(); r != nil {
			m.Text = r.GetText()
			return m, fbReact, messaging.MessageID(conv, r.GetKey().GetID())
		}
		consumerContent(content, &m)
	case *waArmadilloApplication.Armadillo:
		content := msg.GetPayload().GetContent()
		switch {
		case content.GetExtendedContentMessage() != nil:
			x := content.GetExtendedContentMessage()
			m.Kind, m.Text = messaging.KindOther, messaging.JoinNonEmpty(" — ", x.GetTitleText(), x.GetSubtitleText())
		case content.GetRavenMessage() != nil || content.GetRavenMessageMsgr() != nil:
			m.Kind = messaging.KindImage // view-once media
		case content.GetImageGalleryMessage() != nil:
			m.Kind = messaging.KindImage
		default:
			return m, fbIgnore, ""
		}
	default:
		return m, fbIgnore, ""
	}
	if m.Kind == messaging.KindText && m.Text == "" {
		return m, fbIgnore, ""
	}
	return m, fbNew, ""
}

func consumerContent(content *waConsumerApplication.ConsumerApplication_Content, m *messaging.Message) {
	media := func(t *waMediaTransport.WAMediaTransport, fileName string, seconds uint32) {
		m.Media = &messaging.Media{FileName: fileName, DurationSeconds: int(seconds)}
		if a := t.GetAncillary(); a != nil {
			m.Media.MIMEType, m.Media.SizeBytes = a.GetMimetype(), int64(a.GetFileLength()) // #nosec G115 -- file sizes fit int64
		}
	}
	switch {
	case content.GetMessageText() != nil:
		m.Text = content.GetMessageText().GetText()
	case content.GetExtendedTextMessage() != nil:
		m.Text = content.GetExtendedTextMessage().GetText().GetText()
	case content.GetImageMessage() != nil:
		im := content.GetImageMessage()
		m.Kind, m.Text = messaging.KindImage, im.GetCaption().GetText()
		if t, err := im.Decode(); err == nil {
			media(t.GetIntegral().GetTransport(), "", 0)
		}
	case content.GetStickerMessage() != nil:
		m.Kind = messaging.KindSticker
	case content.GetVideoMessage() != nil:
		v := content.GetVideoMessage()
		m.Kind, m.Text = messaging.KindVideo, v.GetCaption().GetText()
		if t, err := v.Decode(); err == nil {
			media(t.GetIntegral().GetTransport(), "", t.GetAncillary().GetSeconds())
		}
	case content.GetAudioMessage() != nil:
		a := content.GetAudioMessage()
		m.Kind = messaging.KindAudio
		if a.GetPTT() {
			m.Kind = messaging.KindVoice
		}
		if t, err := a.Decode(); err == nil {
			media(t.GetIntegral().GetTransport(), "", t.GetAncillary().GetSeconds())
		}
	case content.GetDocumentMessage() != nil:
		d := content.GetDocumentMessage()
		m.Kind = messaging.KindDocument
		if t, err := d.Decode(); err == nil {
			media(t.GetIntegral().GetTransport(), d.GetFileName(), 0)
		} else {
			m.Media = &messaging.Media{FileName: d.GetFileName()}
		}
	case content.GetViewOnceMessage() != nil:
		m.Kind = messaging.KindImage
	case content.GetLocationMessage() != nil:
		l := content.GetLocationMessage()
		m.Kind = messaging.KindLocation
		m.Text = messaging.JoinNonEmpty("\n", l.GetLocation().GetName(), l.GetAddress(),
			fmt.Sprintf("%.6f,%.6f", l.GetLocation().GetDegreesLatitude(), l.GetLocation().GetDegreesLongitude()))
	case content.GetLiveLocationMessage() != nil:
		l := content.GetLiveLocationMessage().GetLocation()
		m.Kind, m.Text = messaging.KindLocation, fmt.Sprintf("Live location %.6f,%.6f", l.GetDegreesLatitude(), l.GetDegreesLongitude())
	case content.GetContactMessage() != nil || content.GetContactsArrayMessage() != nil:
		m.Kind = messaging.KindContact
	case content.GetPollCreationMessage() != nil:
		m.Kind, m.Text = messaging.KindPoll, content.GetPollCreationMessage().GetName()
	default:
		m.Kind = messaging.KindOther
	}
}

// ingestFB indexes a live encrypted-chat event in one batch.
func (c *Connector) ingestFB(ctx context.Context, evt *events.FBMessage) (bool, error) {
	var added bool
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		var err error
		added, err = c.writeFB(ctx, b, evt, true)
		return err
	})
	return added && err == nil, err
}

// writeFB writes an encrypted-chat event (live, or decrypted history) to b.
func (c *Connector) writeFB(ctx context.Context, b *messaging.Batch, evt *events.FBMessage, live bool) (bool, error) {
	conv, threadType, typ, ok := fbConversation(evt.Info.Chat)
	if !ok {
		return false, nil
	}
	if err := c.st.markE2EE(ctx, conv, threadType); err != nil {
		return false, err
	}
	m, action, target := c.fbMessage(evt)
	switch action {
	case fbEdit:
		return false, messaging.IgnoreNotFound(b.EditMessage(ctx, target, m.Text))
	case fbDelete:
		return false, messaging.IgnoreNotFound(b.DeleteMessage(ctx, target))
	case fbReact:
		return false, messaging.IgnoreNotFound(b.React(ctx, target, messaging.Reaction{SenderID: m.SenderID, FromMe: m.FromMe, Emoji: m.Text}))
	case fbNew:
		if err := b.EnsureConversation(ctx, messaging.Conversation{ID: conv, Type: typ}, messaging.RankAddress); err != nil {
			return false, err
		}
		if live && typ == messaging.Group {
			c.maybeFetchGroupInfo(evt.Info.Chat)
		}
		return c.put(ctx, b, m, typ, live)
	}
	return false, nil
}
