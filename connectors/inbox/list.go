package inbox

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// inbox_list_conversations: every conversation on every network and email,
// with its reply state, filtered by any combination of conditions.

// Statuses.
const (
	StatusAll           = "all"
	StatusUnread        = "unread"
	StatusAwaitingReply = "awaiting_reply"
	StatusNeedsMe       = "needs_me"
)

// Email tab filter values.
const (
	EmailAll     = "all"
	EmailInbox   = "inbox"
	EmailPrimary = "primary"
)

// lastTextMax bounds the last message's text in the output.
const lastTextMax = 500

// ListConversationsInput is the input of inbox_list_conversations.
type ListConversationsInput struct {
	Filters
	Status       string   `json:"status,omitempty" jsonschema:"all (default): no state filter. unread: the network reports unread messages. awaiting_reply: the newest message is someone else's, so they wait for the user (in a group: someone replied to the user or named them since the user last wrote there). needs_me: unread or awaiting_reply."`
	NameContains string   `json:"name_contains,omitempty" jsonschema:"Only conversations whose name (contact, group name or email subject) contains this text."`
	Archived     string   `json:"archived,omitempty" jsonschema:"include, exclude or only archived conversations; for email, archived means out of the inbox. Default include, or exclude with a status filter."`
	Email        string   `json:"email,omitempty" jsonschema:"Which email threads: all, inbox (any inbox tab) or primary (Gmail Primary or the Outlook inbox). Spam and trash are left out unless named in labels. Default all, or primary with a status filter."`
	Labels       []string `json:"labels,omitempty" jsonschema:"Only Gmail threads with all of these labels, by name or ID (see email_list_labels), e.g. [STARRED], [IMPORTANT, UNREAD] or [Clients/Acme]. Chats have no labels, so this lists email only."`
	Limit        int      `json:"limit,omitempty" jsonschema:"Maximum conversations, 1 to 100. Default 20."`
	connector.Page
}

// ConversationItem is one conversation with its reply state.
type ConversationItem struct {
	messaging.ConversationInfo
	AwaitingReply   bool                   `json:"awaiting_reply" jsonschema:"True if the newest message is someone else's and they can be answered; in a group, only when someone replied to the user or named them since the user last wrote there (contact is then who did). Never true for channels or for senders that cannot be answered: automated email (no-reply and similar), SMS sender names and short codes, Telegram's service account."`
	UnansweredCount int                    `json:"unanswered_count" jsonschema:"Messages from others since the user last wrote here (all of them if the user never wrote)."`
	WaitingSince    string                 `json:"waiting_since,omitempty" jsonschema:"Time of the oldest of those messages, RFC 3339 in UTC."`
	MyLastMessageAt string                 `json:"my_last_message_at,omitempty" jsonschema:"When the user last wrote here, RFC 3339 in UTC. Omitted if never."`
	Contact         *messaging.ContactRef  `json:"contact,omitempty" jsonschema:"The other side: the sender of the newest message from someone else, or the contact of a direct chat."`
	LastMessage     *messaging.MessageInfo `json:"last_message,omitempty" jsonschema:"The newest message, text cut to 500 characters. Read the whole conversation with inbox_get_messages."`
}

// ListConversationsOutput is the output of inbox_list_conversations.
type ListConversationsOutput struct {
	Contact       *messaging.PersonInfo `json:"contact,omitempty" jsonschema:"The contact the contact filter resolved to."`
	Conversations []ConversationItem    `json:"conversations" jsonschema:"Conversations on all networks, most recently active first."`
	connector.NextPage
}

func (c *Connector) listOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_list_conversations",
		Route: "GET /v1/inbox/conversations",
		Title: "List conversations on all networks",
		Description: "Lists chats and email threads across WhatsApp, Telegram, iMessage, Messenger, LinkedIn, Slack, Gmail and Outlook in one call, most recently active first, " +
			"with each one's unread count, whether someone awaits the user's reply (and how many messages, since when), who is on the other side (contact ID) and the last message. " +
			"Combine filters freely: status (unread, awaiting_reply, needs_me), contact, sources, accounts, types, after/before, name_contains, archived, email tab and email labels; " +
			"contact, sources, accounts, types, after and before mean the same as in inbox_search and inbox_get_messages. " +
			"Use status=needs_me for 'what's unread or unanswered', contact for every conversation with someone. A status filter defaults to direct chats and email, unarchived, Gmail Primary tab; " +
			"set types, archived or email to widen it. Unread counts are as each network last reported them and may lag; awaiting_reply is computed from the indexed messages. " + local +
			"Fails on unknown filter values, an ambiguous contact, or a cursor from different filters. Results are paged with cursor.",
		Effect: api.Read(false),
		Input: api.Schema[ListConversationsInput](api.Refine(api.Bounds("limit", 1, 100, 20), filterSchema(), api.Enum("archived", connector.Include, connector.Exclude, connector.Only), func(s *jsonschema.Schema) {
			s.Properties["status"].Enum = []any{StatusAll, StatusUnread, StatusAwaitingReply, StatusNeedsMe}
			s.Properties["email"].Enum = []any{EmailAll, EmailInbox, EmailPrimary}
		})),
		Scope: ScopeRead,
	}, c.listConversations).WithAnyOf(read...)
}

func (c *Connector) listConversations(ctx context.Context, in ListConversationsInput) (ListConversationsOutput, string, error) {
	s, err := c.ready()
	if err != nil {
		return ListConversationsOutput{}, "", err
	}
	var b strings.Builder
	sc, err := c.resolve(ctx, s, in.Filters, &b)
	if err != nil {
		return ListConversationsOutput{}, "", err
	}
	q := messaging.InboxQuery{Conversations: sc.conversations, NameContains: in.NameContains, After: sc.after, Before: sc.before, Limit: in.Limit, Cursor: in.Cursor}
	out := ListConversationsOutput{Contact: sc.contactInfo, Conversations: []ConversationItem{}}
	if sc.contact != nil {
		q.IDs = append(append([]string{}, sc.contact.Direct...), sc.contact.Groups...)
	}
	focused := true
	switch in.Status {
	case "", StatusAll:
		focused = false
	case StatusUnread:
		q.Unread = true
	case StatusAwaitingReply:
		q.AwaitingReply = true
	case StatusNeedsMe:
		q.Unread, q.AwaitingReply = true, true
	default:
		return ListConversationsOutput{}, "", api.Invalid("unknown status %q; use all, unread, awaiting_reply or needs_me", in.Status)
	}
	if len(q.Conversations.Types) == 0 && focused {
		q.Conversations.Types = []messaging.ConversationType{messaging.Direct, messaging.Email}
	}
	def := connector.Include
	if focused {
		def = connector.Exclude
	}
	if q.Archived, err = connector.Included("archived", in.Archived, def); err != nil {
		return ListConversationsOutput{}, "", err
	}
	f := &convFilter{mail: email.On(s)}
	if len(in.Labels) > 0 {
		if len(q.Conversations.Types) > 0 && !slices.Contains(q.Conversations.Types, messaging.Email) {
			return ListConversationsOutput{}, "", api.Invalid("labels only match email threads; add email to types or leave types out")
		}
		q.Conversations.Types = []messaging.ConversationType{messaging.Email}
		if err := f.resolveLabels(ctx, sc.conversations, in.Labels); err != nil {
			return ListConversationsOutput{}, "", err
		}
	}
	tab := in.Email
	if tab == "" {
		tab = EmailAll
		if focused && len(in.Labels) == 0 {
			tab = EmailPrimary
		}
	}
	if tab != EmailAll && tab != EmailInbox && tab != EmailPrimary {
		return ListConversationsOutput{}, "", api.Invalid("unknown email value %q; use all, inbox or primary", in.Email)
	}
	f.tab = tab
	q.Filter = f.apply
	ps, next, err := s.ListInbox(ctx, q)
	if err != nil {
		return ListConversationsOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out.NextCursor = next
	fmt.Fprintf(&b, "%d conversation(s).\n", len(ps))
	contacts := map[string]messaging.ContactRef{} // by handle: one lookup per sender
	for _, p := range ps {
		it := ConversationItem{ConversationInfo: messaging.ConversationInfoOf(p.Conversation), AwaitingReply: p.AwaitingReply,
			UnansweredCount: p.Unanswered, WaitingSince: connector.RFC3339(p.WaitingSince), MyLastMessageAt: connector.RFC3339(p.MyLastAt)}
		if p.Counterpart != "" {
			ref, ok := contacts[p.Counterpart]
			if !ok {
				pp, err := s.PersonOfHandle(ctx, p.Counterpart)
				if err != nil {
					return ListConversationsOutput{}, "", err
				}
				ref = messaging.ContactRef(pp)
				contacts[p.Counterpart] = ref
			}
			it.Contact = &ref
		}
		if p.Last != nil {
			mi := messaging.MessageInfoOf(*p.Last)
			mi.Text = connector.Clip(mi.Text, lastTextMax)
			it.LastMessage = &mi
		}
		out.Conversations = append(out.Conversations, it)
		itemText(&b, it)
	}
	if next != "" {
		b.WriteString("More: pass next_cursor.\n")
	}
	return out, connector.Text(b.String()), nil
}

func itemText(b *strings.Builder, it ConversationItem) {
	var tags []string
	if it.UnreadCount > 0 {
		tags = append(tags, fmt.Sprintf("%d unread", it.UnreadCount))
	}
	if it.AwaitingReply {
		w := "awaiting reply"
		if it.WaitingSince != "" {
			w += " since " + it.WaitingSince
		}
		tags = append(tags, w)
	}
	who := ""
	if it.Contact != nil && it.Contact.Name != "" && it.Contact.Name != it.Name {
		who = " from " + it.Contact.Name
	}
	state := ""
	if len(tags) > 0 {
		state = ": " + strings.Join(tags, ", ")
	}
	fmt.Fprintf(b, "- %s [%s, %s]%s%s. %s\n", it.Name, it.Network, it.Type, who, state, it.ID)
	if m := it.LastMessage; m != nil {
		t := connector.Clip(strings.Join(strings.Fields(m.Text), " "), 160)
		fmt.Fprintf(b, "    last %s %s: %s\n", m.Time, messaging.SenderLabel(*m), t)
	}
}

// convFilter applies what the conversation rows do not hold: Gmail tabs,
// labels and spam (email's labels in the index).
type convFilter struct {
	tab string
	// Native label IDs are meaningful only in their own mailbox.
	want map[string][][]string
	mail *email.Store
}

func (f *convFilter) resolveLabels(ctx context.Context, scope messaging.ConversationFilter, refs []string) error {
	if !slices.Contains(scope.Networks, "gmail") {
		return api.Invalid("labels require a readable Gmail account")
	}
	accounts, err := f.mail.Accounts(ctx, "gmail")
	if err != nil {
		return err
	}
	f.want = make(map[string][][]string)
	matched := make([]bool, len(refs))
	for _, account := range accounts {
		if len(scope.IDPrefixes) > 0 && !slices.ContainsFunc(scope.IDPrefixes, func(p string) bool { return strings.HasPrefix(account.ID+"/", p) }) {
			continue
		}
		names, err := f.mail.LabelNames(ctx, account.ID)
		if err != nil {
			return err
		}
		for _, id := range email.SystemLabels {
			if _, ok := names[id]; !ok {
				names[id] = id
			}
		}
		ids := make([][]string, len(refs))
		for i, ref := range refs {
			for native, name := range names {
				if strings.EqualFold(name, ref) || strings.EqualFold(native, ref) {
					ids[i] = append(ids[i], native)
					matched[i] = true
				}
			}
		}
		f.want[account.ID] = ids
	}
	if len(f.want) == 0 {
		return api.Precondition("labels need a Gmail account in the selected scope")
	}
	for i, ok := range matched {
		if !ok {
			return api.Invalid("unknown label %q; use email_list_labels to see the labels", refs[i])
		}
	}
	return nil
}

func (f *convFilter) apply(ctx context.Context, batch []messaging.InboxConversation) ([]messaging.InboxConversation, error) {
	var ids []string
	for _, p := range batch {
		if p.Type == messaging.Email {
			ids = append(ids, p.ID)
		}
	}
	labels, err := f.mail.ThreadLabels(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(batch, func(p messaging.InboxConversation) bool {
		if p.Type != messaging.Email {
			return false
		}
		ls := labels[p.ID]
		account, _, _ := strings.Cut(p.ID, "/")
		want, ok := f.want[account]
		if f.want != nil && !ok {
			return true
		}
		if !binned(want) && (slices.Contains(ls, email.LabelSpam) || slices.Contains(ls, email.LabelTrash)) {
			return true
		}
		for _, ids := range want {
			if !slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(ls, id) }) {
				return true
			}
		}
		if f.tab != EmailAll && !slices.Contains(ls, email.LabelInbox) {
			return true
		}
		return f.tab == EmailPrimary && slices.ContainsFunc(ls, func(l string) bool { return slices.Contains(email.OtherTabs, l) })
	}), nil
}

// binned reports whether labels asks for spam or trash.
func binned(want [][]string) bool {
	return slices.ContainsFunc(want, func(ids []string) bool {
		return slices.Contains(ids, email.LabelSpam) || slices.Contains(ids, email.LabelTrash)
	})
}
