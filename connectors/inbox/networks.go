package inbox

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tools and resource that reach a network through its connector
// (messaging.Networks): its accounts, reading a conversation, and the
// conversation resource. inbox_reply is in reply.go.

// AccountInfo is one messaging account in inbox_list_accounts output.
type AccountInfo struct {
	CanDownloadAttachments bool                   `json:"can_download_attachments" jsonschema:"True when this account is connected and its adapter can download supported message attachments."`
	SupportsTagAdditions   bool                   `json:"supports_tag_additions,omitempty" jsonschema:"True when this account can emit inbox.message.tag_added from explicit changes."`
	SupportsMailEnvelope   bool                   `json:"supports_mail_envelope,omitempty" jsonschema:"Supports sender_domain, subject_contains, has_attachment and attachment_type arrival filters."`
	SupportsMessageTags    bool                   `json:"supports_message_tags,omitempty" jsonschema:"True when inbox event subscriptions on this account can filter by message tag names."`
	Network                string                 `json:"source" jsonschema:"Source: whatsapp, telegram, imessage, messenger, linkedin, slack, gmail or outlook."`
	NetworkTitle           string                 `json:"source_title" jsonschema:"The source's name, e.g. WhatsApp."`
	Account                string                 `json:"account" jsonschema:"Account ID: slack:<team ID> for Slack, gmail:<alias> or outlook:<alias> for mailboxes, or the network for single-account chats. Pass it as accounts to inbox_list_conversations."`
	Alias                  string                 `json:"alias,omitempty" jsonschema:"Mailbox alias or Slack workspace name. Empty for single-account chats."`
	Name                   string                 `json:"name" jsonschema:"The user on the network: their name, phone number or email address."`
	Handle                 string                 `json:"handle,omitempty" jsonschema:"The user's own handle ID on the network: the sender_id of what they send. For Telegram, Saved Messages is the conversation with this ID."`
	State                  string                 `json:"state" jsonschema:"starting: connecting; syncing: fetching older mail, new mail is indexed meanwhile (email); ok: connected and indexing new messages; auth_error: not logged in or access revoked, see detail for what the user must do; error: other problem, see detail (Middlebird retries); not_logged_in: in the index but its connector is not running."`
	Detail                 string                 `json:"detail" jsonschema:"Human-readable explanation of the state."`
	LastSyncedAt           string                 `json:"last_synced_at,omitempty" jsonschema:"When Middlebird last connected or checked for changes, RFC 3339 in UTC."`
	Sync                   string                 `json:"sync,omitempty" jsonschema:"How far the sync of history has got and what the index holds."`
	SyncComplete           bool                   `json:"sync_complete" jsonschema:"True once the history Middlebird indexes is all there."`
	Index                  messaging.IndexSummary `json:"index" jsonschema:"What the local index holds for this account."`
	SendAs                 []string               `json:"send_as,omitempty" jsonschema:"Email: addresses the mailbox can send from, the default first."`
	MiddlebirdOnly         []messaging.Change     `json:"middlebird_only,omitempty" jsonschema:"Changes the network has no way to make (read, unread, archive), which inbox_update_conversations keeps in Middlebird only: Middlebird's inbox shows them, the user's phone and the network's own apps do not. A read lasts until the network reports the conversation read too, an unread mark until the next message, an archive until someone else writes. Omitted when the network makes every change itself."`
}

// ListAccountsInput is the input of inbox_list_accounts.
type ListAccountsInput struct {
	Networks []string `json:"sources,omitempty" jsonschema:"Only these sources: whatsapp, telegram, imessage, messenger, linkedin, slack, gmail or outlook. Omit for every one your token may read."`
}

// ListAccountsOutput is the output of inbox_list_accounts.
type ListAccountsOutput struct {
	Accounts []AccountInfo `json:"accounts" jsonschema:"Accounts per network, in display order."`
}

// GetMessagesInput is the input of inbox_get_messages.
type GetMessagesInput struct {
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"ID of a chat, group or email thread on any network, from inbox_list_conversations or inbox_search (or email_search_threads). Give it or contact."`
	Filters
	IncludeGroups bool `json:"include_groups,omitempty" jsonschema:"With contact: also every message in groups they are in, not only what they wrote there."`
	Limit         int  `json:"limit,omitempty" jsonschema:"Maximum messages, 1 to 200. Default 50."`
	connector.Page
	KeepQuoted   bool `json:"keep_quoted,omitempty" jsonschema:"Email: keep the quoted earlier messages in each body (trimmed by default, since they repeat the thread)."`
	MaxBodyChars int  `json:"max_body_chars,omitempty" jsonschema:"Email: cut each body at this many characters, 100 to 200000. Default 8000."`
}

// GetMessagesOutput is the output of inbox_get_messages, and the
// conversation resource.
type GetMessagesOutput struct {
	Conversation  *messaging.ConversationInfo  `json:"conversation,omitempty" jsonschema:"With conversation_id: the conversation."`
	Participants  []messaging.ParticipantInfo  `json:"participants,omitempty" jsonschema:"With conversation_id: a group's members, or an email thread's senders. Omitted for one-to-one chats."`
	Contact       *messaging.PersonInfo        `json:"contact,omitempty" jsonschema:"With contact: the contact it resolved to."`
	Conversations []messaging.ConversationInfo `json:"conversations,omitempty" jsonschema:"With contact: the conversations this page's messages are in."`
	Messages      []messaging.MessageInfo      `json:"messages" jsonschema:"Messages, newest first; each names its conversation_id."`
	connector.NextPage
}

func (c *Connector) accountsOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_list_accounts",
		Route: "GET /v1/inbox/accounts",
		Title: "List messaging accounts",
		Description: "Lists the user's messaging accounts on every network (WhatsApp, Telegram, iMessage, Messenger, LinkedIn, each Slack workspace and each Gmail or Outlook mailbox): " +
			"whether Middlebird is connected (state, and what the user must do when it is not), how far history sync has got, " +
			"what the local index holds (conversations, messages, oldest and newest), the user's own handle and, for email, the addresses they can send from. " +
			"Check it when results look incomplete or a network seems missing. Reads Middlebird's own state and contacts nobody.",
		Effect: api.Read(false),
		Input:  api.Schema[ListAccountsInput](api.Enum("sources", messaging.NetworkOrder...)),
		Scope:  ScopeRead,
	}, c.listAccounts).WithAnyOf(read...)
}

func (c *Connector) messagesOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_get_messages",
		Route: "GET /v1/inbox/messages",
		Title: "Read a conversation or a contact's history",
		Description: "Reads messages newest first, in one of two ways. With conversation_id: one chat, group or email thread on any network, with the conversation's details and, " +
			"for groups and email, its participants; take the ID from inbox_list_conversations or inbox_search. " +
			"With contact (a name, email, phone, handle or an existing contact ID): everything with that person across every network and email, " +
			"their one-to-one chats and email threads and what they wrote in groups (include_groups adds the whole of those groups), narrowed by sources, accounts, types, after and before " +
			"as in inbox_list_conversations; it reads the local index and fails if contact matches several contacts equally well. " +
			"Page back with cursor, or narrow with before/after. Slack covers each workspace's authorized conversations from setup onward. On chats with older-history fetching, when a page reaches a conversation's oldest indexed message, that conversation's older history is fetched next and arrives through inbox_get_updates (reading itself never waits on a network). " +
			"Email: quoted earlier messages are trimmed unless keep_quoted; with conversation_id each message also comes with subject, recipients, labels and attachments, " +
			"and a thread found with email_search_threads outside the window is indexed when first read. Reading never marks anything as read.",
		Effect: api.Read(true),
		Input: api.Schema[GetMessagesInput](api.Refine(filterSchema(), api.Bounds("limit", 1, 200, 50),
			api.Bounds("max_body_chars", 100, 200000, 8000))),
		Scope: ScopeRead,
	}, c.getMessages).WithAnyOf(read...)
}

func (c *Connector) conversationTemplate(read []string) connector.ResourceTemplate {
	return connector.ResourceTemplate{
		Def: &mcp.ResourceTemplate{
			URITemplate: messaging.ConversationURIPrefix + "{+id}",
			Name:        "inbox_conversation",
			Title:       "Conversation",
			Description: "One chat, group or email thread on any network as JSON: as inbox_get_messages returns it, with the 50 most recent messages. " +
				"{+id} is a conversation ID exactly as returned by inbox_list_conversations (its : @ and / are allowed unescaped).",
			MIMEType: "application/json",
		},
		Scope:   ScopeRead,
		AnyOf:   read,
		Handler: c.readConversation,
	}
}

// network returns the running network of a conversation, if the caller
// may read it.
func network(ctx context.Context, conversationID string) (messaging.Network, error) {
	name, err := networkName(conversationID)
	if err != nil {
		return nil, err
	}
	if _, err := messaging.Readable(ctx, []string{name}); err != nil {
		return nil, fmt.Errorf("conversation_id %q: %w", conversationID, err)
	}
	return lookup(conversationID)
}

// writable returns the running network of a conversation the caller may
// change: with scope, or with the network's own <network>:<access>. doing
// names the change in the error, with %s for the network.
func writable(ctx context.Context, conversationID, access, scope, doing string) (messaging.Network, error) {
	n, err := lookup(conversationID)
	if err != nil {
		return nil, err
	}
	network := n.Name()
	if own := network + ":" + access; !api.CallerAllows(ctx, scope) && !api.CallerAllows(ctx, own) {
		return nil, api.PermissionDenied("permission denied: %s needs %s or %s", fmt.Sprintf(doing, network), scope, own)
	}
	return n, nil
}

// lookup returns the running network of a conversation.
func lookup(conversationID string) (messaging.Network, error) {
	name, err := networkName(conversationID)
	if err != nil {
		return nil, err
	}
	n, ok := messaging.Networks.Lookup(name)
	if !ok {
		return nil, api.Unavailable("the %s connector is not running (running: %s; see inbox_list_accounts); ask the user to check `middlebird serve` logs", name, running())
	}
	return n, nil
}

// networkName returns the network of an inbox conversation ID.
func networkName(conversationID string) (string, error) {
	name, _, ok := strings.Cut(conversationID, ":")
	if !ok || !slices.Contains(messaging.NetworkOrder, name) {
		return "", api.Invalid("conversation_id %q is not an inbox conversation ID; take IDs from inbox_list_conversations", conversationID)
	}
	return name, nil
}

func (c *Connector) getMessages(ctx context.Context, in GetMessagesInput) (GetMessagesOutput, string, error) {
	switch {
	case (in.ConversationID == "") == (in.Contact == ""):
		return GetMessagesOutput{}, "", api.Invalid("give either conversation_id (one conversation) or contact (everything with someone)")
	case in.Contact != "":
		return c.contactMessages(ctx, in)
	case len(in.Networks) > 0 || len(in.Accounts) > 0 || len(in.Types) > 0 || in.IncludeGroups:
		return GetMessagesOutput{}, "", api.Invalid("sources, accounts, types and include_groups go with contact; conversation_id already names one conversation")
	}
	after, before, err := connector.ParseWindow(in.After, in.Before, connector.UserZone())
	if err != nil {
		return GetMessagesOutput{}, "", err
	}
	out, res, err := readMessages(ctx, messaging.MessagesRequest{ConversationID: in.ConversationID, Before: before, After: after,
		Limit: in.Limit, Cursor: in.Cursor, KeepQuoted: in.KeepQuoted, MaxBodyChars: in.MaxBodyChars})
	if err != nil {
		return GetMessagesOutput{}, "", err
	}
	return out, connector.Text(res.Summary), nil
}

// contactMessages is inbox_get_messages with contact: the messages the
// contact filter selects in the index, newest first.
func (c *Connector) contactMessages(ctx context.Context, in GetMessagesInput) (GetMessagesOutput, string, error) {
	s, err := c.ready()
	if err != nil {
		return GetMessagesOutput{}, "", err
	}
	var b strings.Builder
	sc, err := c.resolve(ctx, s, in.Filters, &b)
	if err != nil {
		return GetMessagesOutput{}, "", err
	}
	hits, next, err := s.Search(ctx, messaging.SearchQuery{MessageFilter: messaging.MessageFilter{Conversations: sc.conversations, With: sc.contact, IncludeGroups: in.IncludeGroups,
		Before: sc.before, After: sc.after}, Limit: sqlindex.ClampLimit(in.Limit, 50, 200), Cursor: in.Cursor})
	if err != nil {
		return GetMessagesOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	maxChars := sqlindex.ClampLimit(in.MaxBodyChars, 8000, 200000)
	out := GetMessagesOutput{Contact: sc.contactInfo, Conversations: []messaging.ConversationInfo{}, Messages: make([]messaging.MessageInfo, 0, len(hits)), NextPage: connector.NextPage{NextCursor: next}}
	var ids []string
	for _, h := range hits {
		m := messaging.MessageInfoOf(h.Message)
		if slices.Contains(messaging.EmailNetworks, h.Network) && !in.KeepQuoted {
			m.Text, _ = email.TrimQuoted(m.Text)
		}
		m.Text = connector.Clip(m.Text, maxChars)
		out.Messages = append(out.Messages, m)
		if !slices.Contains(ids, m.ConversationID) {
			ids = append(ids, m.ConversationID)
		}
	}
	names := map[string]string{}
	for chunk := range slices.Chunk(ids, 100) {
		convs, err := s.ListConversations(ctx, messaging.ConversationQuery{IDs: chunk, Limit: len(chunk)})
		if err != nil {
			return GetMessagesOutput{}, "", err
		}
		for _, v := range convs {
			ci := messaging.ConversationInfoOf(v)
			out.Conversations = append(out.Conversations, ci)
			names[ci.ID] = fmt.Sprintf("%s [%s] %s", ci.Name, ci.Network, ci.ID)
		}
	}
	b.WriteString(connector.Summary(len(out.Messages), "message", next))
	for i := 0; i < len(out.Messages); {
		// One header per run of messages in the same conversation.
		j := i + 1
		for j < len(out.Messages) && out.Messages[j].ConversationID == out.Messages[i].ConversationID {
			j++
		}
		fmt.Fprintf(&b, "## %s\n%s", names[out.Messages[i].ConversationID], messaging.RenderMessages(out.Messages[i:j]))
		i = j
	}
	return out, connector.Text(b.String()), nil
}

func readMessages(ctx context.Context, req messaging.MessagesRequest) (GetMessagesOutput, messaging.MessagesResult, error) {
	n, err := network(ctx, req.ConversationID)
	if err != nil {
		return GetMessagesOutput{}, messaging.MessagesResult{}, err
	}
	res, err := n.Messages(ctx, req)
	if err != nil {
		return GetMessagesOutput{}, res, err
	}
	out := GetMessagesOutput{Conversation: &res.Conversation, Participants: res.Participants, Messages: res.Messages, NextCursor: res.NextCursor}
	if out.Messages == nil {
		out.Messages = []messaging.MessageInfo{}
	}
	return out, res, nil
}

func (c *Connector) readConversation(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	id := strings.TrimPrefix(uri, messaging.ConversationURIPrefix)
	if u, err := url.PathUnescape(id); err == nil {
		id = u // clients may percent-encode the @ + = of IDs
	}
	if _, err := network(ctx, id); err != nil {
		return nil, err // no access or not running: say so rather than "not found"
	}
	out, _, err := readMessages(ctx, messaging.MessagesRequest{ConversationID: id, Limit: 50})
	if err != nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return connector.JSONResource(uri, out)
}

func (c *Connector) listAccounts(ctx context.Context, in ListAccountsInput) (ListAccountsOutput, string, error) {
	nets, err := messaging.Readable(ctx, in.Networks)
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	out := ListAccountsOutput{Accounts: []AccountInfo{}}
	var b strings.Builder
	for _, name := range nets {
		n, ok := messaging.Networks.Lookup(name)
		if !ok {
			// Not running: report what the index still holds, if anything.
			a, err := c.indexedOnly(ctx, name)
			if err != nil {
				return ListAccountsOutput{}, "", err
			}
			for _, account := range a {
				out.Accounts = append(out.Accounts, account)
				accountText(&b, account)
			}
			continue
		}
		as, err := n.Accounts(ctx)
		if err != nil { // report it and go on with the other networks
			as = []messaging.AccountStatus{{ID: name, State: sources.AccountError, Detail: err.Error()}}
		}
		for _, st := range as {
			a := AccountInfoOf(n.Title(), st)
			out.Accounts = append(out.Accounts, a)
			accountText(&b, a)
		}
	}
	if len(out.Accounts) == 0 {
		b.WriteString("No messaging accounts are connected.\n")
	}
	return out, connector.Text(b.String()), nil
}

// AccountInfoOf describes an account of the network titled title, as
// inbox_list_accounts and `middlebird <network> status` show it.
func AccountInfoOf(title string, st messaging.AccountStatus) AccountInfo {
	return AccountInfo{
		CanDownloadAttachments: st.CanDownloadAttachments,
		SupportsTagAdditions:   messaging.SupportsMessageTags(st.ID), SupportsMessageTags: messaging.SupportsMessageTags(st.ID), SupportsMailEnvelope: messaging.SupportsMailEnvelope(st.ID),
		Network: messaging.NetworkOf(st.ID), NetworkTitle: title, Account: st.ID, Alias: st.Alias, Name: st.Name, Handle: st.Handle,
		State: st.State, Detail: st.Detail, LastSyncedAt: connector.RFC3339(st.LastSyncedAt), Sync: st.Sync,
		SyncComplete: st.SyncComplete, Index: st.Index, SendAs: st.SendAs, MiddlebirdOnly: st.MiddlebirdOnly,
	}
}

// indexedOnly is a network whose connector is not running, from the shared
// index; nil when the index holds nothing of it.
func (c *Connector) indexedOnly(ctx context.Context, name string) ([]AccountInfo, error) {
	s, err := c.ready()
	if err != nil {
		return nil, nil //nolint:nilerr // no shared index: nothing to report
	}
	var summaries map[string]messaging.IndexSummary
	if name == "slack" || slices.Contains(messaging.EmailNetworks, name) {
		summaries, err = s.AccountSummaries(ctx, name)
	} else {
		var idx messaging.IndexSummary
		idx, err = messaging.Summarize(ctx, s, name)
		summaries = map[string]messaging.IndexSummary{name: idx}
	}
	if err != nil {
		return nil, err
	}
	var accounts []AccountInfo
	for _, account := range slices.Sorted(maps.Keys(summaries)) {
		idx := summaries[account]
		if idx.Messages > 0 {
			accounts = append(accounts, AccountInfo{Network: name, NetworkTitle: name, Account: account, State: sources.AccountRemoved, Detail: "The " + name + " connector is not running; the index still holds its messages. Ask the user to check `middlebird serve` logs.", Index: idx})
		}
	}
	return accounts, nil
}

func accountText(b *strings.Builder, a AccountInfo) {
	fmt.Fprintf(b, "%s %s (%s): %s. %s\n", a.NetworkTitle, a.Account, connector.OrNone(a.Name), a.State, a.Detail)
	if a.Sync != "" {
		fmt.Fprintf(b, "  %s\n", a.Sync)
	}
	fmt.Fprintf(b, "  %s\n", a.Index.Line())
	if len(a.SendAs) > 0 {
		fmt.Fprintf(b, "  Sends as: %s\n", strings.Join(a.SendAs, ", "))
	}
	if len(a.MiddlebirdOnly) > 0 {
		changes := make([]string, len(a.MiddlebirdOnly))
		for i, ch := range a.MiddlebirdOnly {
			changes[i] = string(ch)
		}
		fmt.Fprintf(b, "  Kept in Middlebird only (the network cannot): %s\n", strings.Join(changes, ", "))
	}
}
