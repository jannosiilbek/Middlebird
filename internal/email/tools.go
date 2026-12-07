package email

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// AccountStatus is a connector's view of one mailbox's sync.
type AccountStatus struct {
	// State is one of the Account* state constants.
	State  string
	Detail string
	// WindowSince is the oldest date the sync covers; zero means all mail.
	WindowSince time.Time
	// BackfillComplete is true once every message in the window is indexed.
	BackfillComplete bool
	// LastCheckedAt is when the mailbox was last checked for changes.
	LastCheckedAt time.Time
}

// Account states: the shared sources states, plus syncing while the
// window backfills.
const (
	AccountStarting  = sources.AccountStarting
	AccountSyncing   = "syncing" // backfilling the sync window; new mail is indexed meanwhile
	AccountOK        = sources.AccountOK
	AccountAuthError = sources.AccountAuthError
	AccountError     = sources.AccountError
	AccountRemoved   = sources.AccountRemoved
)

// ServerHit is a thread found by the provider's own search.
type ServerHit struct {
	Thread  Thread
	InIndex bool
}

// Extras is message content fetched live from the provider, never stored.
type Extras struct {
	HTML string
	Raw  string
	// Inline maps the Content-ID of each part the HTML can show as
	// cid:<id> to its index in the message's attachments.
	Inline map[string]int
}

// ToolsConfig parameterises the shared read tools for one email network.
// Tools hold a pointer to it, so Store may be set after the tools are
// created (connectors open their store in Start).
type ToolsConfig struct {
	Lists MailboxLists
	plans planStore
	// Network is the provider's ID namespace, e.g. "gmail".
	Network string
	// Title is the provider's display name, e.g. "Gmail".
	Title string
	// LoginCommand is the command that sets up an account, e.g. "middlebird
	// gmail login --alias <name>".
	LoginCommand string
	Store        *Store

	// Status reports an account's sync state. Required.
	Status func(ctx context.Context, a Account) AccountStatus
	// ServerSearch runs the provider's own search (with its query syntax)
	// over the whole mailbox. Required.
	ServerSearch func(ctx context.Context, a Account, query string, limit int, pageToken string) ([]ServerHit, string, error)
	// ServerQueryHelp explains the provider's query syntax, for descriptions.
	ServerQueryHelp string
	// FetchThread fetches a thread that is not in the index (e.g. found by
	// ServerSearch outside the sync window) without storing it. Required.
	FetchThread func(ctx context.Context, a Account, nativeThreadID string) ([]Message, error)
	// FetchExtras fetches a message's HTML body and/or raw source. Required.
	FetchExtras func(ctx context.Context, a Account, nativeMessageID string, html, raw bool) (Extras, error)
	// ThreadURL links to a thread in the provider's web app. Required.
	ThreadURL func(a Account, nativeThreadID string) string
}

// The email tools are named and scoped after the domain, like todo_* and
// calendar_*; a provider's own scopes (gmail:read) also give access.
const (
	ToolPrefix = "email"
	ScopeRead  = ToolPrefix + ":read"
	ScopeWrite = ToolPrefix + ":write"
	ScopeSend  = ToolPrefix + ":send"
)

func (c *ToolsConfig) name(verb string) string { return ToolPrefix + "_" + verb }

// route is the HTTP route of an email_* operation: method and the path
// under /v1/email.
func (c *ToolsConfig) route(method, path string) string { return method + " /v1/" + ToolPrefix + path }

// --- wire types ---

// ThreadInfo describes a thread in tool output.
type ThreadInfo struct {
	ID             string   `json:"id" jsonschema:"Thread ID. Pass it as conversation_id to inbox_get_messages."`
	Account        string   `json:"account" jsonschema:"Account ID the thread is in, e.g. gmail:work."`
	Subject        string   `json:"subject" jsonschema:"Subject of the first message."`
	Participants   []string `json:"participants" jsonschema:"Senders in the thread, as Name <address>, in order of first appearance."`
	MessageCount   int      `json:"message_count" jsonschema:"Messages in the thread (indexed ones, or all for threads not in the index)."`
	UnreadCount    int      `json:"unread_count" jsonschema:"Unread messages in the thread."`
	Starred        bool     `json:"starred" jsonschema:"True if any message in the thread is starred."`
	HasAttachments bool     `json:"has_attachments" jsonschema:"True if any message has a (non-inline) attachment."`
	Labels         []string `json:"labels" jsonschema:"Labels of the thread's messages by name, e.g. INBOX, SENT, IMPORTANT or a user label."`
	FirstMessageAt string   `json:"first_message_at,omitempty" jsonschema:"Date of the first message, RFC 3339 in UTC."`
	LastMessageAt  string   `json:"last_message_at,omitempty" jsonschema:"Date of the latest message, RFC 3339 in UTC."`
	Snippet        string   `json:"snippet" jsonschema:"Short excerpt: of the best-matching message for searches (matched words wrapped in ** **), else of the latest message."`
	InIndex        bool     `json:"in_index" jsonschema:"False for threads not in the local index yet (older than the sync window); reading one with inbox_get_messages indexes it."`
	ResourceURI    string   `json:"resource_uri" jsonschema:"MCP resource URI with this thread and its latest messages as JSON."`
}

// AttachmentInfo describes an attachment in tool output.
type AttachmentInfo = messaging.AttachmentInfo

// MessageInfo describes a message in tool output: an email as every
// network's messages show it (see messaging.EmailInfo), plus its body.
type MessageInfo struct {
	ID       string `json:"id" jsonschema:"Message ID, unique across Middlebird. Pass it as message_id to the other tools."`
	ThreadID string `json:"thread_id" jsonschema:"ID of the thread the message belongs to."`
	Account  string `json:"account" jsonschema:"Account ID the message is in, e.g. gmail:work."`
	From     string `json:"from" jsonschema:"Sender as Name <address>."`
	Date     string `json:"date" jsonschema:"When the message was sent or received, RFC 3339 in UTC."`
	Snippet  string `json:"snippet" jsonschema:"The provider's short preview of the message."`
	Body     string `json:"body" jsonschema:"Plain-text body (converted from HTML when the email has no text part)."`
	messaging.EmailInfo
}

// LabelInfo describes a label in tool output.
type LabelInfo struct {
	ID       string `json:"id" jsonschema:"Native label ID, e.g. INBOX or Label_12. Either this or name works as label filter."`
	Name     string `json:"name" jsonschema:"Label name as shown in the mail client; nested labels use /, e.g. Clients/Acme."`
	Type     string `json:"type" jsonschema:"system for built-in labels (INBOX, SENT, …), user for the user's own labels."`
	Account  string `json:"account" jsonschema:"Account ID the label belongs to, e.g. gmail:work."`
	Messages int    `json:"messages" jsonschema:"Indexed messages with this label (local index only, not the whole mailbox)."`
	Unread   int    `json:"unread" jsonschema:"Indexed unread messages with this label."`
}

// --- inputs and outputs ---

// SearchThreadsInput is the input of <network>_search_threads.
type SearchThreadsInput struct {
	Query    string   `json:"query" jsonschema:"A query in the provider's own search syntax, run over the whole mailbox."`
	Accounts []string `json:"accounts,omitempty" jsonschema:"The account to search, by ID (gmail:work), alias (work) or email address; exactly one when several are set up."`
	Limit    int      `json:"limit,omitempty" jsonschema:"Maximum threads to return, 1 to 50. Default 20."`
	connector.Page
}

// SearchThreadsOutput is the output of <network>_search_threads.
type SearchThreadsOutput struct {
	Threads []ThreadInfo `json:"threads" jsonschema:"Matching threads, newest first."`
	connector.NextPage
}

// GetMessageInput is the input of <network>_get_message.
type GetMessageInput struct {
	MessageID    string `json:"message_id" jsonschema:"ID of the message, from inbox_get_messages, inbox_search or inbox_get_updates."`
	IncludeHTML  bool   `json:"include_html,omitempty" jsonschema:"Also fetch the HTML body live from the provider (not stored by Middlebird), cleaned for display. Only when the text body is not enough, e.g. to see links or tables."`
	IncludeRaw   bool   `json:"include_raw,omitempty" jsonschema:"Also fetch the full raw RFC 822 source live (attachments included, so it can be large); output is capped at 1 MB. For header forensics only."`
	KeepQuoted   bool   `json:"keep_quoted,omitempty" jsonschema:"Keep the quoted earlier messages in the body (trimmed by default, since they repeat the thread)."`
	MaxBodyChars int    `json:"max_body_chars,omitempty" jsonschema:"Cut the body (and HTML) after this many characters, 100 to 200000. Default 50000."`
}

// GetMessageOutput is the output of <network>_get_message.
type GetMessageOutput struct {
	Message      MessageInfo   `json:"message" jsonschema:"The message with headers and plain-text body."`
	HTML         string        `json:"html,omitempty" jsonschema:"HTML body, only with include_html and only if the email has one that shows something (empty for an HTML part with no text or images). Cleaned: styles, tables, images and http(s)/mailto links are kept; scripts, forms, frames, event handlers and other URLs are removed. Remote image URLs are kept as they are, so show them only when the user wants them loaded."`
	InlineImages []InlineImage `json:"inline_images,omitempty" jsonschema:"With include_html: the parts the HTML shows as cid:<content_id> images, and their attachment index for inbox_get_attachment."`
	Raw          string        `json:"raw,omitempty" jsonschema:"Raw RFC 822 source, only with include_raw."`
	RawTruncated bool          `json:"raw_truncated,omitempty" jsonschema:"True if raw was cut at 1 MB."`
}

// InlineImage is an attachment the HTML body refers to by its Content-ID.
type InlineImage struct {
	ContentID string `json:"content_id" jsonschema:"The Content-ID, without angle brackets, as in cid:<content_id>."`
	Index     int    `json:"index" jsonschema:"The attachment's index, for inbox_get_attachment."`
}

// ListLabelsInput is the input of <network>_list_labels.
type ListLabelsInput struct {
	Accounts []string `json:"accounts,omitempty" jsonschema:"Only these accounts, by ID (gmail:work), alias (work) or email address. Omit for every account."`
}

// ListLabelsOutput is the output of <network>_list_labels.
type ListLabelsOutput struct {
	Labels []LabelInfo `json:"labels" jsonschema:"Labels per account: system labels first, then user labels by name."`
}

// --- tool definitions ---

// Operations returns the shared read-only operations for an email network.
func Operations(c *ToolsConfig) []api.Operation {
	local := fmt.Sprintf("Reads Middlebird's local index of the user's %s mail (headers and plain-text bodies; no HTML, no attachment files), so it is fast and contacts nobody. ", c.Title)
	idHelp := fmt.Sprintf("IDs look like %[1]s:<account>/<thread> for threads and %[1]s:<account>/<thread>/<message> for messages. ", c.Network)
	return []api.Operation{
		api.New(api.Spec{
			Name:  c.name("search_threads"),
			Route: c.route("GET", "/threads"),
			Title: "Search Gmail with a native mailbox query",
			Description: fmt.Sprintf("Searches the user's whole %[1]s mailbox with %[1]s's own search, beyond the sync window that Middlebird indexes: ", c.Title) + c.ServerQueryHelp + " " +
				"For mail inside the window use inbox_search (words and meaning, with chats) or inbox_list_conversations (labels, unread, awaiting reply), which are faster. " +
				"in_index tells whether a thread is also indexed; inbox_get_messages reads either kind. Results are paged with cursor. " + idHelp,
			Effect: api.Read(true),
			Input:  api.Schema[SearchThreadsInput](api.Refine(api.Bounds("limit", 1, 50, 20), api.Required("query"))),
			Scope:  ScopeRead,
		}, c.searchThreads),

		api.New(api.Spec{
			Name:  c.name("get_message"),
			Route: c.route("GET", "/messages/{message_id}"),
			Title: "Read a Gmail message, HTML or raw source",
			Description: fmt.Sprintf("Returns one %s message with all headers (including Message-ID and In-Reply-To) and its plain-text body from the local index, quoted history trimmed unless keep_quoted. ", c.Title) +
				"Use it to read one long message in full; read a whole thread with inbox_get_messages. " +
				"include_html and include_raw fetch the HTML body or the raw RFC 822 source live from " + c.Title + " (read-only, never stored by Middlebird); " +
				"only ask for them when the text body is not enough. Attachments are described; download one with inbox_get_attachment. " + idHelp,
			Effect: api.Read(true),
			Input:  api.Schema[GetMessageInput](api.Refine(api.Required("message_id"), api.Bounds("max_body_chars", 100, 200000, 50000))),
			Scope:  ScopeRead,
		}, c.getMessage),

		api.New(api.Spec{
			Name:  c.name("list_labels"),
			Route: c.route("GET", "/labels"),
			Title: "List email labels",
			Description: fmt.Sprintf("Lists the labels of the user's %s accounts (system labels such as INBOX, SENT, STARRED, IMPORTANT, and the user's own labels) "+
				"with how many indexed messages and unread messages carry each. Use a label's name or ID in labels of inbox_list_conversations. ", c.Title) + local,
			Effect: api.Read(false),
			Input:  api.Schema[ListLabelsInput](nil),
			Scope:  ScopeRead,
		}, c.listLabels),
	}
}

// --- handlers ---

// Ready fails while the provider's store is not open.
func (c *ToolsConfig) Ready() error {
	if c.Store == nil {
		return messaging.ErrNotRunning(c.Title)
	}
	return nil
}

func (c *ToolsConfig) accounts(ctx context.Context) ([]Account, error) {
	as, err := c.Store.Accounts(ctx, c.Network)
	if err != nil {
		return nil, err
	}
	if len(as) == 0 {
		return nil, api.Precondition("no %s account is set up; the user must run `%s` on the Mac running Middlebird", c.Title, c.LoginCommand)
	}
	return as, nil
}

// resolveAccount finds an account by alias, email address or account ID.
func (c *ToolsConfig) resolveAccount(ctx context.Context, ref string) (Account, error) {
	as, err := c.accounts(ctx)
	if err != nil {
		return Account{}, err
	}
	ref = strings.TrimSpace(ref)
	var names []string
	for _, a := range as {
		if strings.EqualFold(ref, a.Alias) || strings.EqualFold(ref, a.Address) || ref == a.ID {
			return a, nil
		}
		names = append(names, a.Alias+" ("+a.Address+")")
	}
	return Account{}, api.NotFound("unknown account %q; accounts are: %s", ref, strings.Join(names, ", "))
}

// resolveAccounts resolves account references for a filter: nil for every
// account, after checking that one is set up.
func (c *ToolsConfig) resolveAccounts(ctx context.Context, refs []string) ([]string, error) {
	if len(refs) == 0 {
		_, err := c.accounts(ctx)
		return nil, err
	}
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		a, err := c.resolveAccount(ctx, ref)
		if err != nil {
			return nil, err
		}
		ids = append(ids, a.ID)
	}
	return ids, nil
}

func (c *ToolsConfig) accountByID(ctx context.Context, id string) (Account, error) {
	as, err := c.accounts(ctx)
	if err != nil {
		return Account{}, err
	}
	for _, a := range as {
		if a.ID == id {
			return a, nil
		}
	}
	return Account{}, ErrNotFound
}

// labelNamer resolves native label IDs to names, per account, caching.
type labelNamer struct {
	store *Store
	ctx   context.Context
	cache map[string]map[string]string
}

func (s *Store) namer(ctx context.Context) *labelNamer {
	return &labelNamer{store: s, ctx: ctx, cache: map[string]map[string]string{}}
}

func (n *labelNamer) names(accountID string, ids []string) []string {
	m, ok := n.cache[accountID]
	if !ok {
		m, _ = n.store.LabelNames(n.ctx, accountID)
		n.cache[accountID] = m
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if name := m[id]; name != "" {
			out = append(out, name)
		} else {
			out = append(out, id)
		}
	}
	return out
}

func addrs(as []Address) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.String())
	}
	return out
}

func (c *ToolsConfig) threadInfo(n *labelNamer, t Thread, snippet string, inIndex bool) ThreadInfo {
	return ThreadInfo{
		ID: t.ID, Account: t.AccountID, Subject: t.Subject, Participants: addrs(t.Participants), MessageCount: t.MessageCount,
		UnreadCount: t.UnreadCount, Starred: t.Starred, HasAttachments: t.HasAttachment, Labels: n.names(t.AccountID, nonNil(t.Labels)),
		FirstMessageAt: connector.RFC3339(t.FirstMessage), LastMessageAt: connector.RFC3339(t.LastMessageAt), Snippet: snippet, InIndex: inIndex,
		ResourceURI: messaging.ConversationURIPrefix + t.ID,
	}
}

func messageInfo(n *labelNamer, m Message, trim bool, maxChars int) MessageInfo {
	body, trimmed := m.Body, false
	if trim {
		body, trimmed = TrimQuoted(body)
	}
	body, truncated := Truncate(body, maxChars)
	out := MessageInfo{
		ID: m.ID, ThreadID: m.ThreadID, Account: m.AccountID, From: m.From.String(), Date: connector.RFC3339(m.Date), Snippet: m.Snippet, Body: body,
		EmailInfo: messaging.EmailInfo{
			To: addrs(m.To), Cc: addrs(m.Cc), Bcc: addrs(m.Bcc), Subject: m.Subject, Labels: n.names(m.AccountID, nonNil(m.Labels)),
			Unread: m.Unread, Starred: m.Starred, BodyFromHTML: m.BodyFromHTML, BodyTruncated: truncated, QuotedTrimmed: trimmed,
			Attachments: make([]AttachmentInfo, 0, len(m.Attachments)), MessageIDHeader: m.MessageIDHeader, InReplyTo: m.InReplyTo,
		},
	}
	if len(m.ReplyTo) > 1 || (len(m.ReplyTo) == 1 && !strings.EqualFold(m.ReplyTo[0].Email, m.From.Email)) {
		out.ReplyTo = addrs(m.ReplyTo)
	}
	if len(out.Bcc) == 0 {
		out.Bcc = nil
	}
	for _, a := range m.Attachments {
		out.Attachments = append(out.Attachments, AttachmentInfo{FileName: a.FileName, MIMEType: a.MIMEType, SizeBytes: a.SizeBytes, Inline: a.Inline})
	}
	return out
}

// serverCursor wraps a provider page token so it is not confused with a
// local cursor.
type serverCursor struct {
	P string `json:"p"`
}

func (c *ToolsConfig) searchThreads(ctx context.Context, in SearchThreadsInput) (SearchThreadsOutput, string, error) {
	if err := c.Ready(); err != nil {
		return SearchThreadsOutput{}, "", err
	}
	return c.serverSearch(ctx, in)
}

// resolveLabel turns a label name or ID into native label IDs (one per
// account that has it).
func (c *ToolsConfig) resolveLabel(ctx context.Context, accountID, ref string) ([]string, error) {
	return c.Store.ResolveLabel(ctx, c.Network, accountID, ref)
}

func (c *ToolsConfig) serverSearch(ctx context.Context, in SearchThreadsInput) (SearchThreadsOutput, string, error) {
	if strings.TrimSpace(in.Query) == "" {
		return SearchThreadsOutput{}, "", api.Invalid("query is required")
	}
	var a Account
	switch len(in.Accounts) {
	case 1:
		var err error
		if a, err = c.resolveAccount(ctx, in.Accounts[0]); err != nil {
			return SearchThreadsOutput{}, "", err
		}
	case 0:
		as, err := c.accounts(ctx)
		if err != nil {
			return SearchThreadsOutput{}, "", err
		}
		if len(as) > 1 {
			return SearchThreadsOutput{}, "", api.Invalid("the search runs in one account at a time; pass one in accounts (one of: %s)", aliasList(as))
		}
		a = as[0]
	default:
		return SearchThreadsOutput{}, "", api.Invalid("the search runs in one account at a time; pass one in accounts")
	}
	var page string
	if in.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		var sc serverCursor
		if err != nil || json.Unmarshal(b, &sc) != nil || sc.P == "" {
			return SearchThreadsOutput{}, "", connector.InvalidCursor()
		}
		page = sc.P
	}
	hits, nextPage, err := c.ServerSearch(ctx, a, in.Query, sqlindex.ClampLimit(in.Limit, 20, 50), page)
	if err != nil {
		return SearchThreadsOutput{}, "", fmt.Errorf("%s search failed: %w", c.Title, err)
	}
	next := ""
	if nextPage != "" {
		b, _ := json.Marshal(serverCursor{P: nextPage})
		next = base64.RawURLEncoding.EncodeToString(b)
	}
	n := c.Store.namer(ctx)
	out := SearchThreadsOutput{Threads: make([]ThreadInfo, 0, len(hits)), NextCursor: next}
	for _, h := range hits {
		out.Threads = append(out.Threads, c.threadInfo(n, h.Thread, h.Thread.Snippet, h.InIndex))
	}
	return out, connector.Text(connector.Summary(len(hits), "thread", next) + renderThreads(out.Threads)), nil
}

func aliasList(as []Account) string {
	var s []string
	for _, a := range as {
		s = append(s, a.Alias)
	}
	return strings.Join(s, ", ")
}

// threadRef checks a thread ID and finds its account.
func (c *ToolsConfig) threadRef(ctx context.Context, id string) (Account, ParsedID, error) {
	p, err := ParseID(id)
	if err != nil || p.Network != c.Network || p.Thread == "" || p.Message != "" {
		return Account{}, p, api.Invalid("thread_id %q is not a %s thread ID; thread IDs look like %s:<account>/<thread> (use inbox_search or inbox_list_conversations to find them)", id, c.Title, c.Network)
	}
	a, err := c.accountByID(ctx, p.AccountID())
	if errors.Is(err, ErrNotFound) {
		return a, p, api.NotFound("account %q in thread_id is not set up; use %s", p.Alias, "inbox_list_accounts")
	}
	return a, p, err
}

// loadThread reads a thread from the index. A thread outside it (found
// with server search, older than the sync window) is fetched from the
// provider and indexed first, through the same write as synced mail, so
// it is read like any other and stays.
func (c *ToolsConfig) loadThread(ctx context.Context, id string) (Account, Thread, []Message, error) {
	a, p, err := c.threadRef(ctx, id)
	if err != nil {
		return Account{}, Thread{}, nil, err
	}
	t, err := c.Store.GetThread(ctx, id)
	if errors.Is(err, ErrNotFound) {
		if err = c.indexThread(ctx, a, p.Thread); err == nil {
			t, err = c.Store.GetThread(ctx, id)
		}
	}
	if errors.Is(err, ErrNotFound) {
		return a, t, nil, api.NotFound("thread %q not found; use %s to find threads", id, c.name("search_threads"))
	}
	if err != nil {
		return a, t, nil, err
	}
	msgs, err := c.Store.ThreadMessages(ctx, id)
	return a, t, msgs, err
}

// indexThread fetches a thread that is not indexed and indexes it.
func (c *ToolsConfig) indexThread(ctx context.Context, a Account, nativeThreadID string) error {
	msgs, err := c.FetchThread(ctx, a, nativeThreadID)
	if err != nil {
		return fmt.Errorf("thread %q is not in the index and fetching it from %s failed: %w", ThreadID(a.ID, nativeThreadID), c.Title, err)
	}
	return c.Store.PutMessages(ctx, msgs)
}

// SummarizeThread builds a thread summary from its messages, as the store
// does for indexed threads.
func SummarizeThread(id, accountID, nativeID string, msgs []Message) Thread {
	t := Thread{ID: id, AccountID: accountID, NativeID: nativeID}
	labels := map[string]bool{}
	seen := map[string]bool{}
	for _, m := range msgs {
		if t.MessageCount == 0 {
			t.FirstMessage, t.Subject = m.Date, m.Subject
		}
		t.MessageCount++
		t.LastMessageAt, t.Snippet = m.Date, m.Snippet
		if m.Unread {
			t.UnreadCount++
		}
		t.Starred = t.Starred || m.Starred
		for _, a := range m.Attachments {
			t.HasAttachment = t.HasAttachment || !a.Inline
		}
		for _, l := range m.Labels {
			labels[l] = true
		}
		if k := strings.ToLower(m.From.Email); k != "" && !seen[k] {
			seen[k] = true
			t.Participants = append(t.Participants, m.From)
		}
	}
	for l := range labels {
		t.Labels = append(t.Labels, l)
	}
	slices.Sort(t.Labels)
	return t
}

const rawCap = 1 << 20

// lookupMessage finds a message by ID (field names the input in errors)
// in the index, indexing its thread first when it is outside the index
// (see loadThread). Deleted messages are an error.
func (c *ToolsConfig) lookupMessage(ctx context.Context, field, id string) (Account, ParsedID, Message, error) {
	p, err := ParseID(id)
	if err != nil || p.Network != c.Network || p.Message == "" {
		return Account{}, p, Message{}, api.Invalid("%s %q is not a %s message ID; message IDs look like %s:<account>/<thread>/<message> (from %s)", field, id, c.Title, c.Network, "inbox_get_messages")
	}
	a, err := c.accountByID(ctx, p.AccountID())
	if errors.Is(err, ErrNotFound) {
		return a, p, Message{}, api.NotFound("account %q in %s is not set up; use %s", p.Alias, field, "inbox_list_accounts")
	}
	if err != nil {
		return a, p, Message{}, err
	}
	m, err := c.Store.GetMessage(ctx, id)
	if errors.Is(err, ErrNotFound) {
		// Not indexed: it may be in a thread found with server search.
		if err = c.indexThread(ctx, a, p.Thread); err == nil {
			m, err = c.Store.GetMessage(ctx, id)
		}
	}
	if errors.Is(err, ErrNotFound) {
		return a, p, m, api.NotFound("message %q not found; use %s to list a thread's messages", id, "inbox_get_messages")
	}
	if err != nil {
		return a, p, m, err
	}
	if m.Deleted {
		return a, p, m, api.Conflict("message %q was deleted from the mailbox", id)
	}
	return a, p, m, nil
}

func (c *ToolsConfig) getMessage(ctx context.Context, in GetMessageInput) (GetMessageOutput, string, error) {
	if err := c.Ready(); err != nil {
		return GetMessageOutput{}, "", err
	}
	a, p, m, err := c.lookupMessage(ctx, "message_id", in.MessageID)
	if err != nil {
		return GetMessageOutput{}, "", err
	}
	maxChars := sqlindex.ClampLimit(in.MaxBodyChars, 50000, 200000)
	out := GetMessageOutput{Message: messageInfo(c.Store.namer(ctx), m, !in.KeepQuoted, maxChars)}
	if in.IncludeHTML || in.IncludeRaw {
		ex, err := c.FetchExtras(ctx, a, p.Message, in.IncludeHTML, in.IncludeRaw)
		if err != nil {
			return GetMessageOutput{}, "", fmt.Errorf("fetching the message from %s failed: %w", c.Title, err)
		}
		out.HTML, _ = Truncate(SafeHTML(ex.HTML), maxChars)
		out.InlineImages = inlineImages(out.HTML, ex.Inline)
		if len(ex.Raw) > rawCap {
			out.Raw, out.RawTruncated = strings.ToValidUTF8(ex.Raw[:rawCap], ""), true
		} else {
			out.Raw = ex.Raw
		}
	}
	s := renderMessage(out.Message)
	if out.HTML != "" {
		s += fmt.Sprintf("\n[HTML body: %d characters, in structured output]", len(out.HTML))
	}
	if out.Raw != "" {
		s += fmt.Sprintf("\n[raw source: %d bytes, in structured output]", len(out.Raw))
	}
	return out, connector.Text(s), nil
}

func (c *ToolsConfig) listLabels(ctx context.Context, in ListLabelsInput) (ListLabelsOutput, string, error) {
	if err := c.Ready(); err != nil {
		return ListLabelsOutput{}, "", err
	}
	ids, err := c.resolveAccounts(ctx, in.Accounts)
	if err != nil {
		return ListLabelsOutput{}, "", err
	}
	ls, err := c.Store.Labels(ctx, c.Network, "")
	if err != nil {
		return ListLabelsOutput{}, "", err
	}
	if len(ids) > 0 {
		ls = slices.DeleteFunc(ls, func(l LabelCount) bool { return !slices.Contains(ids, l.AccountID) })
	}
	out := ListLabelsOutput{Labels: make([]LabelInfo, 0, len(ls))}
	var b strings.Builder
	for _, l := range ls {
		li := LabelInfo{ID: l.NativeID, Name: l.Name, Type: l.Type, Account: l.AccountID, Messages: l.Messages, Unread: l.Unread}
		out.Labels = append(out.Labels, li)
		fmt.Fprintf(&b, "- [%s] %s (%s, %s): %d indexed, %d unread\n", li.Account, li.Name, li.ID, li.Type, li.Messages, li.Unread)
	}
	return out, connector.Text(fmt.Sprintf("%d label(s).\n", len(ls)) + b.String()), nil
}

// --- text rendering ---

func renderThreads(ts []ThreadInfo) string {
	var b strings.Builder
	for _, t := range ts {
		flags := ""
		if t.UnreadCount > 0 {
			flags += fmt.Sprintf(", %d unread", t.UnreadCount)
		}
		if t.Starred {
			flags += ", starred"
		}
		if !t.InIndex {
			flags += ", not indexed"
		}
		fmt.Fprintf(&b, "- [%s] %s: %s (%d msg%s; %s) %s\n  %s\n", t.LastMessageAt, strings.Join(t.Participants, ", "),
			cmp.Or(t.Subject, "(no subject)"), t.MessageCount, flags, t.Account, t.ID, t.Snippet)
	}
	return b.String()
}

func renderMessage(m MessageInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\nTo: %s\n", m.From, strings.Join(m.To, ", "))
	if len(m.Cc) > 0 {
		fmt.Fprintf(&b, "Cc: %s\n", strings.Join(m.Cc, ", "))
	}
	fmt.Fprintf(&b, "Date: %s\nSubject: %s\nLabels: %s\nID: %s\n", m.Date, m.Subject, strings.Join(m.Labels, ", "), m.ID)
	for _, a := range m.Attachments {
		if !a.Inline {
			fmt.Fprintf(&b, "Attachment: %s (%s, %d bytes)\n", cmp.Or(a.FileName, "unnamed"), a.MIMEType, a.SizeBytes)
		}
	}
	b.WriteString("\n" + m.Body + "\n")
	if m.QuotedTrimmed {
		b.WriteString("[quoted text trimmed]\n")
	}
	if m.BodyTruncated {
		b.WriteString("[body truncated]\n")
	}
	return b.String()
}

// inlineImages lists the inline parts that html refers to, in index order.
func inlineImages(html string, inline map[string]int) []InlineImage {
	var out []InlineImage
	for cid, i := range inline {
		if strings.Contains(html, "cid:"+cid) {
			out = append(out, InlineImage{ContentID: cid, Index: i})
		}
	}
	slices.SortFunc(out, func(a, b InlineImage) int { return a.Index - b.Index })
	return out
}
