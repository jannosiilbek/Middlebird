package attention

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

// --- wire types ---

// AttentionInfo is an attention in tool output.
type AttentionInfo struct { //nolint:revive // named like ReviewInfo and FilterInfo
	ID            string                       `json:"id" jsonschema:"Attention ID (at_…), for attention_get_attention and attention_update_attention."`
	Kind          string                       `json:"kind" jsonschema:"reply: someone waits for the user's answer or decision; act: something for the user to do, pay or send; info: worth knowing, with nothing to do."`
	Title         string                       `json:"title" jsonschema:"The ask or topic, in a few words."`
	Summary       string                       `json:"summary" jsonschema:"What it is about, in a sentence or two."`
	Why           string                       `json:"why" jsonschema:"Why it needs the user."`
	Urgency       int                          `json:"urgency" jsonschema:"How urgent, from 0 (whenever) to 3 (today)."`
	Urgent        bool                         `json:"urgent" jsonschema:"True when urgency is 2 or more, or it is overdue."`
	Due           string                       `json:"due,omitempty" jsonschema:"When it is due: YYYY-MM-DD for a day, or RFC 3339 for a time of day. Omitted when it has no due date."`
	Overdue       bool                         `json:"overdue" jsonschema:"True once its due day or time has passed."`
	Status        string                       `json:"status" jsonschema:"open: needs the user; snoozed: hidden until snoozed_until; done: dealt with; dismissed: the user said it needs nothing."`
	DoneReason    string                       `json:"done_reason,omitempty" jsonschema:"Why it is done: user (the user marked it done), agent (the attention agent closed it, see note) or tasked (it became the to-do task task_id)."`
	Note          string                       `json:"note,omitempty" jsonschema:"Why it was closed, in the words of whoever closed it."`
	SnoozedUntil  string                       `json:"snoozed_until,omitempty" jsonschema:"When a snoozed attention opens again, RFC 3339 in UTC."`
	TaskID        string                       `json:"task_id,omitempty" jsonschema:"The to-do task it became, for todo_get_task."`
	Person        *messaging.ContactRef        `json:"person,omitempty" jsonschema:"Who it is about: the sender of its newest incoming message, with their contact when linked. Omitted when it holds only the user's own messages."`
	Conversations []messaging.ConversationInfo `json:"conversations" jsonschema:"The conversations its messages are in, the most recent first; only those on networks your token may read."`
	Messages      []LinkInfo                   `json:"messages" jsonschema:"The messages that carry it (the ask, its follow-ups, the user's replies), oldest first."`
	LastMessageAt string                       `json:"last_message_at,omitempty" jsonschema:"When its newest incoming message was sent, RFC 3339 in UTC."`
	CreatedBy     string                       `json:"created_by" jsonschema:"agent (the attention agent) or user."`
	RunID         string                       `json:"run_id,omitempty" jsonschema:"The attention agent's run that created it, for agents_get_run: why it is here."`
	CreatedAt     string                       `json:"created_at" jsonschema:"When it was created, RFC 3339 in UTC."`
	UpdatedAt     string                       `json:"updated_at" jsonschema:"When it last changed, RFC 3339 in UTC."`
}

// LinkInfo is a message of an attention.
type LinkInfo struct {
	ID             string                 `json:"id" jsonschema:"The message's ID."`
	ConversationID string                 `json:"conversation_id" jsonschema:"The conversation it is in, for inbox_get_messages."`
	SenderID       string                 `json:"sender_id" jsonschema:"Handle ID of its sender."`
	FromMe         bool                   `json:"from_me" jsonschema:"True for the user's own message."`
	Time           string                 `json:"time" jsonschema:"When it was sent, RFC 3339 in UTC."`
	Message        *messaging.MessageInfo `json:"message,omitempty" jsonschema:"The message itself, where one attention is returned (not in lists), when your token may read its network and the index still holds it."`
}

// CountsInfo sums up attentions for a badge.
type CountsInfo struct {
	Open    int `json:"open" jsonschema:"Open attentions."`
	Urgent  int `json:"urgent" jsonschema:"Open ones with urgency 2 or more, or overdue."`
	Overdue int `json:"overdue" jsonschema:"Open ones past their due day or time."`
	Snoozed int `json:"snoozed" jsonschema:"Snoozed ones."`
	Waiting int `json:"waiting" jsonschema:"Messages the intake took that the attention agent has not reviewed yet: settling, queued or being reviewed."`
}

// ReviewInfo is the review of one message in tool output.
type ReviewInfo struct {
	MessageID      string                      `json:"message_id" jsonschema:"The message's ID."`
	ConversationID string                      `json:"conversation_id" jsonschema:"The conversation it is in."`
	Time           string                      `json:"time" jsonschema:"When the message was sent, RFC 3339 in UTC."`
	FromMe         bool                        `json:"from_me" jsonschema:"True for the user's own message, reviewed for what it settles in a conversation with an active attention."`
	Status         string                      `json:"status" jsonschema:"pending: its conversation's burst is settling; queued: waits for the attention agent; reviewing: an agent run holds it; skipped: a filter rule skipped it, or see reason; attention: an attention links it; no_attention: the agent found nothing that needs the user; failed: the agent could not review it."`
	Reason         string                      `json:"reason,omitempty" jsonschema:"Why: the deciding rule's title (for skipped, and for queued when a review rule sent it); deleted (the message is gone), stale (it waited too long) or mine (the user's own, with nothing to settle) for skipped without a rule; or the agent's words."`
	FilterID       string                      `json:"filter_id,omitempty" jsonschema:"The deciding rule's ID, for attention_update_filter."`
	Forced         bool                        `json:"forced" jsonschema:"True when the user sent it back to the agent: it passes the filter and goes first."`
	AttentionIDs   []string                    `json:"attention_ids,omitempty" jsonschema:"The attentions that link it, for attention_get_attention."`
	RunID          string                      `json:"run_id,omitempty" jsonschema:"The agent run that claimed or decided it, for agents_get_run."`
	LeaseUntil     string                      `json:"lease_until,omitempty" jsonschema:"While reviewing: when the claim runs out and it is queued again, RFC 3339 in UTC."`
	SeenAt         string                      `json:"seen_at" jsonschema:"When the intake took it, or it was sent back to the agent, RFC 3339 in UTC."`
	DecidedAt      string                      `json:"decided_at,omitempty" jsonschema:"When it was decided, RFC 3339 in UTC; omitted while it waits."`
	Message        *messaging.MessageInfo      `json:"message,omitempty" jsonschema:"The message itself, its text shortened, when your token may read its network and the index still holds it."`
	Conversation   *messaging.ConversationInfo `json:"conversation,omitempty" jsonschema:"The conversation it is in, when your token may read its network and the index still holds it."`
}

// ConditionInfo is a condition of a filter rule.
type ConditionInfo struct {
	Field  string   `json:"field" jsonschema:"What it tests, one of the fields attention_list_filters lists."`
	Op     string   `json:"op" jsonschema:"is, is_not, contains, not_contains or matches (an RE2 expression); each field takes some (see attention_list_filters). Text compares without case."`
	Values []string `json:"values" jsonschema:"Any-of values: is holds when the field equals one, is_not when it equals none, contains when it contains one, not_contains when it contains none, matches when one matches."`
}

// SampleInfo is a message a rule would decide.
type SampleInfo struct {
	MessageID      string `json:"message_id" jsonschema:"The message's ID."`
	ConversationID string `json:"conversation_id" jsonschema:"The conversation it is in."`
	SenderName     string `json:"sender_name" jsonschema:"Its sender's best-known name."`
	Text           string `json:"text" jsonschema:"Its subject (email) or text, shortened."`
	Time           string `json:"time" jsonschema:"When it was sent, RFC 3339 in UTC."`
}

// PreviewInfo is what a rule would decide in its place.
type PreviewInfo struct {
	Messages int          `json:"messages" jsonschema:"How many of the latest messages from others it tried (up to 200)."`
	Decides  int          `json:"decides" jsonschema:"How many of them it would decide: it matches and no enabled rule before it does."`
	Samples  []SampleInfo `json:"samples" jsonschema:"The newest of those, at most 5."`
}

// FilterInfo is a rule of the attention filter.
type FilterInfo struct {
	ID         string          `json:"id" jsonschema:"Rule ID (f_…), for attention_update_filter and attention_delete_filter."`
	Title      string          `json:"title" jsonschema:"Its name, shown as the reason of what it skips."`
	Action     string          `json:"action" jsonschema:"skip: no agent reads what it matches; review: what it matches goes to the attention agent, whatever later rules say."`
	Conditions []ConditionInfo `json:"conditions" jsonschema:"What a message must all meet for the rule to match."`
	Enabled    bool            `json:"enabled" jsonschema:"False while it decides nothing: a dry run its preview shows."`
	Position   int             `json:"position" jsonschema:"Its place, from 0; the first enabled rule that matches decides."`
	Preview    *PreviewInfo    `json:"preview,omitempty" jsonschema:"What it would decide over the latest messages, in attention_list_filters."`
	CreatedAt  string          `json:"created_at,omitempty" jsonschema:"When it was added, RFC 3339 in UTC; omitted for the rules Middlebird ships."`
	UpdatedAt  string          `json:"updated_at,omitempty" jsonschema:"When it last changed, RFC 3339 in UTC; omitted for shipped rules never changed."`
}

// FieldInfo is a field conditions test.
type FieldInfo struct {
	Name    string   `json:"name" jsonschema:"The field, as a condition's field."`
	Title   string   `json:"title" jsonschema:"Its name for people."`
	Type    string   `json:"type" jsonschema:"text, choice (one of choices) or flag (true or false)."`
	Ops     []string `json:"ops" jsonschema:"The operators it takes."`
	Choices []string `json:"choices,omitempty" jsonschema:"The values of a choice field."`
	About   string   `json:"about" jsonschema:"What it holds."`
	Applies string   `json:"applies,omitempty" jsonschema:"Which messages have it; a condition on it holds for no other. Omitted when every message has it."`
}

// --- inputs and outputs ---

// AttentionFilters select attentions, as attention_list_attentions takes
// them.
type AttentionFilters struct { //nolint:revive // named like ReviewFilters
	Kinds          []string `json:"kinds,omitempty" jsonschema:"Only these kinds: reply, act or info."`
	Contact        string   `json:"contact,omitempty" jsonschema:"Only attentions with a message from this contact: a contact ID (p_…, from contacts_list_contacts), name, phone, email or handle."`
	ConversationID string   `json:"conversation_id,omitempty" jsonschema:"Only attentions with a message in this conversation."`
	Sources        []string `json:"sources,omitempty" jsonschema:"Only attentions with a message on these sources: whatsapp, telegram, imessage, messenger, linkedin or gmail."`
}

// ListAttentionsInput is the input of attention_list_attentions.
type ListAttentionsInput struct {
	Statuses []string `json:"statuses,omitempty" jsonschema:"Only these statuses: open, snoozed, done or dismissed. Default open."`
	AttentionFilters
	Limit int `json:"limit,omitempty" jsonschema:"Maximum attentions, 1 to 100. Default 30."`
	connector.Page
}

// ListAttentionsOutput is the output of attention_list_attentions.
type ListAttentionsOutput struct {
	Attentions []AttentionInfo `json:"attentions" jsonschema:"Active ones first, the most urgent (overdue counts as urgency 2) and then the newest; then closed ones, the most recently closed first."`
	Counts     CountsInfo      `json:"counts" jsonschema:"The badge numbers, with kinds, contact, conversation_id and sources applied but not statuses."`
	connector.NextPage
}

// AttentionRef names an attention.
type AttentionRef struct { //nolint:revive // named like FilterRef
	AttentionID string `json:"attention_id" jsonschema:"The attention's ID (at_…)."`
}

// AttentionOutput is the output of the tools about one attention.
type AttentionOutput struct { //nolint:revive // named like FilterOutput and ReviewsOutput
	Attention AttentionInfo `json:"attention" jsonschema:"The attention as it is now, with its messages."`
}

// CreateAttentionInput is the input of attention_create_attention.
type CreateAttentionInput struct {
	Kind       string   `json:"kind" jsonschema:"reply: someone waits for the user's answer or decision; act: something for the user to do, pay or send; info: worth knowing, with nothing to do."`
	Title      string   `json:"title" jsonschema:"The ask or topic in a few words, naming who it is from, e.g. 'Mari: sign the lease by Friday'."`
	Summary    string   `json:"summary,omitempty" jsonschema:"What it is about, in a sentence or two."`
	Why        string   `json:"why,omitempty" jsonschema:"Why it needs the user."`
	Urgency    *int     `json:"urgency,omitempty" jsonschema:"How urgent, from 0 (whenever) to 3 (today). Default 1."`
	Due        string   `json:"due,omitempty" jsonschema:"When it is due: a date (YYYY-MM-DD) or a date and time (2026-11-02T09:00 in the user's time zone, or RFC 3339)."`
	MessageIDs []string `json:"message_ids" jsonschema:"The messages that carry it, as exact message IDs from inbox_get_messages: the ask and its follow-ups (sent messages, no drafts)."`
}

// CreateAttentionOutput is the output of attention_create_attention.
type CreateAttentionOutput struct {
	Attention AttentionInfo `json:"attention" jsonschema:"The attention as it is now, with its messages."`
	Created   bool          `json:"created" jsonschema:"False when an active attention with the same title and messages already existed: it is returned and nothing new was made."`
}

// UpdateAttentionInput is the input of attention_update_attention.
type UpdateAttentionInput struct {
	AttentionRef
	Kind          *string  `json:"kind,omitempty" jsonschema:"New kind: reply, act or info."`
	Title         *string  `json:"title,omitempty" jsonschema:"New title."`
	Summary       *string  `json:"summary,omitempty" jsonschema:"New summary."`
	Why           *string  `json:"why,omitempty" jsonschema:"New reason it needs the user."`
	Urgency       *int     `json:"urgency,omitempty" jsonschema:"New urgency, 0 to 3."`
	Due           *string  `json:"due,omitempty" jsonschema:"New due date or date and time (as for attention_create_attention); empty clears it."`
	Status        string   `json:"status,omitempty" jsonschema:"Move it: open (reopen), snoozed (with until), done (with a note, or with task_id when it became a to-do task) or dismissed (it needs nothing)."`
	Until         string   `json:"until,omitempty" jsonschema:"For snoozed: when it opens again (RFC 3339, a local time like 2026-11-02T09:00, or a date for 07:00 that day)."`
	Note          string   `json:"note,omitempty" jsonschema:"For done and dismissed: why, e.g. what the user's reply settled. The attention agent always gives one."`
	TaskID        string   `json:"task_id,omitempty" jsonschema:"For done: the to-do task it became, from todo_create_task."`
	AddMessageIDs []string `json:"add_message_ids,omitempty" jsonschema:"More messages that carry it (exact message IDs, no drafts). A newer message from others opens it again when it is news since it was closed: sent after the user snoozed or closed it, or, after the agent's close, newer than every message of its conversation that the agent was deciding about or that the attention held then."`
}

// ReviewFilters select reviews, as attention_list_reviews takes them.
type ReviewFilters struct {
	ConversationID string   `json:"conversation_id,omitempty" jsonschema:"Only messages in this conversation."`
	FilterID       string   `json:"filter_id,omitempty" jsonschema:"Only messages this rule decided."`
	MessageIDs     []string `json:"message_ids,omitempty" jsonschema:"Only these messages."`
	FromMe         *bool    `json:"from_me,omitempty" jsonschema:"true: only the user's own messages; false: only others'. Default both."`
}

// ListReviewsInput is the input of attention_list_reviews.
type ListReviewsInput struct {
	Statuses []string `json:"statuses,omitempty" jsonschema:"Only these statuses: pending, queued, reviewing, skipped, attention, no_attention or failed. Default all."`
	ReviewFilters
	Limit int `json:"limit,omitempty" jsonschema:"Maximum reviews, 1 to 200. Default 50."`
	connector.Page
}

// ListReviewsOutput is the output of attention_list_reviews.
type ListReviewsOutput struct {
	Reviews []ReviewInfo   `json:"reviews" jsonschema:"The reviews, the newest messages first. Decided ones are kept for 30 days."`
	Counts  map[string]int `json:"counts" jsonschema:"Reviews per status, with conversation_id, filter_id, message_ids and from_me applied but not statuses."`
	connector.NextPage
}

// ClaimReviewsInput is the input of attention_claim_reviews.
type ClaimReviewsInput struct{}

// ClaimReviewsOutput is the output of attention_claim_reviews.
type ClaimReviewsOutput struct {
	ConversationID string       `json:"conversation_id,omitempty" jsonschema:"The conversation of the batch; omitted when nothing waits."`
	Reviews        []ReviewInfo `json:"reviews" jsonschema:"The claimed reviews, oldest message first, with their messages; empty when nothing waits."`
	LeaseUntil     string       `json:"lease_until,omitempty" jsonschema:"When the claim runs out and the reviews are queued again, RFC 3339 in UTC."`
	Decided        int          `json:"decided" jsonschema:"Queued reviews decided while claiming instead: a rule made since skips them, or their message is gone."`
}

// UpdateReviewsInput is the input of attention_update_reviews.
type UpdateReviewsInput struct {
	MessageIDs []string `json:"message_ids" jsonschema:"The messages whose reviews change."`
	Action     string   `json:"action" jsonschema:"no_attention: the messages need nothing (with reason); failed: they could not be reviewed (with reason); both only for reviews the caller claimed and still holds. release: queue reviews the caller claimed again. review_again: send any sent messages (no drafts) to the attention agent again, first in line and past the filter."`
	Reason     string   `json:"reason,omitempty" jsonschema:"For no_attention and failed: why, shown with each message."`
}

// ReviewsOutput is the output of attention_update_reviews.
type ReviewsOutput struct {
	Reviews []ReviewInfo `json:"reviews" jsonschema:"The reviews of the messages as they are now, the newest messages first."`
}

// ListFiltersInput is the input of attention_list_filters.
type ListFiltersInput struct{}

// ListFiltersOutput is the output of attention_list_filters.
type ListFiltersOutput struct {
	Filters []FilterInfo `json:"filters" jsonschema:"The rules in order, disabled ones included, each with its preview."`
	Fields  []FieldInfo  `json:"fields" jsonschema:"What conditions can test, with each field's operators."`
}

// CreateFilterInput is the input of attention_create_filter.
type CreateFilterInput struct {
	Title      string          `json:"title" jsonschema:"Its name, shown as the reason of what it skips, e.g. 'Newsletters'."`
	Action     string          `json:"action" jsonschema:"skip: no agent reads what it matches; review: what it matches goes to the attention agent, whatever later rules say."`
	Conditions []ConditionInfo `json:"conditions" jsonschema:"What a message must all meet, 1 to 10 conditions; for either of two cases make two rules."`
	Enabled    *bool           `json:"enabled,omitempty" jsonschema:"false adds it as a dry run that decides nothing. Default true."`
	Position   *int            `json:"position,omitempty" jsonschema:"Where to put it, from 0. Default 0, the top, where it decides before every other rule."`
}

// FilterRef names a rule.
type FilterRef struct {
	FilterID string `json:"filter_id" jsonschema:"The rule's ID (f_…)."`
}

// UpdateFilterInput is the input of attention_update_filter.
type UpdateFilterInput struct {
	FilterRef
	Title      *string          `json:"title,omitempty" jsonschema:"New title."`
	Action     *string          `json:"action,omitempty" jsonschema:"New action: skip or review."`
	Conditions *[]ConditionInfo `json:"conditions,omitempty" jsonschema:"New conditions, replacing them all."`
	Enabled    *bool            `json:"enabled,omitempty" jsonschema:"false makes it a dry run; true lets it decide again."`
	Position   *int             `json:"position,omitempty" jsonschema:"Move it to this place, from 0, shifting the others."`
}

// FilterOutput is the output of the tools that change a rule.
type FilterOutput struct {
	Filter FilterInfo `json:"filter" jsonschema:"The rule as it is now (as it was, for attention_delete_filter)."`
}

// Actions of attention_update_reviews.
const (
	ActNoAttention = ReviewNoAttention
	ActFailed      = ReviewFailed
	ActRelease     = "release"
	ActReviewAgain = "review_again"
)

// Text bounds of the outputs.
const (
	// bodyChars clips the messages of an attention.
	bodyChars = 8000
	// previewChars clips the messages of reviews and previews.
	previewChars = 400
	// maxLinks bounds the messages one call links.
	maxLinks = 50
)

// --- operations ---

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	local := "Reads Middlebird's attention database and index; contacts nobody. "
	writes := "Changes only Middlebird's attention database."
	return []api.Operation{
		api.New(api.Spec{
			Name:  "attention_list_attentions",
			Route: "GET /v1/attention/attentions",
			Title: "List attentions",
			Description: "Lists attentions: each is one ask or topic that needs the user, across any conversations and networks, with its kind, urgency, due date and the messages that carry it. " +
				"The attention agent makes them from new messages; the user closes them. Lists the open ones by default, the most urgent first (overdue counts as urgency 2), then the newest. " +
				"counts gives the badge numbers. You see the attentions with a message on a network your token may read, and only such messages. " + local,
			Effect: api.Read(false),
			Input: api.Schema[ListAttentionsInput](api.Refine(api.Enum("statuses", Statuses...), api.Enum("kinds", Kinds...),
				api.Enum("sources", messaging.NetworkOrder...), api.Bounds("limit", 1, 100, 30))),
			Scope: ScopeRead,
		}, c.listAttentions),
		api.New(api.Spec{
			Name:  "attention_get_attention",
			Route: "GET /v1/attention/attentions/{attention_id}",
			Title: "Get an attention",
			Description: "Returns one attention with its person, its conversations and its messages in full (those on networks your token may read). " +
				"Read more of a conversation with inbox_get_messages and answer with inbox_reply. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[AttentionRef](api.Required("attention_id")),
			Scope:  ScopeRead,
		}, c.getAttention),
		api.New(api.Spec{
			Name:  "attention_create_attention",
			Route: "POST /v1/attention/attentions",
			Title: "Create an attention",
			Description: "Records a new open attention: one ask or topic that needs the user, linked to the messages that carry it by their exact IDs. " +
				"When an attention already covers the ask, change it with attention_update_attention instead. " +
				"An active attention with the same title and the same messages is returned instead, so a repeated call makes nothing new. " + writes,
			Effect: api.WriteLocal(false, true),
			Input: api.Schema[CreateAttentionInput](api.Refine(api.Enum("kind", Kinds...), api.Required("kind", "title"), api.MaxLength("title", 200),
				api.MaxLength("summary", 2000), api.MaxLength("why", 1000), api.Bounds("urgency", 0, 3, 1), api.Items("message_ids", 1, maxLinks))),
			Scope: ScopeWrite,
		}, c.createAttention),
		api.New(api.Spec{
			Name:  "attention_update_attention",
			Route: "PATCH /v1/attention/attentions/{attention_id}",
			Title: "Update an attention",
			Description: "Changes an attention: its kind, text, urgency or due date; links more messages (a message from others sent after it was snoozed or closed opens it again); " +
				"or moves it: open again, snoozed until a time, done (with a note, or the task_id of the to-do task it became) or dismissed. " +
				"The attention agent only closes one: done, with a note. " + writes,
			Effect: api.WriteLocal(true, true),
			Input: api.Schema[UpdateAttentionInput](api.Refine(api.Required("attention_id"), api.Enum("kind", Kinds...), api.Enum("status", Statuses...),
				api.MaxLength("title", 200), api.MaxLength("summary", 2000), api.MaxLength("why", 1000), api.MaxLength("note", 1000),
				api.Range("urgency", 0, 3), api.Items("add_message_ids", 0, maxLinks))),
			Scope: ScopeWrite,
		}, c.updateAttention),
		api.New(api.Spec{
			Name:  "attention_list_reviews",
			Route: "GET /v1/attention/reviews",
			Title: "List message reviews",
			Description: "Lists what became of each message the intake took: a filter rule skipped it (which one), an attention links it, the attention agent found nothing (and why), " +
				"it failed, or it still waits (pending, queued, reviewing). Status skipped is what the filter held back. counts gives the number per status. " +
				"Only messages on networks your token may read. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[ListReviewsInput](api.Refine(api.Enum("statuses", ReviewStatuses...), api.Bounds("limit", 1, 200, 50))),
			Scope:  ScopeRead,
		}, c.listReviews),
		api.New(api.Spec{
			Name:  "attention_claim_reviews",
			Route: "POST /v1/attention/reviews/claim",
			Title: "Claim reviews",
			Description: "Claims the next batch of queued reviews for the caller: one conversation's queued messages (on a network your token may read), at most 50, held for 30 minutes. " +
				"Each is judged by the filter again first, so a rule made since it was queued still skips it. The attention agent's own code calls this; " +
				"record the outcome with attention_update_reviews. " + writes,
			Effect: api.WriteLocal(false, false),
			Scope:  ScopeWrite,
		}, c.claimReviews),
		api.New(api.Spec{
			Name:  "attention_update_reviews",
			Route: "PATCH /v1/attention/reviews",
			Title: "Update message reviews",
			Description: "Records what became of reviews: no_attention (the messages need nothing) or failed (they could not be reviewed), each with a reason, for reviews the caller claimed; " +
				"release (queue claimed ones again); or review_again (send any sent messages, no drafts, to the attention agent again, first in line and past the filter). " + writes,
			Effect: api.WriteLocal(true, true),
			Input: api.Schema[UpdateReviewsInput](api.Refine(api.Enum("action", ActNoAttention, ActFailed, ActRelease, ActReviewAgain), api.Required("action"),
				api.Items("message_ids", 1, 200), api.MaxLength("reason", 2000))),
			Scope: ScopeWrite,
		}, c.updateReviews),
		api.New(api.Spec{
			Name:  "attention_list_filters",
			Route: "GET /v1/attention/filters",
			Title: "List the attention filter",
			Description: "Lists the attention filter: the ordered rules every new message meets before the attention agent reads it. The first enabled rule whose conditions all hold decides, " +
				"skip (no agent reads it) or review; no match means review. Each rule shows what it would decide over the latest 200 messages (on networks your token may read), " +
				"and fields lists what conditions test. " + local,
			Effect: api.Read(false),
			Scope:  ScopeRead,
		}, c.listFilters),
		api.New(api.Spec{
			Name:  "attention_create_filter",
			Route: "POST /v1/attention/filters",
			Title: "Add a filter rule",
			Description: "Adds a rule to the attention filter, at the top unless position says otherwise: a title, skip or review, and conditions that must all hold " +
				"(see attention_list_filters for the fields). A rule added disabled is a dry run whose preview shows what it would decide. " + writes,
			Effect: api.WriteLocal(false, false),
			Input: api.Schema[CreateFilterInput](api.Refine(api.Required("title", "action"), api.Enum("action", Actions...), api.MaxLength("title", MaxTitleChars),
				api.Items("conditions", 1, MaxConditions))),
			Scope: ScopeWrite,
		}, c.createFilter),
		api.New(api.Spec{
			Name:        "attention_update_filter",
			Route:       "PATCH /v1/attention/filters/{filter_id}",
			Title:       "Change a filter rule",
			Description: "Changes a rule of the attention filter: its title, action or conditions; switches it on or off; or moves it, since the first enabled rule that matches decides. " + writes,
			Effect:      api.WriteLocal(true, true),
			Input:       api.Schema[UpdateFilterInput](api.Refine(api.Required("filter_id"), api.Enum("action", Actions...), api.MaxLength("title", MaxTitleChars))),
			Scope:       ScopeWrite,
		}, c.updateFilter),
		api.New(api.Spec{
			Name:  "attention_delete_filter",
			Route: "DELETE /v1/attention/filters/{filter_id}",
			Title: "Delete a filter rule",
			Description: "Removes a rule from the attention filter. What it skipped stays skipped and keeps its title as the reason; " +
				"send messages to the agent again with attention_update_reviews. " + writes,
			Effect: api.WriteLocal(true, true),
			Input:  api.Schema[FilterRef](api.Required("filter_id")),
			Scope:  ScopeWrite,
		}, c.deleteFilter),
	}
}

// --- attentions ---

func (c *Connector) listAttentions(ctx context.Context, in ListAttentionsInput) (ListAttentionsOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return ListAttentionsOutput{}, "", err
	}
	q, err := k.query(ctx, in.AttentionFilters)
	if err != nil {
		return ListAttentionsOutput{}, "", err
	}
	q.Statuses, q.Limit, q.Cursor = in.Statuses, in.Limit, in.Cursor
	as, next, err := k.store.List(ctx, q)
	if err != nil {
		return ListAttentionsOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	n, err := k.store.Count(ctx, q)
	if err != nil {
		return ListAttentionsOutput{}, "", err
	}
	infos, err := k.infos(ctx, as, false)
	out := ListAttentionsOutput{Attentions: infos, Counts: CountsInfo(n), NextPage: connector.NextPage{NextCursor: next}}
	return out, "", err
}

// query is the store query of filters f on the networks the caller may
// read; a contact is all their handles there.
func (k *core) query(ctx context.Context, f AttentionFilters) (Query, error) {
	q := Query{Kinds: f.Kinds, ConversationID: f.ConversationID, Networks: readable(ctx)}
	if len(f.Sources) > 0 {
		nets, err := messaging.Readable(ctx, f.Sources)
		if err != nil {
			return q, err
		}
		q.Sources = nets
	}
	// A caller that may read no network finds no one (and no attention).
	if f.Contact != "" && (q.Networks == nil || len(q.Networks) > 0) {
		sc, err := k.ix.ScopeFor(ctx, f.Contact, q.Networks)
		if err != nil {
			return q, err
		}
		q.Senders = append([]string{}, sc.Handles...)
	}
	return q, nil
}

func (c *Connector) getAttention(ctx context.Context, in AttentionRef) (AttentionOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return AttentionOutput{}, "", err
	}
	info, err := k.one(ctx, in.AttentionID, func() (Attention, error) { return k.seen(ctx, in.AttentionID) })
	return AttentionOutput{Attention: info}, "", err
}

// seen is attention id if the caller may see it: one with a message on a
// network the caller may read; else ErrNotFound.
func (k *core) seen(ctx context.Context, id string) (Attention, error) {
	a, err := k.store.Get(ctx, id)
	if nets := readable(ctx); err == nil && !slices.ContainsFunc(a.Links, func(l Link) bool { return nets.reads(l.ConversationID) }) {
		return Attention{}, ErrNotFound
	}
	return a, err
}

// one describes the attention get returns, in full.
func (k *core) one(ctx context.Context, id string, get func() (Attention, error)) (AttentionInfo, error) {
	a, err := get()
	if errors.Is(err, ErrNotFound) {
		return AttentionInfo{}, api.NotFound("no attention %q; see attention_list_attentions", id)
	}
	if err != nil {
		return AttentionInfo{}, err
	}
	infos, err := k.infos(ctx, []Attention{a}, true)
	if err != nil {
		return AttentionInfo{}, err
	}
	return infos[0], nil
}

func (c *Connector) createAttention(ctx context.Context, in CreateAttentionInput) (CreateAttentionOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return CreateAttentionOutput{}, "", err
	}
	n := NewAttention{Kind: in.Kind, Title: strings.TrimSpace(in.Title), Summary: strings.TrimSpace(in.Summary), Why: strings.TrimSpace(in.Why),
		Urgency: 1, RunID: api.RunOf(ctx)}
	if n.Title == "" {
		return CreateAttentionOutput{}, "", api.Invalid("title is empty")
	}
	if in.Urgency != nil {
		n.Urgency = *in.Urgency
	}
	if n.Due, n.DueAt, err = dueOf(in.Due); err != nil {
		return CreateAttentionOutput{}, "", err
	}
	if n.Links, err = k.links(ctx, in.MessageIDs); err != nil {
		return CreateAttentionOutput{}, "", err
	}
	if len(n.Links) == 0 {
		return CreateAttentionOutput{}, "", api.Invalid("message_ids is empty")
	}
	var created bool
	info, err := k.one(ctx, "", func() (a Attention, err error) {
		a, created, err = k.store.Create(ctx, n)
		return a, err
	})
	return CreateAttentionOutput{Attention: info, Created: created}, "", err
}

// links are the links to the messages ids, as the index holds them, on
// networks the caller may read; a draft has not gone out, so it is none.
func (k *core) links(ctx context.Context, ids []string) ([]Link, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	facts, err := k.ix.MessageFacts(ctx, ids)
	if err != nil {
		return nil, err
	}
	nets := readable(ctx)
	out := make([]Link, 0, len(ids))
	for _, id := range ids {
		f, ok := facts[id]
		if !ok || !nets.reads(f.ConversationID) {
			return nil, api.NotFound("no message %q in the index; use the exact message IDs inbox_get_messages returns", id)
		}
		if f.Draft() {
			return nil, api.Invalid("message %q is an email draft, which has not gone out; only sent messages carry attentions or are reviewed", id)
		}
		out = append(out, Link{MessageID: id, ConversationID: f.ConversationID, SenderID: f.SenderID, At: f.Timestamp, FromMe: f.FromMe})
	}
	return out, nil
}

// dueOf reads a due date or time: its rendering and when it becomes
// overdue (the end of a date, as todo counts it) in ms.
func dueOf(v string) (string, int64, error) {
	loc := connector.UserZone()
	d, err := todo.ParseDue(v, loc)
	if err != nil {
		return "", 0, api.Classify(api.KindInvalid, err)
	}
	if d.IsZero() {
		return "", 0, nil
	}
	at := d.At
	if !d.HasTime() {
		at = d.Start(loc).AddDate(0, 0, 1)
	}
	return d.String(), sqlindex.MS(at), nil
}

// snoozeUntil reads a snooze time: RFC 3339, a local time, or a date
// meaning 07:00 that day.
func snoozeUntil(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, api.Invalid("snoozed needs until")
	}
	t, err := connector.ParseBound("until", v, connector.UserZone())
	if err != nil {
		return time.Time{}, api.Classify(api.KindInvalid, err)
	}
	if connector.IsDate(v) {
		t = t.Add(7 * time.Hour)
	}
	if !t.After(clock.Now()) {
		return time.Time{}, api.Invalid("until %q is in the past", v)
	}
	return t, nil
}

func (c *Connector) updateAttention(ctx context.Context, in UpdateAttentionInput) (AttentionOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return AttentionOutput{}, "", err
	}
	ch, err := k.change(ctx, in)
	if err != nil {
		return AttentionOutput{}, "", err
	}
	info, err := k.one(ctx, in.AttentionID, func() (Attention, error) {
		if _, err := k.seen(ctx, in.AttentionID); err != nil {
			return Attention{}, err
		}
		return k.store.Update(ctx, in.AttentionID, ch)
	})
	return AttentionOutput{Attention: info}, "", err
}

// change is the store change in asks for.
func (k *core) change(ctx context.Context, in UpdateAttentionInput) (Change, error) {
	ch := Change{Kind: in.Kind, Title: trimmed(in.Title), Summary: trimmed(in.Summary), Why: trimmed(in.Why), Urgency: in.Urgency, Status: in.Status,
		RunID: api.RunOf(ctx)}
	if ch.Title != nil && *ch.Title == "" {
		return ch, api.Invalid("title cannot be empty")
	}
	if in.Due != nil {
		d, at, err := dueOf(*in.Due)
		if err != nil {
			return ch, err
		}
		ch.Due, ch.DueAt = &d, at
	}
	note := strings.TrimSpace(in.Note)
	switch {
	case ch.RunID != "" && in.Status != "" && in.Status != StatusDone:
		return ch, api.Invalid("the attention agent only closes attentions (status done, with a note); snoozing, dismissing and reopening are the user's")
	case in.Until != "" && in.Status != StatusSnoozed:
		return ch, api.Invalid("until goes with status snoozed")
	case in.TaskID != "" && in.Status != StatusDone:
		return ch, api.Invalid("task_id goes with status done")
	case note != "" && in.Status != StatusDone && in.Status != StatusDismissed:
		return ch, api.Invalid("note goes with status done or dismissed")
	}
	switch in.Status {
	case StatusSnoozed:
		t, err := snoozeUntil(in.Until)
		if err != nil {
			return ch, err
		}
		ch.Until = t
	case StatusDone:
		switch {
		case in.TaskID != "":
			ch.DoneReason, ch.TaskID = DoneTasked, in.TaskID
		case ch.RunID != "":
			if note == "" {
				return ch, api.Invalid("the attention agent closes an attention with a note: what settled it")
			}
			ch.DoneReason = DoneAgent
		default:
			ch.DoneReason = DoneUser
		}
		ch.Note = note
	case StatusDismissed:
		ch.Note = note
	}
	var err error
	if ch.Add, err = k.links(ctx, in.AddMessageIDs); err != nil {
		return ch, err
	}
	if ch.Kind == nil && ch.Title == nil && ch.Summary == nil && ch.Why == nil && ch.Urgency == nil && ch.Due == nil && ch.Status == "" && len(ch.Add) == 0 {
		return ch, api.Invalid("nothing to change; pass a field, a status or add_message_ids")
	}
	return ch, nil
}

// trimmed is v without surrounding space, nil for nil.
func trimmed(v *string) *string {
	if v == nil {
		return nil
	}
	t := strings.TrimSpace(*v)
	return &t
}

// infos describes attentions as clients see them: of their messages only
// those on networks the caller may read, the person by their handle now,
// their conversations, and in full the messages themselves too.
func (k *core) infos(ctx context.Context, as []Attention, full bool) ([]AttentionInfo, error) {
	nets := readable(ctx)
	shown := make([][]Link, len(as))
	var convIDs, msgIDs []string
	for i, a := range as {
		shown[i] = slices.DeleteFunc(slices.Clone(a.Links), func(l Link) bool { return !nets.reads(l.ConversationID) })
		for _, l := range shown[i] {
			convIDs = append(convIDs, l.ConversationID)
			msgIDs = append(msgIDs, l.MessageID)
		}
	}
	convs, err := k.conversations(ctx, convIDs)
	if err != nil {
		return nil, err
	}
	var msgs map[string]messaging.MessageInfo
	if full {
		if msgs, err = k.messages(ctx, msgIDs, bodyChars); err != nil {
			return nil, err
		}
	}
	people := map[string]*messaging.ContactRef{}
	out := make([]AttentionInfo, len(as))
	for i, a := range as {
		info := AttentionInfo{
			ID: a.ID, Kind: a.Kind, Title: a.Title, Summary: a.Summary, Why: a.Why, Urgency: a.Urgency, Urgent: a.Urgency >= 2 || a.Overdue,
			Due: a.Due, Overdue: a.Overdue, Status: a.Status, DoneReason: a.DoneReason, Note: a.Note, SnoozedUntil: connector.RFC3339(a.Until), TaskID: a.TaskID,
			Conversations: []messaging.ConversationInfo{}, Messages: make([]LinkInfo, len(shown[i])), LastMessageAt: connector.RFC3339(a.LastIn),
			CreatedBy: a.CreatedBy, RunID: a.RunID, CreatedAt: connector.RFC3339(a.Created), UpdatedAt: connector.RFC3339(a.Updated),
		}
		if h := personOf(shown[i]); h != "" {
			if info.Person, err = k.person(ctx, people, h); err != nil {
				return nil, err
			}
		}
		for j, l := range shown[i] {
			li := LinkInfo{ID: l.MessageID, ConversationID: l.ConversationID, SenderID: l.SenderID, FromMe: l.FromMe, Time: connector.RFC3339(l.At)}
			if m, ok := msgs[l.MessageID]; ok {
				li.Message = &m
			}
			info.Messages[j] = li
		}
		for _, l := range slices.Backward(shown[i]) {
			if v, ok := convs[l.ConversationID]; ok && !slices.ContainsFunc(info.Conversations, func(x messaging.ConversationInfo) bool { return x.ID == v.ID }) {
				info.Conversations = append(info.Conversations, v)
			}
		}
		out[i] = info
	}
	return out, nil
}

// person is who handle is, read once per call.
func (k *core) person(ctx context.Context, seen map[string]*messaging.ContactRef, handle string) (*messaging.ContactRef, error) {
	if p, ok := seen[handle]; ok {
		return p, nil
	}
	hp, err := k.ix.PersonOfHandle(ctx, handle)
	if err != nil {
		return nil, err
	}
	p := &messaging.ContactRef{ID: hp.ID, Name: cmp.Or(hp.Name, handle), HandleID: handle, Organization: hp.Organization}
	seen[handle] = p
	return p, nil
}

// networks are the networks a caller may read, nil for every one. It
// sees only the attentions with a message on them, of those only such
// messages, and only the reviews there.
type networks []string

// readable are the networks the caller may read.
func readable(ctx context.Context) networks {
	nets, _ := messaging.Readable(ctx, nil)
	if len(nets) == len(messaging.NetworkOrder) {
		return nil
	}
	return append(networks{}, nets...)
}

// reads reports whether n holds the network of conversation id.
func (n networks) reads(id string) bool {
	return n == nil || slices.Contains(n, messaging.NetworkOf(id))
}

// conversations describes the conversations ids, by ID.
func (k *core) conversations(ctx context.Context, ids []string) (map[string]messaging.ConversationInfo, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	out := make(map[string]messaging.ConversationInfo, len(ids))
	for chunk := range slices.Chunk(ids, 100) {
		vs, err := k.ix.ListConversations(ctx, messaging.ConversationQuery{IDs: chunk, Limit: len(chunk)})
		if err != nil {
			return nil, err
		}
		for _, v := range vs {
			out[v.ID] = messaging.ConversationInfoOf(v)
		}
	}
	return out, nil
}

// messages describes the messages ids the index holds, by ID, as the inbox
// shows them (an email with its details, its body without the quoted
// earlier messages; a deleted one, erased, as any deleted message), their
// text cut to maxChars.
func (k *core) messages(ctx context.Context, ids []string, maxChars int) (map[string]messaging.MessageInfo, error) {
	facts, err := k.ix.MessageFacts(ctx, ids)
	if err != nil {
		return nil, err
	}
	var mail []string
	out := make(map[string]messaging.MessageInfo, len(facts))
	for id, f := range facts {
		if f.Type == messaging.Email && !f.Deleted {
			mail = append(mail, id)
			continue
		}
		m := messaging.MessageInfoOf(f.Message)
		m.Text = connector.Clip(m.Text, maxChars)
		out[id] = m
	}
	ms, err := k.mails.InboxMessages(ctx, mail, maxChars)
	maps.Copy(out, ms)
	return out, err
}

// --- reviews ---

func (c *Connector) listReviews(ctx context.Context, in ListReviewsInput) (ListReviewsOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return ListReviewsOutput{}, "", err
	}
	q := ReviewQuery{Statuses: in.Statuses, ConversationID: in.ConversationID, FilterID: in.FilterID, MessageIDs: in.MessageIDs, FromMe: in.FromMe,
		Networks: readable(ctx), Limit: in.Limit, Cursor: in.Cursor}
	rs, next, err := k.store.Reviews(ctx, q)
	if err != nil {
		return ListReviewsOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	counts, err := k.store.ReviewCounts(ctx, q)
	if err != nil {
		return ListReviewsOutput{}, "", err
	}
	infos, err := k.reviewInfos(ctx, rs)
	return ListReviewsOutput{Reviews: infos, Counts: counts, NextPage: connector.NextPage{NextCursor: next}}, "", err
}

// reviewInfos describes reviews, of conversations the caller may read,
// with their attentions, messages and conversations.
func (k *core) reviewInfos(ctx context.Context, rs []Review) ([]ReviewInfo, error) {
	ids := make([]string, len(rs))
	convIDs := make([]string, len(rs))
	for i, r := range rs {
		ids[i], convIDs[i] = r.MessageID, r.ConversationID
	}
	linked, err := k.store.AttentionsOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	msgs, err := k.messages(ctx, ids, previewChars)
	if err != nil {
		return nil, err
	}
	convs, err := k.conversations(ctx, convIDs)
	if err != nil {
		return nil, err
	}
	out := make([]ReviewInfo, len(rs))
	for i, r := range rs {
		info := ReviewInfo{
			MessageID: r.MessageID, ConversationID: r.ConversationID, Time: connector.RFC3339(r.At), FromMe: r.FromMe, Status: r.Status, Reason: r.Reason,
			FilterID: r.FilterID, Forced: r.Forced, AttentionIDs: linked[r.MessageID], RunID: r.RunID, SeenAt: connector.RFC3339(r.Seen),
			DecidedAt: connector.RFC3339(r.Decided),
		}
		if r.Status == ReviewReviewing {
			info.LeaseUntil = connector.RFC3339(r.Claimed.Add(Lease))
		}
		if m, ok := msgs[r.MessageID]; ok {
			info.Message = &m
		}
		if v, ok := convs[r.ConversationID]; ok {
			info.Conversation = &v
		}
		out[i] = info
	}
	return out, nil
}

// holderOf is who holds what a call claims: the agent run it is part of,
// else the client.
func holderOf(ctx context.Context) string {
	if run := api.RunOf(ctx); run != "" {
		return run
	}
	return "client:" + api.CallerOf(ctx).Name
}

func (c *Connector) claimReviews(ctx context.Context, _ ClaimReviewsInput) (ClaimReviewsOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return ClaimReviewsOutput{}, "", err
	}
	rs, decided, err := k.claim(ctx, holderOf(ctx), api.RunOf(ctx), readable(ctx))
	if err != nil {
		return ClaimReviewsOutput{}, "", err
	}
	out := ClaimReviewsOutput{Reviews: []ReviewInfo{}, Decided: decided}
	if len(rs) == 0 {
		return out, "", nil
	}
	if out.Reviews, err = k.reviewInfos(ctx, rs); err != nil {
		return ClaimReviewsOutput{}, "", err
	}
	out.ConversationID, out.LeaseUntil = rs[0].ConversationID, connector.RFC3339(rs[0].Claimed.Add(Lease))
	return out, "", nil
}

// maxClaimTries bounds how many conversations one claim looks at whose
// queued reviews were all decided on the way.
const maxClaimTries = 100

// claim takes the next batch for holder and run on nets (see onNetworks):
// one conversation's queued reviews, each judged again first. It returns
// the claimed ones, oldest message first, and how many it decided instead.
func (k *core) claim(ctx context.Context, holder, run string, nets []string) ([]Review, int, error) {
	j, err := newJudge(ctx, k.store, k.ix, k.mails)
	if err != nil {
		return nil, 0, err
	}
	decided := 0
	for range maxClaimTries {
		rs, err := k.store.next(ctx, nets)
		if err != nil || len(rs) == 0 {
			return nil, decided, err
		}
		vs, err := j.verdicts(ctx, rs)
		if err != nil {
			return nil, decided, err
		}
		ids, err := k.store.take(ctx, vs, holder, run)
		if err != nil {
			return nil, decided, err
		}
		for _, v := range vs {
			if v.Status != ReviewQueued {
				decided++
			}
		}
		if len(ids) == 0 {
			continue
		}
		got, _, err := k.store.Reviews(ctx, ReviewQuery{MessageIDs: ids, Limit: MaxBatch})
		slices.Reverse(got)
		return got, decided, err
	}
	return nil, decided, nil
}

func (c *Connector) updateReviews(ctx context.Context, in UpdateReviewsInput) (ReviewsOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return ReviewsOutput{}, "", err
	}
	ids := slices.Compact(slices.Sorted(slices.Values(in.MessageIDs)))
	reason := strings.TrimSpace(in.Reason)
	if reason != "" && in.Action != ActNoAttention && in.Action != ActFailed {
		return ReviewsOutput{}, "", api.Invalid("reason goes with no_attention and failed")
	}
	switch in.Action {
	case ActNoAttention, ActFailed:
		if reason == "" {
			return ReviewsOutput{}, "", api.Invalid("%s needs a reason", in.Action)
		}
		err = k.store.conclude(ctx, ids, holderOf(ctx), in.Action, reason)
	case ActRelease:
		err = k.store.release(ctx, ids, holderOf(ctx))
	case ActReviewAgain:
		var links []Link
		if links, err = k.links(ctx, ids); err == nil {
			rs := make([]Review, len(links))
			for i, l := range links {
				rs[i] = Review{MessageID: l.MessageID, ConversationID: l.ConversationID, At: l.At, FromMe: l.FromMe}
			}
			_, err = k.store.requeue(ctx, rs)
		}
	default:
		err = api.Invalid("unknown action %q", in.Action)
	}
	if err != nil {
		return ReviewsOutput{}, "", err
	}
	rs, _, err := k.store.Reviews(ctx, ReviewQuery{MessageIDs: ids, Networks: readable(ctx), Limit: 200})
	if err != nil {
		return ReviewsOutput{}, "", err
	}
	infos, err := k.reviewInfos(ctx, rs)
	return ReviewsOutput{Reviews: infos}, "", err
}

// --- the filter ---

func (c *Connector) listFilters(ctx context.Context, _ ListFiltersInput) (ListFiltersOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return ListFiltersOutput{}, "", err
	}
	j, err := newJudge(ctx, k.store, k.ix, k.mails)
	if err != nil {
		return ListFiltersOutput{}, "", err
	}
	ps, err := j.previews(ctx, readable(ctx))
	if err != nil {
		return ListFiltersOutput{}, "", err
	}
	out := ListFiltersOutput{Filters: make([]FilterInfo, len(j.rules)), Fields: make([]FieldInfo, len(Fields))}
	for i, r := range j.rules {
		info := filterInfo(r.Filter)
		p := ps[r.ID]
		info.Preview = &PreviewInfo{Messages: p.Messages, Decides: p.Decides, Samples: make([]SampleInfo, len(p.Samples))}
		for i, m := range p.Samples {
			info.Preview.Samples[i] = SampleInfo{MessageID: m.ID, ConversationID: m.ConversationID, SenderName: m.SenderName,
				Text: connector.ClipTrim(cmp.Or(m.Subject, m.Text), 160), Time: connector.RFC3339(m.Timestamp)}
		}
		out.Filters[i] = info
	}
	for i, f := range Fields {
		out.Fields[i] = FieldInfo{Name: f.Name, Title: f.Title, Type: f.Type, Ops: f.Ops(), Choices: f.Choices, About: f.About, Applies: f.Applies}
	}
	return out, "", nil
}

func filterInfo(f Filter) FilterInfo {
	out := FilterInfo{ID: f.ID, Title: f.Title, Action: f.Action, Conditions: make([]ConditionInfo, len(f.Conditions)), Enabled: f.Enabled, Position: f.Position,
		CreatedAt: connector.RFC3339(f.Created), UpdatedAt: connector.RFC3339(f.Updated)}
	for i, c := range f.Conditions {
		out.Conditions[i] = ConditionInfo(c)
	}
	return out
}

// conditions checks conditions a client wrote (see Check).
func (k *core) conditions(ctx context.Context, in []ConditionInfo) ([]Condition, error) {
	cs := make([]Condition, len(in))
	for i, c := range in {
		cs[i] = Condition(c)
	}
	return Check(ctx, k.mails, cs)
}

func (c *Connector) createFilter(ctx context.Context, in CreateFilterInput) (FilterOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return FilterOutput{}, "", err
	}
	f := Filter{Title: strings.TrimSpace(in.Title), Action: in.Action, Enabled: in.Enabled == nil || *in.Enabled}
	if f.Title == "" {
		return FilterOutput{}, "", api.Invalid("title is empty")
	}
	if f.Conditions, err = k.conditions(ctx, in.Conditions); err != nil {
		return FilterOutput{}, "", err
	}
	f, err = k.store.CreateFilter(ctx, f, in.Position)
	return FilterOutput{Filter: filterInfo(f)}, "", err
}

func (c *Connector) updateFilter(ctx context.Context, in UpdateFilterInput) (FilterOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return FilterOutput{}, "", err
	}
	ch := FilterChange{Title: trimmed(in.Title), Action: in.Action, Enabled: in.Enabled, Position: in.Position}
	if ch.Title != nil && *ch.Title == "" {
		return FilterOutput{}, "", api.Invalid("title cannot be empty")
	}
	if in.Conditions != nil {
		cs, err := k.conditions(ctx, *in.Conditions)
		if err != nil {
			return FilterOutput{}, "", err
		}
		ch.Conditions = &cs
	}
	f, err := k.store.UpdateFilter(ctx, in.FilterID, ch)
	if errors.Is(err, ErrNotFound) {
		return FilterOutput{}, "", api.NotFound("no filter rule %q; see attention_list_filters", in.FilterID)
	}
	return FilterOutput{Filter: filterInfo(f)}, "", err
}

func (c *Connector) deleteFilter(ctx context.Context, in FilterRef) (FilterOutput, string, error) {
	k, err := c.running()
	if err != nil {
		return FilterOutput{}, "", err
	}
	f, err := k.store.DeleteFilter(ctx, in.FilterID)
	if errors.Is(err, ErrNotFound) {
		return FilterOutput{}, "", api.NotFound("no filter rule %q; see attention_list_filters", in.FilterID)
	}
	return FilterOutput{Filter: filterInfo(f)}, "", err
}
