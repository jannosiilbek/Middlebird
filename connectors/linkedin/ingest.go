package linkedin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// --- IDs ---
//
// LinkedIn identifies everything by URN. Conversation and message URNs are
// tuples of the mailbox owner and a thread or message key, e.g.
//
//	urn:li:msg_conversation:(urn:li:fsd_profile:ACoAAB…,2-ZjQ5…==)
//	urn:li:msg_message:(urn:li:fsd_profile:ACoAAB…,2-MTcy…==)
//
// Middlebird IDs keep only the key, with "/" (which base64 keys may contain)
// replaced by "_", so IDs stay short and "/" keeps separating message IDs:
//
//	linkedin:2-ZjQ5…==                 conversation
//	linkedin:2-ZjQ5…==/2-MTcy…==       message in it
//	linkedin:ACoAAB…                   person (LinkedIn profile ID)
//
// The full URNs are kept in linkedin.db, since sending needs them.

// urnKey returns the last element of a URN's tuple ID, or the whole ID.
func urnKey(u linkedingo.URN) string {
	id := u.ID()
	if strings.HasPrefix(id, "(") && strings.HasSuffix(id, ")") {
		parts := strings.Split(id[1:len(id)-1], ",")
		id = parts[len(parts)-1]
	}
	return strings.ReplaceAll(id, "/", "_")
}

func convID(u linkedingo.URN) string { return ID + ":" + urnKey(u) }

func messageID(conv string, u linkedingo.URN) string {
	return messaging.MessageID(conv, urnKey(u))
}

// personID returns the Middlebird ID of a participant: its profile (or company) ID.
func personID(u linkedingo.URN) string {
	if u.IsEmpty() {
		return ""
	}
	return ID + ":" + u.ID()
}

func participantName(p linkedingo.MessagingParticipant) string {
	switch {
	case p.ParticipantType.Member != nil:
		m := p.ParticipantType.Member
		return strings.TrimSpace(m.FirstName.Text + " " + m.LastName.Text)
	case p.ParticipantType.Organization != nil:
		return p.ParticipantType.Organization.Name.Text
	}
	return ""
}

// conversationURN finds a message's conversation, which LinkedIn reports in
// different fields depending on the endpoint.
func conversationURN(m linkedingo.Message) linkedingo.URN {
	for _, u := range []linkedingo.URN{m.Conversation.EntityURN, m.ConversationURN, m.BackendConversationURN} {
		if !u.IsEmpty() {
			return u
		}
	}
	return linkedingo.URN{}
}

// --- conversion ---

// toMessage converts a LinkedIn message; post is the stored feed post it
// shares, if any (see fetchPosts). ok is false for messages Middlebird does not
// index (system notices such as "X joined the conversation").
func (c *Connector) toMessage(conv string, m linkedingo.Message, post sharedPost) (messaging.Message, bool) {
	if m.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatSystem || m.EntityURN.IsEmpty() {
		return messaging.Message{}, false
	}
	sender := personID(m.Sender.EntityURN)
	out := messaging.Message{
		ID:             messageID(conv, m.EntityURN),
		ConversationID: conv,
		SenderID:       sender,
		SenderName:     participantName(m.Sender),
		FromMe:         sender != "" && sender == c.selfID(),
		Timestamp:      m.DeliveredAt.UTC(),
		Kind:           messaging.KindText,
		Text:           m.Body.Text,
		Edited:         m.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatEdited,
	}
	if m.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatRecalled {
		out.Deleted, out.Text = true, ""
		return out, true
	}
	for _, rc := range m.RenderContent {
		switch {
		case rc.RepliedMessageContent != nil:
			if u := rc.RepliedMessageContent.OriginalMessage.EntityURN; !u.IsEmpty() {
				out.ReplyToID = messageID(conv, u)
			}
		case rc.VectorImage != nil:
			out.Kind, out.Media = messaging.KindImage, &messaging.Media{MIMEType: "image/jpeg"}
		case rc.Video != nil:
			media := &messaging.Media{DurationSeconds: int(rc.Video.Duration.Seconds())}
			if len(rc.Video.ProgressiveStreams) > 0 {
				media.MIMEType = rc.Video.ProgressiveStreams[0].MediaType
				media.SizeBytes = int64(rc.Video.ProgressiveStreams[0].Size)
			}
			out.Kind, out.Media = messaging.KindVideo, media
		case rc.Audio != nil:
			out.Kind = messaging.KindVoice
			out.Media = &messaging.Media{MIMEType: "audio/mp4", DurationSeconds: int(rc.Audio.Duration.Seconds())}
		case rc.File != nil:
			out.Kind = messaging.KindDocument
			out.Media = &messaging.Media{MIMEType: rc.File.MediaType, FileName: rc.File.Name, SizeBytes: int64(rc.File.ByteSize)}
		case rc.ExternalMedia != nil:
			// GIFs from LinkedIn's GIF picker.
			out.Kind, out.Media = messaging.KindImage, &messaging.Media{MIMEType: "image/gif", FileName: rc.ExternalMedia.Title}
		case rc.ForwardedMessage != nil:
			if out.Text == "" {
				out.Text = rc.ForwardedMessage.ForwardedBody.Text
			}
		case rc.HostURNData != nil:
			// A shared post, profile or job; the body holds any comment.
			if out.Kind == messaging.KindText {
				out.Kind = messaging.KindOther
			}
			if rc.HostURNData.Type == hostFeedUpdate {
				out.Text = messaging.JoinNonEmpty("\n", out.Text, messaging.JoinNonEmpty(" — ", post.Author, post.Text), postURL(rc.HostURNData.HostURN))
			}
		}
	}
	return out, true
}

// --- shared posts ---

// hostFeedUpdate is the HostURNData type of a feed post shared in a message.
const hostFeedUpdate = "FEED_UPDATE"

// feedUpdate returns the URN of the feed post a message shares, if any.
func feedUpdate(m linkedingo.Message) (linkedingo.URN, bool) {
	for _, rc := range m.RenderContent {
		if h := rc.HostURNData; h != nil && h.Type == hostFeedUpdate && !h.HostURN.IsEmpty() {
			return h.HostURN, true
		}
	}
	return linkedingo.URN{}, false
}

// postURL returns the web link of a shared feed post, whose URN names the
// post's activity first:
//
//	urn:li:fsd_update:(urn:li:activity:7123…,MESSAGING_RESHARE,EMPTY,DEFAULT,false)
func postURL(u linkedingo.URN) string {
	id, _, _ := strings.Cut(strings.TrimPrefix(u.ID(), "("), ",")
	if !strings.HasPrefix(id, "urn:li:") {
		return ""
	}
	return "https://www.linkedin.com/feed/update/" + id + "/"
}

// fetchPosts fetches the feed posts shared in lms that are not stored yet
// and stores them, so their messages show the post's author and text, not
// only its link. It calls LinkedIn, so it runs before the index batch that
// writes lms. A post that cannot be fetched now is tried again the next
// time its message is synced.
func (c *Connector) fetchPosts(ctx context.Context, lms []linkedingo.Message) {
	cli := c.client()
	if cli == nil {
		return
	}
	for _, lm := range lms {
		u, ok := feedUpdate(lm)
		if !ok {
			continue
		}
		if _, ok, err := c.st.post(ctx, u.String()); ok || err != nil {
			continue
		}
		d, err := cli.GetFeedDashUpdates(ctx, u)
		if err != nil {
			c.log.Warn("linkedin: fetching a shared post failed", "post", u.String(), "err", err)
			continue
		}
		if p := postOf(d); p != (sharedPost{}) {
			if err := c.st.setPost(ctx, u.String(), p); err != nil {
				c.log.Warn("linkedin: storing a shared post failed", "post", u.String(), "err", err)
			}
		}
	}
}

// postOf reads a post's author and text from LinkedIn's feed update.
func postOf(d *linkedingo.IncludedData) sharedPost {
	var p sharedPost
	if d.Actor != nil && d.Actor.Name != nil {
		p.Author = strings.TrimSpace(d.Actor.Name.Text)
	}
	if d.Commentary != nil {
		// The text is a plain string or a TextViewModel object.
		switch t := d.Commentary.Text.(type) {
		case string:
			p.Text = t
		case map[string]any:
			p.Text, _ = t["text"].(string)
		}
		p.Text = strings.TrimSpace(p.Text)
	}
	return p
}

// conversationInfo turns a LinkedIn conversation into Middlebird's model: type,
// name (with its rank) and participants.
func (c *Connector) conversationInfo(conv linkedingo.Conversation) (messaging.Conversation, int, []messaging.Participant) {
	id := convID(conv.EntityURN)
	out := messaging.Conversation{
		ID:            id,
		Network:       ID,
		Type:          messaging.Direct,
		Archived:      slices.Contains(conv.Categories, "ARCHIVE"),
		LastMessageAt: conv.LastActivityAt.UTC(),
	}
	if conv.GroupChat {
		out.Type = messaging.Group
	}
	var ps []messaging.Participant
	var others []string
	for _, p := range conv.ConversationParticipants {
		pid, name := personID(p.EntityURN), participantName(p)
		if pid == "" {
			continue
		}
		ps = append(ps, messaging.Participant{PersonID: pid, Name: name})
		if pid != c.selfID() && name != "" {
			others = append(others, name)
		}
	}
	rank := messaging.RankChat
	switch {
	case conv.Title != "":
		out.Name = conv.Title
	case out.Type == messaging.Direct && len(others) > 0:
		out.Name, rank = others[0], messaging.RankPushName
	case len(others) > 0:
		out.Name, rank = strings.Join(others, ", "), messaging.RankAddress
	}
	return out, rank, ps
}

// --- ingestion ---

// ingestConversations stores conversations (see writeConversation) in one
// batch, then the unread counts of the unread ones, which are counted from
// the messages just stored, in a second. It returns the IDs of the
// conversations stored, in order.
func (c *Connector) ingestConversations(ctx context.Context, lcs []linkedingo.Conversation) ([]string, error) {
	var lms []linkedingo.Message
	for _, lc := range lcs {
		lms = append(lms, lc.Messages.Elements...)
	}
	c.fetchPosts(ctx, lms)
	var ids []string
	var unread []unreadConv
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		ids, unread = nil, nil
		for _, lc := range lcs {
			conv, ok, err := c.writeConversation(ctx, b, lc)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			ids = append(ids, conv.ID)
			if lc.Read {
				if err := setReadState(ctx, b, conv.ID, 0, conv.Archived); err != nil {
					return err
				}
			} else {
				unread = append(unread, unreadConv{conv: conv, since: lc.LastReadAt.Time})
			}
		}
		return nil
	})
	if err != nil || len(unread) == 0 {
		return ids, err
	}
	// LinkedIn reports only read/unread and the last read time, so the count
	// is the indexed messages from others since then (at least 1).
	for i, u := range unread {
		msgs, _, err := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: u.conv.ID, After: u.since, Limit: 200})
		if err != nil {
			return ids, err
		}
		for _, m := range msgs {
			if !m.FromMe && !m.Deleted {
				unread[i].n++
			}
		}
		unread[i].n = max(unread[i].n, 1)
	}
	return ids, c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, u := range unread {
			if err := setReadState(ctx, b, u.conv.ID, u.n, u.conv.Archived); err != nil {
				return err
			}
		}
		return nil
	})
}

// unreadConv is an unread conversation whose count is still to be set.
type unreadConv struct {
	conv  messaging.Conversation
	since time.Time
	n     int
}

func setReadState(ctx context.Context, b *messaging.Batch, id string, unread int, archived bool) error {
	if err := b.SetUnread(ctx, id, unread); err != nil {
		return err
	}
	return b.SetArchived(ctx, id, archived)
}

// writeConversation writes a conversation, its participants and the
// messages LinkedIn included with it, but not its read state. ok is false
// for conversations Middlebird skips (spam, or ones the user has left).
func (c *Connector) writeConversation(ctx context.Context, b *messaging.Batch, lc linkedingo.Conversation) (conv messaging.Conversation, ok bool, err error) {
	if lc.EntityURN.IsEmpty() || slices.Contains(lc.Categories, "SPAM") {
		return conv, false, nil
	}
	conv, rank, ps := c.conversationInfo(lc)
	if self := c.selfID(); self != "" && len(ps) > 0 && !slices.ContainsFunc(ps, func(p messaging.Participant) bool { return p.PersonID == self }) {
		return conv, false, nil
	}
	if err := c.storeConversation(ctx, b, conv, rank, ps, lc.EntityURN.String()); err != nil {
		return conv, false, err
	}
	for _, m := range lc.Messages.Elements {
		if _, err := c.writeMessage(ctx, b, conv.ID, conv.Type, m); err != nil {
			return conv, false, err
		}
	}
	return conv, true, nil
}

// writeMessages writes messages of conversation conv (of type typ) in one
// batch and returns how many changed the index.
func (c *Connector) writeMessages(ctx context.Context, conv string, typ messaging.ConversationType, lms []linkedingo.Message) (int, error) {
	return c.storeMessages(ctx, conv, typ, lms, time.Time{})
}

func (c *Connector) storeMessages(ctx context.Context, conv string, typ messaging.ConversationType, lms []linkedingo.Message, since time.Time) (int, error) {
	c.fetchPosts(ctx, lms)
	changed := 0
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		changed = 0
		for _, m := range lms {
			ok, err := c.writeMessage(ctx, b, conv, typ, m)
			if err != nil {
				return err
			}
			if !since.IsZero() && !m.DeliveredAt.Before(since) && m.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatDefault {
				if err := b.RecordArrival(ctx, messageID(conv, m.EntityURN), c.selfID()); err != nil {
					return err
				}
			}
			if ok {
				changed++
			}
		}
		return nil
	})
	return changed, err
}

// writeMessage writes one message and remembers its URN. It reports
// whether the index changed. Shared posts must have been fetched first
// (see fetchPosts).
func (c *Connector) writeMessage(ctx context.Context, b *messaging.Batch, conv string, typ messaging.ConversationType, lm linkedingo.Message) (bool, error) {
	var post sharedPost
	if u, ok := feedUpdate(lm); ok {
		var err error
		if post, _, err = c.st.post(ctx, u.String()); err != nil {
			return false, err
		}
	}
	m, ok := c.toMessage(conv, lm, post)
	if !ok {
		return false, nil
	}
	if err := c.st.setURN(ctx, m.ID, lm.EntityURN.String()); err != nil {
		return false, err
	}
	if m.Deleted {
		// A recall erases a stored message; one never indexed (or already
		// erased) is kept as a tombstone.
		err := b.DeleteMessage(ctx, m.ID)
		if !errors.Is(err, messaging.ErrNotFound) {
			return err == nil, err
		}
	}
	changed, err := b.PutMessage(ctx, m, typ)
	if err != nil || m.Deleted || typ != messaging.Direct || len(lm.ReactionSummaries) == 0 {
		return changed, err
	}
	return changed, c.writeSummaries(ctx, b, m, lm.ReactionSummaries)
}

// writeSummaries sets a one-to-one message's reactions from LinkedIn's
// counts per emoji: the user's own, flagged, and the other person's. In
// groups the counts do not say who reacted, and a message without counts
// may just not carry them, so there only realtime events (see
// onRealtimeReaction) set and take back reactions.
func (c *Connector) writeSummaries(ctx context.Context, b *messaging.Batch, m messaging.Message, sums []linkedingo.ReactionSummary) error {
	var rs []messaging.Reaction
	var other string
	for _, s := range sums {
		count := s.Count
		if s.ViewerReacted {
			rs, count = append(rs, messaging.Reaction{SenderID: c.selfID(), FromMe: true, Emoji: s.Emoji}), count-1
		}
		if count <= 0 {
			continue
		}
		if other == "" {
			ps, err := c.msgs.Participants(ctx, m.ConversationID)
			if err != nil {
				return err
			}
			for _, p := range ps {
				if p.PersonID != c.selfID() {
					other = p.PersonID
				}
			}
			if other == "" {
				continue
			}
		}
		rs = append(rs, messaging.Reaction{SenderID: other, Emoji: s.Emoji})
	}
	return b.SetReactions(ctx, m.ID, rs)
}

// onRealtimeReaction sets or takes back one person's reaction.
func (c *Connector) onRealtimeReaction(ctx context.Context, r linkedingo.RealtimeReactionSummary) {
	id, ok, err := c.st.idOf(ctx, r.Message.EntityURN.String())
	if u := conversationURN(r.Message); !ok && err == nil && !u.IsEmpty() {
		id, ok = messageID(convID(u), r.Message.EntityURN), true
	}
	if err != nil || !ok {
		return // a message never indexed
	}
	actor := personID(r.Actor.EntityURN)
	emoji := r.ReactionSummary.Emoji
	if !r.ReactionAdded {
		emoji = ""
	}
	err = c.msgs.React(ctx, id, messaging.Reaction{SenderID: actor, FromMe: actor != "" && actor == c.selfID(), Emoji: emoji})
	if err := messaging.IgnoreNotFound(err); err != nil {
		c.log.Warn("linkedin: storing a reaction failed", "err", err)
	}
}

// onRealtimeMessage handles a new, edited or recalled message, in one batch.
func (c *Connector) onRealtimeMessage(ctx context.Context, lm linkedingo.Message) {
	u := conversationURN(lm)
	if u.IsEmpty() {
		return
	}
	conv := convID(u)
	typ := messaging.Direct
	if !lm.Conversation.EntityURN.IsEmpty() && lm.Conversation.GroupChat {
		typ = messaging.Group
	}
	if cur, err := c.msgs.GetConversation(ctx, conv); err == nil {
		typ = cur.Type
	}
	_, existedErr := c.msgs.GetMessage(ctx, messageID(conv, lm.EntityURN))
	c.fetchPosts(ctx, []linkedingo.Message{lm})
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		if !lm.Conversation.EntityURN.IsEmpty() {
			if err := c.writeConversationInfo(ctx, b, lm.Conversation); err != nil {
				c.log.Warn("linkedin: storing conversation failed", "err", err)
			}
		} else if err := c.st.setURN(ctx, conv, u.String()); err != nil {
			c.log.Warn("linkedin: storing conversation failed", "err", err)
		}
		changed, err := c.writeMessage(ctx, b, conv, typ, lm)
		if err == nil && lm.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatDefault {
			err = b.RecordArrival(ctx, messageID(conv, lm.EntityURN), c.selfID())
		}
		if err != nil || !changed || existedErr == nil || lm.MessageBodyRenderFormat != linkedingo.MessageBodyRenderFormatDefault {
			return err
		}
		if personID(lm.Sender.EntityURN) == c.selfID() {
			return b.SetUnread(ctx, conv, 0)
		}
		return b.AddUnread(ctx, conv, 1)
	})
	if err != nil {
		c.log.Warn("linkedin: storing message failed", "err", err)
		c.requestCatchUp()
	}
}

// writeConversationInfo writes a conversation's name, type and
// participants only (realtime events carry partial conversations, without
// a reliable read state).
func (c *Connector) writeConversationInfo(ctx context.Context, b *messaging.Batch, lc linkedingo.Conversation) error {
	conv, rank, ps := c.conversationInfo(lc)
	info := messaging.Conversation{ID: conv.ID, Network: ID, Type: conv.Type, Name: conv.Name, LastMessageAt: conv.LastMessageAt}
	return c.storeConversation(ctx, b, info, rank, ps, lc.EntityURN.String())
}

// storeConversation remembers conv's URN and writes conv, named with rank,
// and its participants ps, if any.
func (c *Connector) storeConversation(ctx context.Context, b *messaging.Batch, conv messaging.Conversation, rank int, ps []messaging.Participant, urn string) error {
	if err := c.st.setURN(ctx, conv.ID, urn); err != nil {
		return err
	}
	if err := b.EnsureConversation(ctx, conv, rank); err != nil {
		return err
	}
	if len(ps) > 0 {
		return b.SetParticipants(ctx, conv.ID, ps)
	}
	return nil
}

// onDecoratedEvent dispatches LinkedIn's realtime events. Typing and seen
// receipts are not part of Middlebird's model and are ignored.
func (c *Connector) onDecoratedEvent(ctx context.Context, ev *linkedingo.DecoratedEvent) {
	data := ev.Payload.Data
	switch ev.Topic.NthPrefixPart(2) {
	case linkedingo.RealtimeEventTopicMessages:
		if data.DecoratedMessage != nil {
			c.onRealtimeMessage(ctx, data.DecoratedMessage.Result)
		}
	case linkedingo.RealtimeEventTopicMessageReactionSummaries:
		if data.DecoratedReactionSummary != nil {
			c.onRealtimeReaction(ctx, data.DecoratedReactionSummary.Result)
		}
	case linkedingo.RealtimeEventTopicConversations, linkedingo.RealtimeEventTopicTabBadgeUpdate:
		if data.DecoratedConversation != nil {
			if _, err := c.ingestConversations(ctx, []linkedingo.Conversation{data.DecoratedConversation.Result}); err != nil {
				c.log.Warn("linkedin: storing conversation failed", "err", err)
			}
			return
		}
		c.requestCatchUp()
	}
}
