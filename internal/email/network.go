package email

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Network returns the email network for the inbox tools: its mailboxes'
// status, reading threads and answering them. Connectors register it with
// messaging.Networks in Start.
func Network(c *ToolsConfig, wc *WriteConfig) messaging.Network { return network{c, wc} }

type network struct {
	c  *ToolsConfig
	wc *WriteConfig
}

func (n network) Name() string  { return n.c.Network }
func (n network) Title() string { return n.c.Title }

func (n network) AppURL(id string) string {
	p, err := ParseID(id)
	if err != nil || p.Thread == "" || n.c.Ready() != nil {
		return ""
	}
	a, err := n.c.accountByID(context.Background(), p.AccountID())
	if err != nil {
		return ""
	}
	return n.c.ThreadURL(a, p.Thread)
}

func (n network) AccountIdentity(ctx context.Context, id string) (messaging.AccountStatus, error) {
	if err := n.c.Ready(); err != nil {
		return messaging.AccountStatus{}, err
	}
	a, err := n.c.accountByID(ctx, id)
	if err != nil {
		return messaging.AccountStatus{}, err
	}
	return messaging.AccountStatus{ID: a.ID, Handle: messaging.EmailHandle(n.Name(), a.Address), State: n.c.Status(ctx, a).State}, nil
}

func (n network) ReplyReady(ctx context.Context) bool {
	return n.wc != nil && n.wc.Mailer != nil && n.c.hasConnectedMailbox(ctx)
}

// AttachmentDownloadsReady checks configured mailboxes using local state. It
// does not summarize message history or fetch any mail from the provider.
func (n network) AttachmentDownloadsReady(ctx context.Context) bool {
	return n.c.FetchExtras != nil && n.c.hasConnectedMailbox(ctx)
}

func (c *ToolsConfig) hasConnectedMailbox(ctx context.Context) bool {
	if c.Ready() != nil {
		return false
	}
	accounts, err := c.accounts(ctx)
	if err != nil {
		return false
	}
	for _, a := range accounts {
		if connected(c.Status(ctx, a)) {
			return true
		}
	}
	return false
}

func (n network) attachmentReady(st AccountStatus) bool {
	return n.c.FetchExtras != nil && connected(st)
}

func connected(st AccountStatus) bool {
	return st.State == AccountOK || st.State == AccountSyncing
}

func (n network) Accounts(ctx context.Context) ([]messaging.AccountStatus, error) {
	c := n.c
	if err := c.Ready(); err != nil {
		return nil, err
	}
	as, err := c.accounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]messaging.AccountStatus, 0, len(as))
	for _, a := range as {
		st := c.Status(ctx, a)
		stats, err := c.Store.Stats(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		ids, err := c.Store.Identities(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		window := "all mail"
		if !st.WindowSince.IsZero() {
			window = "mail since " + st.WindowSince.UTC().Format("2006-01-02")
		}
		verb := "Indexing "
		if st.BackfillComplete {
			verb = "Indexed "
		}
		sync := verb + window + "; older mail is found with " + c.name("search_threads") + "."
		acc := messaging.AccountStatus{
			ID: a.ID, Alias: a.Alias, Name: a.Address, Handle: messaging.EmailHandle(c.Network, a.Address),
			State: st.State, Detail: st.Detail, LastSyncedAt: st.LastCheckedAt, Sync: sync, SyncComplete: st.BackfillComplete,
			Index: messaging.NewIndexSummary(stats.Threads, stats.Messages, stats.Oldest, stats.Newest),
		}
		acc.CanDownloadAttachments = n.attachmentReady(st)
		for _, id := range ids { // the default sorts first
			acc.SendAs = append(acc.SendAs, id.Address)
		}
		out = append(out, acc)
	}
	return out, nil
}

// Messages reads a thread, newest message first, with quoted earlier
// messages trimmed unless req.KeepQuoted. A thread outside the index (found
// with server search) is indexed first (see loadThread).
func (n network) Messages(ctx context.Context, req messaging.MessagesRequest) (messaging.MessagesResult, error) {
	c := n.c
	if err := c.Ready(); err != nil {
		return messaging.MessagesResult{}, err
	}
	a, t, msgs, err := c.loadThread(ctx, req.ConversationID)
	if err != nil {
		return messaging.MessagesResult{}, err
	}
	pos, err := sqlindex.DecodeCursor(req.Cursor)
	if err != nil {
		return messaging.MessagesResult{}, connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	start := pos.O
	limit := sqlindex.ClampLimit(req.Limit, 50, 200)
	maxChars := sqlindex.ClampLimit(req.MaxBodyChars, 8000, 200000)
	own, nm := c.Store.own(ctx, a), c.Store.namer(ctx)
	var page []messaging.MessageInfo
	next := ""
	for i := len(msgs) - 1 - start; i >= 0; i-- { // newest first
		m := msgs[i]
		if (!req.Before.IsZero() && !m.Date.Before(req.Before)) || (!req.After.IsZero() && !m.Date.After(req.After)) {
			start++
			continue
		}
		if len(page) == limit {
			next = sqlindex.Cursor{O: start}.Encode()
			break
		}
		start++
		page = append(page, inboxMessage(nm, m, own, !req.KeepQuoted, maxChars))
	}
	conv := c.conversationInfo(t)
	parts := make([]messaging.ParticipantInfo, 0, len(t.Participants))
	for _, p := range t.Participants {
		parts = append(parts, messaging.ParticipantInfo{ID: messaging.EmailHandle(c.Network, p.Email), Name: p.Name})
	}
	head := fmt.Sprintf("%s (%s)", conv.Name, t.ID)
	return messaging.MessagesResult{
		Conversation: conv, Participants: parts, Messages: page, NextCursor: next,
		Summary: head + "\n" + connector.Summary(len(page), "message", next) + messaging.RenderMessages(page),
	}, nil
}

// Reply answers a thread through send_message (inbox_reply): the message
// q.ReplyToMessageID, or else the thread's latest message.
func (n network) Reply(ctx context.Context, q messaging.ReplyRequest) (messaging.ReplyResult, error) {
	c, threadID, replyTo := n.c, q.ConversationID, q.ReplyToMessageID
	if err := c.Ready(); err != nil {
		return messaging.ReplyResult{}, err
	}
	if _, _, err := c.threadRef(ctx, threadID); err != nil {
		return messaging.ReplyResult{}, err
	}
	if replyTo == "" {
		msgs, err := c.Store.ThreadMessages(ctx, threadID)
		if err != nil {
			return messaging.ReplyResult{}, err
		}
		for _, m := range msgs {
			if !m.Deleted && !slices.Contains(m.Labels, LabelDraft) {
				replyTo = m.ID
			}
		}
		if replyTo == "" {
			return messaging.ReplyResult{}, api.Conflict("thread %q has no message in the index to reply to", threadID)
		}
	} else if p, err := ParseID(replyTo); err != nil || p.ThreadID() != threadID {
		return messaging.ReplyResult{}, api.Invalid("reply_to_message_id %q is not a message of thread %s", replyTo, threadID)
	}
	in := SendMessageInput{ComposeInput: ComposeInput{Text: q.Text}, IdempotencyKey: q.IdempotencyKey}
	for _, p := range q.Attachments {
		in.Attachments = append(in.Attachments, AttachmentInput{Path: p})
	}
	out, summary, err := c.sendMessage(ctx, n.wc, in, ReplyInput{ReplyToMessageID: replyTo, ReplyAll: q.ReplyAll})
	if err != nil {
		return messaging.ReplyResult{}, err
	}
	sent, err := c.Store.GetMessage(ctx, out.Message.ID)
	if err != nil {
		return messaging.ReplyResult{}, err
	}
	own := map[string]bool{strings.ToLower(sent.From.Email): true}
	return messaging.ReplyResult{Message: inboxMessage(c.Store.namer(ctx), sent, own, true, 8000), Duplicate: out.Duplicate, Summary: summary}, nil
}

// Update marks a thread read or unread and archives it or moves it back to
// the inbox (inbox_update_conversations), as update_messages does for a
// thread ID.
func (n network) Update(ctx context.Context, q messaging.UpdateRequest) (messaging.ConversationInfo, error) {
	c := n.c
	if q.Read == nil && q.Archived == nil {
		return messaging.ConversationInfo{}, messaging.ErrNothingToUpdate
	}
	if err := c.Ready(); err != nil {
		return messaging.ConversationInfo{}, err
	}
	if _, _, err := c.threadRef(ctx, q.ConversationID); err != nil {
		return messaging.ConversationInfo{}, err
	}
	if _, err := c.updateOne(ctx, n.wc, c.Store.namer(ctx), q.ConversationID, UpdateMessagesInput{Read: q.Read, Archived: q.Archived}); err != nil {
		return messaging.ConversationInfo{}, err
	}
	t, err := c.Store.GetThread(ctx, q.ConversationID)
	if err != nil {
		return messaging.ConversationInfo{}, err
	}
	return c.conversationInfo(t), nil
}

// Attachment downloads attachment q.Index (as the message lists them,
// inline parts included) from the message's raw source, fetched live.
func (n network) Attachment(ctx context.Context, q messaging.AttachmentRequest) (api.File, error) {
	c := n.c
	if err := c.Ready(); err != nil {
		return api.File{}, err
	}
	a, p, m, err := c.lookupMessage(ctx, "message_id", q.MessageID)
	if err != nil {
		return api.File{}, err
	}
	if q.Index < 0 || q.Index >= len(m.Attachments) {
		return api.File{}, api.NotFound("message %q has %d attachment(s); index counts from 0", q.MessageID, len(m.Attachments))
	}
	want := m.Attachments[q.Index]
	nth := 0 // earlier attachments with the same name and type
	for _, at := range m.Attachments[:q.Index] {
		if at.FileName == want.FileName && at.MIMEType == want.MIMEType {
			nth++
		}
	}
	parsed, err := c.rawSource(ctx, a, p.Message)
	if err != nil {
		return api.File{}, err
	}
	for _, part := range append(parsed.Attachments, parsed.Inline...) {
		if part.FileName == want.FileName && strings.EqualFold(part.MIMEType, want.MIMEType) {
			if nth == 0 {
				return api.NewFile(cmp.Or(part.FileName, "attachment"), part.MIMEType, part.Data)
			}
			nth--
		}
	}
	return api.File{}, api.NotFound("attachment %d (%s) is not in the message's source", q.Index, cmp.Or(want.FileName, want.MIMEType))
}

// conversationInfo shows a thread the way the inbox tools show every
// conversation.
func (c *ToolsConfig) conversationInfo(t Thread) messaging.ConversationInfo {
	conv := messaging.ConversationInfoOf(messaging.EmailConversation(c.Network, t.ID, t.Subject, t.UnreadCount, t.Labels))
	conv.LastMessageAt = connector.RFC3339(t.LastMessageAt)
	return conv
}

// inboxMessage shows an email the way the inbox tools show every message;
// own holds its account's addresses, lowercased (see Store.own).
func inboxMessage(nm *labelNamer, m Message, own map[string]bool, trim bool, maxChars int) messaging.MessageInfo {
	mi := messageInfo(nm, m, trim, maxChars)
	from := strings.ToLower(m.From.Email)
	return messaging.MessageInfo{
		ID: m.ID, ConversationID: m.ThreadID, SenderID: messaging.EmailHandle(networkOf(m.AccountID), from), SenderName: cmp.Or(m.From.Name, from),
		FromMe: own[from], Time: mi.Date, Kind: string(messaging.KindText), Text: mi.Body, Deleted: m.Deleted, Email: &mi.EmailInfo,
	}
}

// InboxMessages shows the emails among ids as the inbox shows every
// message (see network.Messages), by ID: the quoted earlier messages
// trimmed and each body cut to maxChars. IDs of no email it holds are left
// out.
func (s *Store) InboxMessages(ctx context.Context, ids []string, maxChars int) (map[string]messaging.MessageInfo, error) {
	out := make(map[string]messaging.MessageInfo, len(ids))
	nm, owns := s.namer(ctx), map[string]map[string]bool{}
	for _, id := range ids {
		m, err := s.GetMessage(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		own, ok := owns[m.AccountID]
		if !ok {
			as, err := s.Accounts(ctx, networkOf(m.AccountID))
			if err != nil {
				return nil, err
			}
			for _, a := range as {
				owns[a.ID] = s.own(ctx, a)
			}
			own = owns[m.AccountID] // nil for an account removed since: nothing is the user's
		}
		out[id] = inboxMessage(nm, m, own, true, maxChars)
	}
	return out, nil
}
