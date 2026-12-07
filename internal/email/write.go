package email

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// Mailer is what an email network implements for the write tools. Raw
// messages come from Outgoing.RFC822; nativeThreadID files a reply in its
// thread ("" starts a new one). Methods that create a message return it as
// the provider now has it (labels, date, IDs), ready to index.
type Mailer interface {
	Send(ctx context.Context, a Account, raw []byte, nativeThreadID string) (Message, error)
	CreateDraft(ctx context.Context, a Account, raw []byte, nativeThreadID string) (Message, error)
	// UpdateDraft replaces the draft whose message is nativeMessageID; the
	// draft gets a new message ID.
	UpdateDraft(ctx context.Context, a Account, nativeMessageID string, raw []byte, nativeThreadID string) (Message, error)
	DeleteDraft(ctx context.Context, a Account, nativeMessageID string) error
	SendDraft(ctx context.Context, a Account, nativeMessageID string) (Message, error)
	// Modify changes the labels of a thread (target.Message == "") or of
	// one message, and moves it to or out of the trash.
	Modify(ctx context.Context, a Account, target ParsedID, ch LabelChange) error
	// CreateLabel makes a user label; nested labels use / in name.
	CreateLabel(ctx context.Context, a Account, name string) (Label, error)
}

// LabelChange is a change to a thread's or message's native labels.
type LabelChange struct {
	Add, Remove []string
	// Trash moves to the trash (true) or out of it (false).
	Trash *bool
}

// WriteConfig enables the shared write tools for an email network. The
// network's ToolsConfig must have FetchExtras, which forwards, draft
// updates and unsubscribing read raw sources with.
type WriteConfig struct {
	// MaxAttachmentBytes caps all attachments of one email together.
	MaxAttachmentBytes int64
	// ForbiddenDir is never attached from (Middlebird's own data).
	ForbiddenDir string
	Mailer       Mailer
	// HTTP posts one-click unsubscribes; nil uses a client with a timeout.
	HTTP *http.Client
	Now  func() time.Time
}

func (wc *WriteConfig) now() time.Time {
	if wc.Now != nil {
		return wc.Now()
	}
	return clock.Now()
}

// ConnectorOperations returns the email_* operations for a provider: the shared read
// operations and the shared write operations, in that order. Each needs email:<access>,
// or the provider's own scope for that access (<network>:<access>). Write operations
// need email:send for whatever reaches other people (send, send a draft, unsubscribe),
// and email:write for changes to the user's own mailbox (drafts, labels, read state,
// archive, trash).
func ConnectorOperations(c *ToolsConfig, wc *WriteConfig, writers ...MailWriter) []api.Operation {
	ts := append(Operations(c), WriteOperations(c, wc, writers...)...)
	if c.Lists != nil {
		ts = append(ts, c.mailboxOperations(wc)...)
	}
	for i, t := range ts {
		domainScope := t.Scope
		_, access, _ := strings.Cut(domainScope, ":")
		t = t.WithAnyOf(c.Network + ":" + access)
		if t.Name == c.name("send_message") || t.Name == c.name("update_messages") {
			t.MCPAvailable = func(ctx context.Context, who api.Caller) bool {
				for _, w := range writers {
					if who.Allows(w.MailNetwork()+":"+access) && w.MailWritesReady(access) {
						return true
					}
				}
				return (who.Allows(domainScope) || who.Allows(c.Network+":"+access)) && c.hasConnectedMailbox(ctx)
			}
			for _, writer := range writers {
				t = t.WithAnyOf(writer.MailNetwork() + ":" + access)
			}
		}
		ts[i] = t
	}
	return ts
}

// --- inputs and outputs ---

// AttachmentInput is a local file to attach.
type AttachmentInput = connector.FileInput

// ComposeInput is the email that send_message and create_draft write.
type ComposeInput struct {
	Account          string            `json:"account,omitempty" jsonschema:"Account to write from (alias or email address). Needed for new mail when several accounts are set up; a forward or reply comes from the account of the original message."`
	To               []string          `json:"to,omitempty" jsonschema:"Recipients, as ann@example.com or Ann Demo <ann@example.com>. Required for new mail and forwards."`
	Cc               []string          `json:"cc,omitempty" jsonschema:"Cc recipients."`
	Bcc              []string          `json:"bcc,omitempty" jsonschema:"Bcc recipients, hidden from the others."`
	Subject          string            `json:"subject,omitempty" jsonschema:"Subject line. A forward defaults to Fwd: and the original subject."`
	Text             string            `json:"text,omitempty" jsonschema:"Plain-text body. A forward gets the original message below it."`
	ForwardMessageID string            `json:"forward_message_id,omitempty" jsonschema:"ID of a message to forward (give to as well): its text and attachments are included."`
	From             string            `json:"from,omitempty" jsonschema:"Address to send from: one of the account's send-as addresses (send_as in inbox_list_accounts). Default: the account's default address."`
	Signature        *bool             `json:"signature,omitempty" jsonschema:"Add the sender's signature (as set in the mail app) below text. Default true."`
	Attachments      []AttachmentInput `json:"attachments,omitempty" jsonschema:"Local files to attach, up to 25 MB together."`
}

// ReplyInput makes a draft a reply. Plain replies are sent with
// inbox_reply; a reply draft also lets the user review it and lets to, cc,
// subject, from and signature differ from the defaults.
type ReplyInput struct {
	ReplyToMessageID string `json:"reply_to_message_id,omitempty" jsonschema:"ID of a message to reply to (from inbox_get_messages or a search): the draft joins its thread with threading headers, Re: and the original subject, the original quoted below text, and the sender as To, unless to, cc or subject are given."`
	ReplyAll         bool   `json:"reply_all,omitempty" jsonschema:"With reply_to_message_id: address everyone on the original message, not only its sender."`
	Quote            *bool  `json:"quote,omitempty" jsonschema:"With reply_to_message_id: quote the original below text. Default true."`
}

// SendMessageInput is the input of <network>_send_message.
type SendMessageInput struct {
	ComposeInput
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"Optional unique key for this send (e.g. a UUID). Retrying with the same key returns the original message instead of sending it again."`
}

// SendDraftOutput is the output of <network>_send_draft.
type SendDraftOutput struct {
	Message MessageInfo `json:"message" jsonschema:"The sent message as stored in the index."`
}

// SendMessageOutput is the output of <network>_send_message.
type SendMessageOutput struct {
	SendDraftOutput
	Duplicate bool `json:"duplicate" jsonschema:"True if idempotency_key matched an earlier send, so nothing new was sent and message is the original."`
}

// CreateDraftInput is the input of <network>_create_draft.
type CreateDraftInput struct {
	ComposeInput
	ReplyInput
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"Optional unique key for this draft (e.g. a UUID). Retrying with the same key returns the draft made the first time instead of making another."`
}

// DraftOutput is the output of <network>_update_draft.
type DraftOutput struct {
	Draft MessageInfo `json:"draft" jsonschema:"The draft as stored in the index; its id is the message_id the other draft tools take."`
}

// CreateDraftOutput is the output of <network>_create_draft.
type CreateDraftOutput struct {
	DraftOutput
	Duplicate bool `json:"duplicate" jsonschema:"True if idempotency_key matched an earlier call, so nothing new was made and draft is the original."`
}

// DeleteDraftOutput is the output of <network>_delete_draft.
type DeleteDraftOutput struct {
	Deleted MessageInfo `json:"deleted" jsonschema:"The draft as it was before it was deleted."`
}

// UpdateDraftInput is the input of <network>_update_draft.
type UpdateDraftInput struct {
	MessageID   string            `json:"message_id" jsonschema:"ID of the draft's message (a message with label DRAFT)."`
	To          []string          `json:"to,omitempty" jsonschema:"New To recipients; omit to keep, [] to clear."`
	Cc          []string          `json:"cc,omitempty" jsonschema:"New Cc recipients; omit to keep, [] to clear."`
	Bcc         []string          `json:"bcc,omitempty" jsonschema:"New Bcc recipients; omit to keep, [] to clear."`
	Subject     *string           `json:"subject,omitempty" jsonschema:"New subject; omit to keep."`
	Text        *string           `json:"text,omitempty" jsonschema:"New plain-text body, replacing the whole body (quotes included); omit to keep. The signature is added again unless text already has it or signature=false."`
	From        string            `json:"from,omitempty" jsonschema:"New address to send from (one of send_as in inbox_list_accounts); omit to keep."`
	Signature   *bool             `json:"signature,omitempty" jsonschema:"With text: add the sender's signature below it. Default true."`
	Attachments []AttachmentInput `json:"attachments,omitempty" jsonschema:"New attachments, replacing the draft's; omit to keep, [] to remove all."`
}

// DraftRefInput names a draft.
type DraftRefInput struct {
	MessageID string `json:"message_id" jsonschema:"ID of the draft's message (a message with label DRAFT)."`
}

// UpdateMessagesInput is the input of <network>_update_messages.
type UpdateMessagesInput struct {
	IDs          []string `json:"ids" jsonschema:"Thread IDs (change every message in the thread, as the mail app does) or message IDs, from a search, inbox_get_messages or inbox_get_updates."`
	Read         *bool    `json:"read,omitempty" jsonschema:"true marks as read, false as unread."`
	Starred      *bool    `json:"starred,omitempty" jsonschema:"true stars, false unstars."`
	Archived     *bool    `json:"archived,omitempty" jsonschema:"true archives (removes from the inbox), false moves back to the inbox."`
	Trashed      *bool    `json:"trashed,omitempty" jsonschema:"true moves to the trash (emptied by the provider after 30 days), false restores from it."`
	Spam         *bool    `json:"spam,omitempty" jsonschema:"true reports as spam, false moves out of spam back to the inbox."`
	AddLabels    []string `json:"add_labels,omitempty" jsonschema:"Labels to add, by name or ID."`
	RemoveLabels []string `json:"remove_labels,omitempty" jsonschema:"Labels to remove, by name or ID."`
}

// UpdatedInfo is a changed thread or message in update_messages output.
type UpdatedInfo struct {
	ID      string   `json:"id" jsonschema:"The thread or message ID as given."`
	Labels  []string `json:"labels" jsonschema:"Its labels by name now (empty if it is not in the local index)."`
	Unread  bool     `json:"unread" jsonschema:"True if it (any message of the thread) is unread."`
	Starred bool     `json:"starred" jsonschema:"True if it (any message of the thread) is starred."`
}

// UpdateMessagesOutput is the output of <network>_update_messages.
type UpdateMessagesOutput struct {
	Updated []UpdatedInfo `json:"updated" jsonschema:"The threads and messages that were changed."`
	Failed  []string      `json:"failed" jsonschema:"Those that could not be changed, as '<ID>: <reason>'."`
}

// CreateLabelInput is the input of <network>_create_label.
type CreateLabelInput struct {
	Account string `json:"account,omitempty" jsonschema:"Account to create the label in (alias or email address). Needed when several accounts are set up."`
	Name    string `json:"name" jsonschema:"Label name as shown in the mail app; nest it under another label with /, e.g. Clients/Acme."`
}

// CreateLabelOutput is the output of <network>_create_label.
type CreateLabelOutput struct {
	Label LabelInfo `json:"label" jsonschema:"The new label; add_labels takes its name or ID."`
}

// UnsubscribeInput is the input of <network>_unsubscribe.
type UnsubscribeInput struct {
	MessageID string `json:"message_id" jsonschema:"ID of a message from the mailing list or sender to unsubscribe from."`
}

// Unsubscribe methods.
const (
	UnsubscribeOneClick = "one_click"
	UnsubscribeEmail    = "email"
	UnsubscribeLink     = "link"
)

// UnsubscribeOutput is the output of <network>_unsubscribe.
type UnsubscribeOutput struct {
	Method  string       `json:"method" jsonschema:"one_click: the sender's one-click unsubscribe was called, done; email: the unsubscribe email was sent; link: the sender only offers a web page, which the user must open (url)."`
	URL     string       `json:"url,omitempty" jsonschema:"The unsubscribe URL that was called or must be opened."`
	Message *MessageInfo `json:"message,omitempty" jsonschema:"The unsubscribe email sent, for method email."`
}

// --- tool definitions ---

// WriteOperations returns the shared write operations for an email network.
func WriteOperations(c *ToolsConfig, wc *WriteConfig, writers ...MailWriter) []api.Operation {
	idHelp := fmt.Sprintf("IDs look like %[1]s:<account>/<thread>/<message>. ", c.Network)
	live := fmt.Sprintf("The change is made in %s right away and shows on the user's devices; Middlebird's index is updated with the result. ", c.Title)
	compose := "Write a new email (to, subject, text) or a forward (forward_message_id with to; the original's text and attachments are included), with local files as attachments. "
	draftRef := api.Schema[DraftRefInput](api.Required("message_id"))
	composeSchema := func(s *jsonschema.Schema) {
		if a := s.Properties["attachments"]; a != nil && a.Items != nil {
			api.Required("path")(a.Items)
		}
		if s.Properties["quote"] != nil {
			api.Default("quote", true)(s)
		}
		api.Default("signature", true)(s)
	}
	return []api.Operation{
		api.New(api.Spec{
			Name:        c.name("send_message"),
			Route:       c.route("POST", "/messages"),
			Title:       "Send email",
			Description: "Sends new mail from the selected account. An omitted account, bare alias or email address uses Gmail, which supports forwards, files, send-as and signatures, and returns the indexed message. For Outlook select outlook:<alias>, supply a unique idempotency_key and plain text; Graph returns accepted while processing. An uncertain submission must be checked in Sent Items before sending again. Only send the email the user approved. Use inbox_reply to answer an existing message.",
			Effect:      api.Write(false, false),
			Input: api.Schema[SendMessageInput](func(s *jsonschema.Schema) {
				composeSchema(s)
				s.Properties["signature"].Default = nil // Gmail applies its own default; other providers may reject this field.
				api.Describe("account", "Mailbox to send from. Omit, use a bare alias or an email address for Gmail; use outlook:<alias> for Outlook.")(s)
				api.Describe("idempotency_key", "Unique key for safe retries; required for Outlook. Reuse it with the same input.")(s)
			}),
			Scope: ScopeSend,
		}, func(ctx context.Context, in SendMessageInput) (Submission, string, error) {
			return c.submitMail(ctx, wc, writers, in)
		}),

		api.New(api.Spec{
			Name:  c.name("create_draft"),
			Route: c.route("POST", "/drafts"),
			Title: "Create a " + c.Title + " draft",
			Description: fmt.Sprintf("Saves an email as a draft in the user's %s account without sending it; the user can review and send it from their mail app, or you can with %s. ", c.Title, c.name("send_draft")) +
				compose + "A draft can also be a reply (reply_to_message_id, optionally reply_all; the original is quoted unless quote=false). Recipients are optional for drafts. Pass an idempotency_key to make retries safe. " + live + idHelp,
			Effect: api.Write(false, false),
			Input:  api.Schema[CreateDraftInput](composeSchema),
			Scope:  ScopeWrite,
		}, func(ctx context.Context, in CreateDraftInput) (CreateDraftOutput, string, error) {
			return c.createDraft(ctx, wc, in)
		}),

		api.New(api.Spec{
			Name:  c.name("update_draft"),
			Route: c.route("PATCH", "/drafts/{message_id}"),
			Title: "Update a " + c.Title + " draft",
			Description: "Changes a draft's recipients, subject, text or attachments. Only the fields given change; text replaces the whole body. " +
				"The draft keeps its thread but gets a new message ID, which is returned. " + live + idHelp,
			Effect: api.Write(true, true),
			Input: api.Schema[UpdateDraftInput](func(s *jsonschema.Schema) {
				api.Required("message_id")(s)
				if a := s.Properties["attachments"]; a != nil && a.Items != nil {
					api.Required("path")(a.Items)
				}
			}),
			Scope: ScopeWrite,
		}, func(ctx context.Context, in UpdateDraftInput) (DraftOutput, string, error) {
			return c.updateDraft(ctx, wc, in)
		}),

		api.New(api.Spec{
			Name:  c.name("delete_draft"),
			Route: c.route("DELETE", "/drafts/{message_id}"),
			Title: "Delete a " + c.Title + " draft",
			Description: "Deletes a draft for good (drafts do not go to the trash). Only delete when the user asked for it. Returns the draft as it was. " +
				"Sent mail and other messages are not drafts; move those to the trash with " + c.name("update_messages") + ". " + idHelp,
			Effect: api.Write(true, true),
			Input:  draftRef,
			Scope:  ScopeWrite,
		}, func(ctx context.Context, in DraftRefInput) (DeleteDraftOutput, string, error) {
			return c.deleteDraft(ctx, wc, in)
		}),

		api.New(api.Spec{
			Name:  c.name("send_draft"),
			Route: c.route("POST", "/drafts/{message_id}/send"),
			Title: "Send a " + c.Title + " draft",
			Description: "Sends a draft as it is, as a real email from the user's account. Recipients get it immediately and it cannot be unsent through Middlebird, " +
				"so only send a draft the user approved. Returns the sent message, which is also added to the local index right away. " + idHelp,
			Effect: api.Write(false, false),
			Input:  draftRef,
			Scope:  ScopeSend,
		}, func(ctx context.Context, in DraftRefInput) (SendDraftOutput, string, error) {
			return c.sendDraft(ctx, wc, in)
		}),

		api.New(api.Spec{
			Name:        c.name("update_messages"),
			Route:       c.route("PATCH", "/messages"),
			Title:       "Update email threads and messages",
			Description: "Changes up to 100 message or thread IDs from one mail provider. Gmail supports read, star, archive, trash, spam and labels. Outlook supports read or unread on an indexed message or on the indexed members of a thread. Use one Outlook account per call. Changes require the target provider's write scope; email:write also grants Gmail. Per-target results appear in updated and failed.",
			Effect:      api.Write(true, true),
			Input:       api.Schema[UpdateMessagesInput](api.Items("ids", 1, 100)),
			Scope:       ScopeWrite,
		}, func(ctx context.Context, in UpdateMessagesInput) (UpdateMessagesOutput, string, error) {
			return c.updateMail(ctx, wc, writers, in)
		}),

		api.New(api.Spec{
			Name:  c.name("create_label"),
			Route: c.route("POST", "/labels"),
			Title: "Create email label",
			Description: "Creates a label in one account, to file mail under with add_labels in " + c.name("update_messages") + ". Nest it with /, e.g. Clients/Acme (the parent is made too when missing). " +
				"Fails if a label of that name exists; see " + c.name("list_labels") + ". " + live,
			Effect: api.Write(false, false),
			Input:  api.Schema[CreateLabelInput](api.Required("name")),
			Scope:  ScopeWrite,
		}, func(ctx context.Context, in CreateLabelInput) (CreateLabelOutput, string, error) {
			return c.createLabel(ctx, wc, in)
		}),

		api.New(api.Spec{
			Name:  c.name("unsubscribe"),
			Route: c.route("POST", "/messages/{message_id}/unsubscribe"),
			Title: "Unsubscribe from mailing list",
			Description: "Unsubscribes the user from the mailing list or sender of a message, the way the mail app's Unsubscribe button does, using the message's List-Unsubscribe header: " +
				"the sender's one-click unsubscribe (RFC 8058) when offered, else the unsubscribe email it names, sent from the user's account. " +
				"When the sender only offers a web page, nothing is done and its url is returned for the user to open. " +
				"Fails when the message has no unsubscribe option. Only unsubscribe when the user asked for it. " + idHelp,
			Effect: api.Write(false, true),
			Input:  api.Schema[UnsubscribeInput](api.Required("message_id")),
			Scope:  ScopeSend,
		}, func(ctx context.Context, in UnsubscribeInput) (UnsubscribeOutput, string, error) {
			return c.unsubscribe(ctx, wc, in)
		}),
	}
}

// --- composing ---

// composed is a checked email ready to render.
type composed struct {
	account Account
	out     Outgoing
	thread  string // native thread ID of a reply
}

func (c *ToolsConfig) compose(ctx context.Context, wc *WriteConfig, in ComposeInput, re ReplyInput, draft bool) (composed, error) {
	var r composed
	to, err := ParseRecipients("to", in.To)
	if err != nil {
		return r, err
	}
	cc, err := ParseRecipients("cc", in.Cc)
	if err != nil {
		return r, err
	}
	bcc, err := ParseRecipients("bcc", in.Bcc)
	if err != nil {
		return r, err
	}
	r.out = Outgoing{To: to, Cc: cc, Bcc: bcc, Subject: strings.TrimSpace(in.Subject)}
	body := Body{Text: in.Text}

	if re.ReplyToMessageID != "" && in.ForwardMessageID != "" {
		return r, api.Invalid("give reply_to_message_id or forward_message_id, not both")
	}
	if re.ReplyAll && re.ReplyToMessageID == "" {
		return r, api.Invalid("reply_all needs reply_to_message_id")
	}
	switch {
	case re.ReplyToMessageID != "":
		a, p, orig, err := c.lookupMessage(ctx, "reply_to_message_id", re.ReplyToMessageID)
		if err != nil {
			return r, err
		}
		r.account, r.thread = a, p.Thread
		dto, dcc, subject, irt, refs := ReplyHeaders(orig, c.Store.ownAddresses(ctx, a), re.ReplyAll)
		if in.To == nil {
			r.out.To = dto
		}
		if in.Cc == nil {
			r.out.Cc = dcc
		}
		r.out.Subject = cmp.Or(r.out.Subject, subject)
		r.out.InReplyTo, r.out.References = irt, refs
		if re.Quote == nil || *re.Quote {
			body.Reply = &orig
		}
	case in.ForwardMessageID != "":
		a, p, orig, err := c.lookupMessage(ctx, "forward_message_id", in.ForwardMessageID)
		if err != nil {
			return r, err
		}
		r.account = a
		r.out.Subject = cmp.Or(r.out.Subject, prefixSubject("Fwd:", orig.Subject))
		body.Forward = &orig
		if slices.ContainsFunc(orig.Attachments, func(at Attachment) bool { return !at.Inline }) {
			parsed, err := c.rawSource(ctx, a, p.Message)
			if err != nil {
				return r, err
			}
			r.out.Attachments = parsed.Attachments
		}
	default:
		if in.Account == "" {
			if r.account, err = c.account(ctx, ""); err != nil {
				return r, err
			}
		}
	}
	if in.Account != "" {
		a, err := c.resolveAccount(ctx, in.Account)
		if err != nil {
			return r, err
		}
		if r.account.ID != "" && a.ID != r.account.ID {
			return r, api.Invalid("account %q is not the account of the original message (%s); replies and forwards are written from it", in.Account, r.account.Alias)
		}
		r.account = a
	}
	id, err := c.identity(ctx, r.account, in.From)
	if err != nil {
		return r, err
	}
	r.out.From = fromHeader(r.account, id)
	if in.Signature == nil || *in.Signature {
		body.SignatureHTML = id.SignatureHTML
	}
	r.out.Text, r.out.HTML = body.Render()
	files, err := wc.attach(in.Attachments)
	if err != nil {
		return r, err
	}
	r.out.Attachments = append(r.out.Attachments, files...)
	if err := wc.checkSize(r.out.Attachments); err != nil {
		return r, err
	}
	if !draft {
		if len(r.out.To)+len(r.out.Cc)+len(r.out.Bcc) == 0 {
			return r, api.Invalid("no recipients: give to (or cc/bcc)")
		}
		if r.out.Subject == "" && strings.TrimSpace(r.out.Text) == "" && len(r.out.Attachments) == 0 {
			return r, api.Invalid("nothing to send: give a subject, text or attachments")
		}
	}
	return r, nil
}

// identity picks the address to send from: from (an alias), else the
// account's default. Accounts whose aliases are not known yet send from
// their own address, which the provider fills in.
func (c *ToolsConfig) identity(ctx context.Context, a Account, from string) (Identity, error) {
	ids, err := c.Store.Identities(ctx, a.ID)
	if err != nil {
		return Identity{}, err
	}
	from = strings.TrimSpace(from)
	if from == "" {
		if len(ids) > 0 {
			return ids[0], nil // the default sorts first
		}
		return Identity{}, nil
	}
	if addr, err := ParseRecipients("from", []string{from}); err == nil && len(addr) == 1 {
		from = addr[0].Email
	}
	var names []string
	for _, id := range ids {
		if strings.EqualFold(id.Address, from) {
			return id, nil
		}
		names = append(names, id.Address)
	}
	if strings.EqualFold(from, a.Address) {
		return Identity{Address: a.Address}, nil
	}
	return Identity{}, api.Invalid("%s cannot send as %q; its addresses are: %s (see send_as in %s)", a.Alias, from, cmp.Or(strings.Join(names, ", "), a.Address), "inbox_list_accounts")
}

// fromHeader is the From of mail sent as id. The account's own address
// without a display name is left to the provider, which adds the name the
// user set in the mail app.
func fromHeader(a Account, id Identity) Address {
	if id.Name == "" && strings.EqualFold(id.Address, a.Address) {
		return Address{}
	}
	return Address{Name: id.Name, Email: id.Address}
}

// attach reads local files.
func (wc *WriteConfig) attach(in []AttachmentInput) ([]FilePart, error) {
	var out []FilePart
	for _, a := range in {
		f, err := connector.CheckLocalFile("attachments", a.Path, wc.ForbiddenDir, wc.MaxAttachmentBytes)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(f.Path) // #nosec G304 -- path validated by CheckLocalFile
		if err != nil {
			return nil, fmt.Errorf("attachment %q cannot be read: %w", a.Path, err)
		}
		out = append(out, FilePart{FileName: f.Name, MIMEType: f.MIMEType, Data: data})
	}
	return out, nil
}

func (wc *WriteConfig) checkSize(fs []FilePart) error {
	var n int64
	for _, f := range fs {
		n += int64(len(f.Data))
	}
	if n > wc.MaxAttachmentBytes {
		return api.Invalid("attachments are %d MB together; the limit is %d MB", n>>20, wc.MaxAttachmentBytes>>20)
	}
	return nil
}

// rawSource fetches and parses a message's raw source live.
func (c *ToolsConfig) rawSource(ctx context.Context, a Account, nativeID string) (Parsed, error) {
	ex, err := c.FetchExtras(ctx, a, nativeID, false, true)
	if err != nil {
		return Parsed{}, fmt.Errorf("fetching the message from %s failed: %w", c.Title, err)
	}
	return ParseRaw([]byte(ex.Raw))
}

// --- handlers ---

// earlier returns the message an idempotency key recorded, if any.
func (c *ToolsConfig) earlier(ctx context.Context, kind, key string) (Message, bool) {
	if key == "" {
		return Message{}, false
	}
	id, _ := c.Store.Meta(ctx, messaging.IdempotencyMetaKey(kind, c.Network, key))
	if id == "" {
		return Message{}, false
	}
	m, err := c.Store.GetMessage(ctx, id)
	// A draft replaced by update_draft (or deleted) no longer counts.
	return m, err == nil && !m.Deleted
}

// index stores a message the provider returned, replacing replaced (a
// draft's old message) when its ID changed, and records the idempotency
// key. It returns the message as stored.
func (c *ToolsConfig) index(ctx context.Context, m Message, replaced, kind, key string) (Message, error) {
	err := c.Store.Batch(ctx, func(b *Batch) error {
		if replaced != "" && replaced != m.ID {
			if _, err := b.DeleteMessage(ctx, replaced); err != nil {
				return err
			}
		}
		if _, err := b.PutMessage(ctx, m); err != nil {
			return err
		}
		if key != "" {
			_ = b.b.SetMeta(ctx, messaging.IdempotencyMetaKey(kind, c.Network, key), m.ID)
		}
		return nil
	})
	if err != nil {
		return m, fmt.Errorf("%s accepted it (id %s) but it could not be indexed: %w", c.Title, m.ID, err)
	}
	if stored, err := c.Store.GetMessage(ctx, m.ID); err == nil {
		m = stored
	}
	return m, nil
}

func (c *ToolsConfig) info(ctx context.Context, m Message) MessageInfo {
	return messageInfo(c.Store.namer(ctx), m, false, 8000)
}

func recipientsOf(m MessageInfo) string {
	return cmp.Or(strings.Join(slices.Concat(m.To, m.Cc, m.Bcc), ", "), "no recipients")
}

// sendMessage sends in (a reply to re.ReplyToMessageID if set, which only
// inbox_reply does) and reports the sent message with a one-line summary.
func (c *ToolsConfig) sendMessage(ctx context.Context, wc *WriteConfig, in SendMessageInput, re ReplyInput) (SendMessageOutput, string, error) {
	if err := c.Ready(); err != nil {
		return SendMessageOutput{}, "", err
	}
	if m, ok := c.earlier(ctx, "send", in.IdempotencyKey); ok {
		out := SendMessageOutput{Message: c.info(ctx, m), Duplicate: true}
		return out, "Not sent again: idempotency_key matches message " + m.ID + " sent at " + out.Message.Date + ".", nil
	}
	r, err := c.compose(ctx, wc, in.ComposeInput, re, false)
	if err != nil {
		return SendMessageOutput{}, "", err
	}
	sent, err := wc.Mailer.Send(ctx, r.account, r.out.RFC822(wc.now()), r.thread)
	if err != nil {
		return SendMessageOutput{}, "", fmt.Errorf("%s did not accept the email: %w", c.Title, err)
	}
	if sent, err = c.index(ctx, sent, "", "send", in.IdempotencyKey); err != nil {
		return SendMessageOutput{}, "", err
	}
	out := SendMessageOutput{Message: c.info(ctx, sent)}
	return out, fmt.Sprintf("Sent %q to %s at %s. Message ID: %s", out.Message.Subject, recipientsOf(out.Message), out.Message.Date, sent.ID), nil
}

func (c *ToolsConfig) createDraft(ctx context.Context, wc *WriteConfig, in CreateDraftInput) (CreateDraftOutput, string, error) {
	if err := c.Ready(); err != nil {
		return CreateDraftOutput{}, "", err
	}
	if m, ok := c.earlier(ctx, "draft", in.IdempotencyKey); ok {
		out := CreateDraftOutput{DraftOutput: DraftOutput{Draft: c.info(ctx, m)}, Duplicate: true}
		return out, connector.Text("Not created again: idempotency_key matches draft " + m.ID + "."), nil
	}
	r, err := c.compose(ctx, wc, in.ComposeInput, in.ReplyInput, true)
	if err != nil {
		return CreateDraftOutput{}, "", err
	}
	d, err := wc.Mailer.CreateDraft(ctx, r.account, r.out.RFC822(wc.now()), r.thread)
	if err != nil {
		return CreateDraftOutput{}, "", fmt.Errorf("%s did not accept the draft: %w", c.Title, err)
	}
	if d, err = c.index(ctx, d, "", "draft", in.IdempotencyKey); err != nil {
		return CreateDraftOutput{}, "", err
	}
	out := CreateDraftOutput{DraftOutput: DraftOutput{Draft: c.info(ctx, d)}}
	return out, connector.Text(fmt.Sprintf("Saved draft %q to %s. Draft message ID: %s", out.Draft.Subject, recipientsOf(out.Draft), d.ID)), nil
}

// draft finds a draft by its message ID.
func (c *ToolsConfig) draft(ctx context.Context, id string) (Account, ParsedID, Message, error) {
	a, p, m, err := c.lookupMessage(ctx, "message_id", id)
	if err == nil && !slices.Contains(m.Labels, LabelDraft) {
		err = api.Invalid("message %q is not a draft (it has no DRAFT label)", id)
	}
	return a, p, m, err
}

func (c *ToolsConfig) updateDraft(ctx context.Context, wc *WriteConfig, in UpdateDraftInput) (DraftOutput, string, error) {
	if err := c.Ready(); err != nil {
		return DraftOutput{}, "", err
	}
	a, p, m, err := c.draft(ctx, in.MessageID)
	if err != nil {
		return DraftOutput{}, "", err
	}
	cur, err := c.rawSource(ctx, a, p.Message)
	if err != nil {
		return DraftOutput{}, "", err
	}
	h := cur.Header
	out := Outgoing{
		To: ParseAddresses(h.Get("To")), Cc: ParseAddresses(h.Get("Cc")), Bcc: ParseAddresses(h.Get("Bcc")),
		Subject: DecodeHeader(h.Get("Subject")), Text: cmp.Or(cur.Text, m.Body), HTML: cur.HTML,
		InReplyTo: h.Get("In-Reply-To"), References: h.Get("References"), Attachments: cur.Attachments,
	}
	for _, f := range []struct {
		name string
		in   []string
		dst  *[]Address
	}{{"to", in.To, &out.To}, {"cc", in.Cc, &out.Cc}, {"bcc", in.Bcc, &out.Bcc}} {
		if f.in != nil {
			if *f.dst, err = ParseRecipients(f.name, f.in); err != nil {
				return DraftOutput{}, "", err
			}
		}
	}
	if in.Subject != nil {
		out.Subject = strings.TrimSpace(*in.Subject)
	}
	if from := ParseAddresses(h.Get("From")); len(from) > 0 {
		out.From = from[0]
	}
	if in.From != "" || in.Text != nil {
		id, err := c.identity(ctx, a, cmp.Or(in.From, out.From.Email))
		if err != nil {
			return DraftOutput{}, "", err
		}
		if id.Address != "" {
			out.From = fromHeader(a, id)
		}
		if in.Text != nil {
			body := Body{Text: *in.Text}
			if in.Signature == nil || *in.Signature {
				body.SignatureHTML = id.SignatureHTML
			}
			out.Text, out.HTML = body.Render()
		}
	}
	if in.Attachments != nil {
		if out.Attachments, err = wc.attach(in.Attachments); err != nil {
			return DraftOutput{}, "", err
		}
	}
	if err := wc.checkSize(out.Attachments); err != nil {
		return DraftOutput{}, "", err
	}
	d, err := wc.Mailer.UpdateDraft(ctx, a, p.Message, out.RFC822(wc.now()), p.Thread)
	if err != nil {
		return DraftOutput{}, "", fmt.Errorf("%s did not accept the draft: %w", c.Title, err)
	}
	if d, err = c.index(ctx, d, m.ID, "", ""); err != nil {
		return DraftOutput{}, "", err
	}
	res := DraftOutput{Draft: c.info(ctx, d)}
	return res, connector.Text(fmt.Sprintf("Updated draft %q to %s. New draft message ID: %s", res.Draft.Subject, recipientsOf(res.Draft), d.ID)), nil
}

func (c *ToolsConfig) deleteDraft(ctx context.Context, wc *WriteConfig, in DraftRefInput) (DeleteDraftOutput, string, error) {
	if err := c.Ready(); err != nil {
		return DeleteDraftOutput{}, "", err
	}
	a, p, m, err := c.draft(ctx, in.MessageID)
	if err != nil {
		return DeleteDraftOutput{}, "", err
	}
	out := DeleteDraftOutput{Deleted: c.info(ctx, m)}
	if err := wc.Mailer.DeleteDraft(ctx, a, p.Message); err != nil {
		return DeleteDraftOutput{}, "", fmt.Errorf("%s did not delete the draft: %w", c.Title, err)
	}
	_, _ = c.Store.DeleteMessage(ctx, m.ID)
	return out, connector.Text(fmt.Sprintf("Deleted draft %q (%s).", out.Deleted.Subject, m.ID)), nil
}

func (c *ToolsConfig) sendDraft(ctx context.Context, wc *WriteConfig, in DraftRefInput) (SendDraftOutput, string, error) {
	if err := c.Ready(); err != nil {
		return SendDraftOutput{}, "", err
	}
	a, p, m, err := c.draft(ctx, in.MessageID)
	if err != nil {
		return SendDraftOutput{}, "", err
	}
	sent, err := wc.Mailer.SendDraft(ctx, a, p.Message)
	if err != nil {
		return SendDraftOutput{}, "", fmt.Errorf("%s did not send the draft: %w", c.Title, err)
	}
	if sent, err = c.index(ctx, sent, m.ID, "", ""); err != nil {
		return SendDraftOutput{}, "", err
	}
	out := SendDraftOutput{Message: c.info(ctx, sent)}
	return out, connector.Text(fmt.Sprintf("Sent %q to %s at %s. Message ID: %s", out.Message.Subject, recipientsOf(out.Message), out.Message.Date, sent.ID)), nil
}

// labelChange turns the requested changes into native labels for one
// account.
func (c *ToolsConfig) labelChange(ctx context.Context, accountID string, in UpdateMessagesInput) (LabelChange, error) {
	var ch LabelChange
	set := func(on *bool, label string, whenTrue bool) {
		if on == nil {
			return
		}
		if *on == whenTrue {
			ch.Add = append(ch.Add, label)
		} else {
			ch.Remove = append(ch.Remove, label)
		}
	}
	set(in.Read, LabelUnread, false)
	set(in.Starred, LabelStarred, true)
	set(in.Archived, LabelInbox, false)
	set(in.Spam, LabelSpam, true)
	set(in.Spam, LabelInbox, false) // out of spam means back to the inbox
	for _, l := range in.AddLabels {
		ids, err := c.resolveLabel(ctx, accountID, l)
		if err != nil {
			return ch, err
		}
		ch.Add = append(ch.Add, ids...)
	}
	for _, l := range in.RemoveLabels {
		ids, err := c.resolveLabel(ctx, accountID, l)
		if err != nil {
			return ch, err
		}
		ch.Remove = append(ch.Remove, ids...)
	}
	for _, l := range ch.Add {
		if slices.Contains(ch.Remove, l) {
			return ch, api.Invalid("label %s would be both added and removed", l)
		}
	}
	ch.Trash = in.Trashed
	return ch, nil
}

func (c *ToolsConfig) updateMessages(ctx context.Context, wc *WriteConfig, in UpdateMessagesInput) (UpdateMessagesOutput, string, error) {
	if err := c.Ready(); err != nil {
		return UpdateMessagesOutput{}, "", err
	}
	if in.Read == nil && in.Starred == nil && in.Archived == nil && in.Trashed == nil && in.Spam == nil && len(in.AddLabels) == 0 && len(in.RemoveLabels) == 0 {
		return UpdateMessagesOutput{}, "", api.Invalid("nothing to change: give read, starred, archived, trashed, spam, add_labels or remove_labels")
	}
	out := UpdateMessagesOutput{Updated: []UpdatedInfo{}, Failed: []string{}}
	n := c.Store.namer(ctx)
	for _, id := range slices.Compact(slices.Clone(in.IDs)) {
		u, err := c.updateOne(ctx, wc, n, id, in)
		if err != nil {
			out.Failed = append(out.Failed, id+": "+err.Error())
			continue
		}
		out.Updated = append(out.Updated, u)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Updated %d, failed %d.\n", len(out.Updated), len(out.Failed))
	for _, u := range out.Updated {
		fmt.Fprintf(&b, "- %s: %s\n", u.ID, strings.Join(u.Labels, ", "))
	}
	for _, f := range out.Failed {
		fmt.Fprintf(&b, "- failed %s\n", f)
	}
	return out, connector.Text(b.String()), nil
}

func (c *ToolsConfig) updateOne(ctx context.Context, wc *WriteConfig, n *labelNamer, id string, in UpdateMessagesInput) (UpdatedInfo, error) {
	p, err := ParseID(id)
	if err != nil || p.Network != c.Network || p.Thread == "" {
		return UpdatedInfo{}, api.Invalid("not a %s thread or message ID (%s:<account>/<thread>[/<message>])", c.Title, c.Network)
	}
	a, err := c.accountByID(ctx, p.AccountID())
	if err != nil {
		return UpdatedInfo{}, api.NotFound("account %q is not set up", p.Alias)
	}
	ch, err := c.labelChange(ctx, a.ID, in)
	if err != nil {
		return UpdatedInfo{}, err
	}
	if err := wc.Mailer.Modify(ctx, a, p, ch); err != nil {
		return UpdatedInfo{}, fmt.Errorf("%s refused: %w", c.Title, err)
	}
	// Mirror the change into the index now; the next sync confirms it.
	add, remove := slices.Clone(ch.Add), slices.Clone(ch.Remove)
	if ch.Trash != nil && *ch.Trash {
		add = append(add, LabelTrash)
	} else if ch.Trash != nil {
		remove = append(remove, LabelTrash)
	}
	ids := []string{id}
	if p.Message == "" {
		ids = nil
		msgs, _ := c.Store.ThreadMessages(ctx, id)
		for _, m := range msgs {
			ids = append(ids, m.ID)
		}
	}
	_ = c.Store.Batch(ctx, func(b *Batch) error {
		for _, mid := range ids {
			if _, err := b.ModifyLabels(ctx, mid, add, remove); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		return nil
	})
	u := UpdatedInfo{ID: id, Labels: []string{}}
	if p.Message == "" {
		if t, err := c.Store.GetThread(ctx, id); err == nil {
			u.Labels, u.Unread, u.Starred = n.names(a.ID, nonNil(t.Labels)), t.UnreadCount > 0, t.Starred
		}
	} else if m, err := c.Store.GetMessage(ctx, id); err == nil {
		u.Labels, u.Unread, u.Starred = n.names(a.ID, nonNil(m.Labels)), m.Unread, m.Starred
	}
	return u, nil
}

// account resolves an account reference, or the only account when ref is
// empty.
func (c *ToolsConfig) account(ctx context.Context, ref string) (Account, error) {
	if ref != "" {
		return c.resolveAccount(ctx, ref)
	}
	as, err := c.accounts(ctx)
	if err != nil {
		return Account{}, err
	}
	if len(as) > 1 {
		return Account{}, api.Invalid("several accounts are set up; pass account (one of: %s)", aliasList(as))
	}
	return as[0], nil
}

func (c *ToolsConfig) createLabel(ctx context.Context, wc *WriteConfig, in CreateLabelInput) (CreateLabelOutput, string, error) {
	if err := c.Ready(); err != nil {
		return CreateLabelOutput{}, "", err
	}
	a, err := c.account(ctx, in.Account)
	if err != nil {
		return CreateLabelOutput{}, "", err
	}
	name := strings.Trim(strings.TrimSpace(in.Name), "/")
	if name == "" {
		return CreateLabelOutput{}, "", api.Invalid("name is empty")
	}
	if ids, err := c.resolveLabel(ctx, a.ID, name); err == nil {
		return CreateLabelOutput{}, "", api.Conflict("account %s already has label %q (%s)", a.Alias, name, ids[0])
	}
	l, err := wc.Mailer.CreateLabel(ctx, a, name)
	if err != nil {
		return CreateLabelOutput{}, "", fmt.Errorf("%s did not create the label: %w", c.Title, err)
	}
	if err := c.Store.PutLabel(ctx, a.ID, l); err != nil {
		return CreateLabelOutput{}, "", err
	}
	out := CreateLabelOutput{Label: LabelInfo{ID: l.NativeID, Name: l.Name, Type: l.Type, Account: a.Alias}}
	return out, connector.Text(fmt.Sprintf("Created label %q (%s) in %s.", l.Name, l.NativeID, a.Alias)), nil
}

// unsubscribeOptions reads a List-Unsubscribe header: its https and mailto
// URIs, and whether List-Unsubscribe-Post offers one-click.
func unsubscribeOptions(h Parsed) (web, mailto string, oneClick bool) {
	for _, part := range strings.Split(h.Header.Get("List-Unsubscribe"), ",") {
		u := strings.Trim(strings.TrimSpace(part), "<>")
		switch {
		case strings.HasPrefix(strings.ToLower(u), "https://") && web == "":
			web = u
		case strings.HasPrefix(strings.ToLower(u), "mailto:") && mailto == "":
			mailto = u
		}
	}
	oneClick = strings.Contains(strings.ToLower(h.Header.Get("List-Unsubscribe-Post")), "list-unsubscribe=one-click")
	return web, mailto, oneClick
}

func (c *ToolsConfig) unsubscribe(ctx context.Context, wc *WriteConfig, in UnsubscribeInput) (UnsubscribeOutput, string, error) {
	if err := c.Ready(); err != nil {
		return UnsubscribeOutput{}, "", err
	}
	a, p, _, err := c.lookupMessage(ctx, "message_id", in.MessageID)
	if err != nil {
		return UnsubscribeOutput{}, "", err
	}
	src, err := c.rawSource(ctx, a, p.Message)
	if err != nil {
		return UnsubscribeOutput{}, "", err
	}
	web, mailto, oneClick := unsubscribeOptions(src)
	switch {
	case web != "" && oneClick:
		if err := wc.postOneClick(ctx, web); err != nil {
			return UnsubscribeOutput{}, "", err
		}
		out := UnsubscribeOutput{Method: UnsubscribeOneClick, URL: web}
		return out, connector.Text("Unsubscribed with the sender's one-click unsubscribe (" + web + ")."), nil
	case mailto != "":
		u, err := url.Parse(mailto)
		if err != nil {
			return UnsubscribeOutput{}, "", api.Precondition("the unsubscribe address %q is malformed", mailto)
		}
		to, err := ParseRecipients("List-Unsubscribe", []string{u.Opaque})
		if err != nil || len(to) == 0 {
			return UnsubscribeOutput{}, "", api.Precondition("the unsubscribe address %q is malformed", mailto)
		}
		q := u.Query()
		o := Outgoing{To: to, Subject: cmp.Or(q.Get("subject"), "unsubscribe"), Text: cmp.Or(q.Get("body"), "unsubscribe")}
		sent, err := wc.Mailer.Send(ctx, a, o.RFC822(wc.now()), "")
		if err != nil {
			return UnsubscribeOutput{}, "", fmt.Errorf("%s did not send the unsubscribe email: %w", c.Title, err)
		}
		if sent, err = c.index(ctx, sent, "", "", ""); err != nil {
			return UnsubscribeOutput{}, "", err
		}
		mi := c.info(ctx, sent)
		out := UnsubscribeOutput{Method: UnsubscribeEmail, URL: mailto, Message: &mi}
		return out, connector.Text("Sent the unsubscribe email to " + recipientsOf(mi) + ". Message ID: " + sent.ID), nil
	case web != "":
		out := UnsubscribeOutput{Method: UnsubscribeLink, URL: web}
		return out, connector.Text("Not unsubscribed yet: the sender only offers a web page. Ask the user to open " + web), nil
	}
	return UnsubscribeOutput{}, "", api.Precondition("this message has no unsubscribe option (no List-Unsubscribe header with an https or mailto address)")
}

// postOneClick calls an RFC 8058 one-click unsubscribe URL.
func (wc *WriteConfig) postOneClick(ctx context.Context, u string) error {
	hc := wc.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		return api.Precondition("the unsubscribe URL %q is malformed", u)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("calling the sender's unsubscribe URL failed: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return api.Unavailable("the sender's unsubscribe URL answered %s; ask the user to unsubscribe at %s", resp.Status, u)
	}
	return nil
}
