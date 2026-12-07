package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/event"
	"github.com/jannosiilbek/Middlebird/internal/reply"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/jannosiilbek/Middlebird/internal/task"
)

// --- wire types ---

// AgentInfo describes an agent in tool output.
type AgentInfo struct {
	Name         string           `json:"name" jsonschema:"The agent's ID, e.g. attention. Pass it as agent to the other agents tools."`
	Title        string           `json:"title" jsonschema:"The agent's name for people."`
	Description  string           `json:"description" jsonschema:"What the agent does."`
	Kind         string           `json:"kind" jsonschema:"background: runs on its own when new data needs it, and by agents_start_run, steered by its instructions, rules and the user's corrections; on_request: the assistant, which answers agents_ask, steered by its instructions, guides and the user's corrections."`
	Enabled      bool             `json:"enabled" jsonschema:"False while the user has paused the agent: a background agent does not run on its own (agents_start_run still runs it); an on-request agent refuses requests."`
	Model        string           `json:"model" jsonschema:"The Claude model it uses."`
	WatchSeconds int              `json:"watch_seconds" jsonschema:"How often, in seconds, a background agent checks for new data that needs a run; 0 never."`
	Effort       string           `json:"effort" jsonschema:"How thoroughly it works, from low to max (more thinking and more lookups cost more and take longer)."`
	Ready        bool             `json:"ready" jsonschema:"True if it can run now; false when Middlebird has no working Claude API key (see detail)."`
	Detail       string           `json:"detail,omitempty" jsonschema:"Why it is not ready, and what to do."`
	Instructions string           `json:"instructions" jsonschema:"Its current instructions (Markdown): the prompt it follows, which the user can rewrite with agents_update_agent. Empty when it takes none."`
	Custom       bool             `json:"instructions_custom" jsonschema:"True when the user rewrote its instructions; false while they are its defaults."`
	Guides       []GuideInfo      `json:"guides" jsonschema:"The kinds of work it does that the user instructs on their own (how they write replies, what a task holds), each with its current instructions; empty for none."`
	Rules        int              `json:"rules" jsonschema:"How many rules it has (enabled or not); background agents only."`
	Corrections  []CorrectionInfo `json:"corrections" jsonschema:"The kinds of correction of its work it learns from, which clients record with agents_create_example; empty when it learns from none."`
	RunningRun   string           `json:"running_run_id,omitempty" jsonschema:"ID of the run in progress, if one is."`
	LastRun      *RunInfo         `json:"last_run,omitempty" jsonschema:"Its latest run."`
}

// GuideInfo is a kind of work an agent does that the user instructs on
// its own.
type GuideInfo struct {
	Name         string `json:"name" jsonschema:"The guide's ID, e.g. reply. Pass it as guide to agents_update_agent."`
	Title        string `json:"title" jsonschema:"The work it covers, e.g. Replies."`
	About        string `json:"about" jsonschema:"When the agent follows it."`
	Instructions string `json:"instructions" jsonschema:"Its current instructions (Markdown)."`
	Custom       bool   `json:"instructions_custom" jsonschema:"True when the user rewrote them; false while they are the default."`
}

// CorrectionInfo is a kind of correction an agent learns from.
type CorrectionInfo struct {
	Kind  string `json:"kind" jsonschema:"The kind, as agents_create_example takes it."`
	About string `json:"about" jsonschema:"When a client records one and what its detail holds, as the agent reads it."`
}

// RuleInfo describes a rule in tool output.
type RuleInfo struct {
	ID        string `json:"id" jsonschema:"Rule ID. Pass it as rule_id to change or delete the rule."`
	Agent     string `json:"agent" jsonschema:"The agent that follows the rule."`
	Title     string `json:"title" jsonschema:"Short name of the rule."`
	Text      string `json:"text" jsonschema:"The instruction, in plain language (Markdown)."`
	Enabled   bool   `json:"enabled" jsonschema:"False if the agent ignores the rule for now."`
	Position  int    `json:"position" jsonschema:"Place in the agent's rules, from 0; the agent reads them in this order."`
	CreatedAt string `json:"created_at" jsonschema:"When the rule was added, RFC 3339 in UTC."`
	UpdatedAt string `json:"updated_at" jsonschema:"When the rule last changed, RFC 3339 in UTC."`
}

// ExampleInfo describes an example in tool output.
type ExampleInfo struct {
	ID      string          `json:"id" jsonschema:"Example ID. Pass it as example_id to delete the example."`
	Agent   string          `json:"agent" jsonschema:"The agent that learns from it."`
	Kind    string          `json:"kind" jsonschema:"What the user did: one of the agent's corrections (agents_list_agents)."`
	Subject string          `json:"subject,omitempty" jsonschema:"What it is about, e.g. a contact ID."`
	Title   string          `json:"title" jsonschema:"One-line summary of the case."`
	Detail  json.RawMessage `json:"detail,omitempty" jsonschema:"The case as the agent recorded it."`
	At      string          `json:"at" jsonschema:"When the user made the correction, RFC 3339 in UTC."`
}

// UsageInfo is what a run's model calls cost.
type UsageInfo struct {
	Calls            int     `json:"calls" jsonschema:"Model calls made."`
	InputTokens      int64   `json:"input_tokens" jsonschema:"Uncached input tokens."`
	OutputTokens     int64   `json:"output_tokens" jsonschema:"Output tokens, thinking included."`
	CacheReadTokens  int64   `json:"cache_read_tokens" jsonschema:"Input tokens read from the prompt cache."`
	CacheWriteTokens int64   `json:"cache_write_tokens" jsonschema:"Input tokens written to the prompt cache."`
	CostUSD          float64 `json:"cost_usd" jsonschema:"Estimated cost in US dollars at list prices."`
}

// RunInfo describes a run in tool output.
type RunInfo struct {
	ID         string         `json:"id" jsonschema:"Run ID. Pass it as run_id to agents_get_run."`
	Agent      string         `json:"agent" jsonschema:"The agent that ran."`
	Trigger    string         `json:"trigger" jsonschema:"change: new data needed it; manual: someone started it (agents_start_run); request: a client asked an on-request agent."`
	Status     string         `json:"status" jsonschema:"running, ok or error."`
	StartedAt  string         `json:"started_at" jsonschema:"RFC 3339 in UTC."`
	FinishedAt string         `json:"finished_at,omitempty" jsonschema:"RFC 3339 in UTC; omitted while running."`
	Model      string         `json:"model" jsonschema:"The Claude model it used."`
	Counts     map[string]int `json:"counts" jsonschema:"The agent's own tallies of what it did, e.g. linked and no_attention for attention."`
	Summary    string         `json:"summary,omitempty" jsonschema:"What the run did, in a sentence."`
	Error      string         `json:"error,omitempty" jsonschema:"Why the run failed."`
	Usage      UsageInfo      `json:"usage" jsonschema:"What its model calls cost."`
}

// CallInfo is one operation call a run made, from the audit log.
type CallInfo struct {
	Time       string          `json:"time" jsonschema:"When the call started, RFC 3339 in UTC."`
	Tool       string          `json:"tool" jsonschema:"The operation called."`
	Args       json.RawMessage `json:"args,omitempty" jsonschema:"Its arguments, with secrets redacted."`
	Outcome    string          `json:"outcome" jsonschema:"ok, error or denied."`
	Error      string          `json:"error,omitempty" jsonschema:"The error, if any."`
	DurationMS int64           `json:"duration_ms" jsonschema:"How long it took."`
}

// --- inputs and outputs ---

// AgentRef names an agent.
type AgentRef struct {
	Agent string `json:"agent" jsonschema:"The agent's name, e.g. attention."`
}

// ListAgentsInput is the input of agents_list_agents.
type ListAgentsInput struct{}

// ListAgentsOutput is the output of agents_list_agents.
type ListAgentsOutput struct {
	Agents []AgentInfo `json:"agents" jsonschema:"Every agent."`
}

// UpdateAgentInput is the input of agents_update_agent.
type UpdateAgentInput struct {
	AgentRef
	Enabled      *bool   `json:"enabled,omitempty" jsonschema:"false pauses the agent's own runs; true resumes them."`
	Model        *string `json:"model,omitempty" jsonschema:"Claude model ID, e.g. claude-opus-5-5 or claude-sonnet-5-5."`
	Instructions *string `json:"instructions,omitempty" jsonschema:"Its new instructions (Markdown), replacing the current ones whole; empty restores its defaults. With guide, the instructions of that guide."`
	Guide        string  `json:"guide,omitempty" jsonschema:"With instructions: the guide they are for (guides[].name in agents_list_agents), instead of the agent's own."`
	Effort       *string `json:"effort,omitempty" jsonschema:"How thoroughly it works: low, medium, high, xhigh or max; empty restores its default."`
}

// AgentOutput is the output of agents_update_agent.
type AgentOutput struct {
	Agent AgentInfo `json:"agent" jsonschema:"The agent as it is now."`
}

// ListRulesInput is the input of agents_list_rules.
type ListRulesInput struct {
	AgentRef
}

// ListRulesOutput is the output of agents_list_rules.
type ListRulesOutput struct {
	Rules []RuleInfo `json:"rules" jsonschema:"The agent's rules in order, disabled ones included."`
}

// CreateRuleInput is the input of agents_create_rule.
type CreateRuleInput struct {
	AgentRef
	Title    string `json:"title" jsonschema:"Short name of the rule, e.g. 'Newsletters are noise'."`
	Text     string `json:"text" jsonschema:"The instruction, in plain language (Markdown)."`
	Enabled  *bool  `json:"enabled,omitempty" jsonschema:"false adds it disabled. Default true."`
	Position *int   `json:"position,omitempty" jsonschema:"Where to put it, from 0. Default last."`
}

// RuleRef names a rule.
type RuleRef struct {
	AgentRef
	RuleID string `json:"rule_id" jsonschema:"The rule's ID."`
}

// UpdateRuleInput is the input of agents_update_rule.
type UpdateRuleInput struct {
	RuleRef
	Title    *string `json:"title,omitempty" jsonschema:"New title."`
	Text     *string `json:"text,omitempty" jsonschema:"New instruction text."`
	Enabled  *bool   `json:"enabled,omitempty" jsonschema:"false makes the agent ignore it; true again follows it."`
	Position *int    `json:"position,omitempty" jsonschema:"Move it to this place, from 0, shifting the others."`
}

// RuleOutput is the output of the tools that change a rule.
type RuleOutput struct {
	Rule RuleInfo `json:"rule" jsonschema:"The rule as it is now (as it was, for agents_delete_rule)."`
}

// ListExamplesInput is the input of agents_list_examples.
type ListExamplesInput struct {
	AgentRef
	Kinds   []string `json:"kinds,omitempty" jsonschema:"Only these kinds."`
	Subject string   `json:"subject,omitempty" jsonschema:"Only examples about this subject, e.g. a contact ID."`
	Limit   int      `json:"limit,omitempty" jsonschema:"Maximum examples to return, 1 to 200. Default 50."`
	connector.Page
}

// ListExamplesOutput is the output of agents_list_examples.
type ListExamplesOutput struct {
	Examples []ExampleInfo `json:"examples" jsonschema:"Examples, newest first. Runs see the newest 40."`
	connector.NextPage
}

// CreateExampleInput is the input of agents_create_example.
type CreateExampleInput struct {
	AgentRef
	Kind    string          `json:"kind" jsonschema:"What the user did: one of the agent's corrections (agents_list_agents), e.g. edited for task."`
	Subject string          `json:"subject,omitempty" jsonschema:"What it is about, e.g. a conversation ID. An example of the same kind about the same subject replaces the older one."`
	Title   string          `json:"title" jsonschema:"One-line summary of the case."`
	Detail  json.RawMessage `json:"detail,omitempty" jsonschema:"The case, as a JSON object holding what the kind's about names."`
}

// ExampleOutput is the output of agents_create_example.
type ExampleOutput struct {
	Example ExampleInfo `json:"example" jsonschema:"The example as recorded."`
}

// DeleteExampleInput is the input of agents_delete_example.
type DeleteExampleInput struct {
	AgentRef
	ExampleID string `json:"example_id" jsonschema:"The example's ID."`
}

// DeleteExampleOutput is the output of agents_delete_example.
type DeleteExampleOutput struct {
	Deleted bool `json:"deleted" jsonschema:"True when the example existed and is gone."`
}

// ListRunsInput is the input of agents_list_runs.
type ListRunsInput struct {
	AgentRef
	Statuses []string `json:"statuses,omitempty" jsonschema:"Only runs in these states: running, ok, error."`
	Triggers []string `json:"triggers,omitempty" jsonschema:"Only runs started this way: change, manual or request."`
	Limit    int      `json:"limit,omitempty" jsonschema:"Maximum runs to return, 1 to 100. Default 20."`
	connector.Page
}

// ListRunsOutput is the output of agents_list_runs.
type ListRunsOutput struct {
	Runs []RunInfo `json:"runs" jsonschema:"Runs, newest first."`
	connector.NextPage
}

// GetRunInput is the input of agents_get_run.
type GetRunInput struct {
	AgentRef
	RunID string `json:"run_id" jsonschema:"The run's ID."`
}

// GetRunOutput is the output of agents_get_run.
type GetRunOutput struct {
	Run   RunInfo           `json:"run" jsonschema:"The run with its outcome and cost."`
	Chats []ChatSummaryInfo `json:"chats" jsonschema:"The chats it worked in: its conversations with the model, step by step (agents_get_chat)."`
	Calls []CallInfo        `json:"calls" jsonschema:"Every operation it called, in order (up to 500), its own code's calls included, from the audit log."`
}

// AskInput is the input of agents_ask.
type AskInput struct {
	Text           string          `json:"text" jsonschema:"What the user asks, in their words."`
	ConversationID string          `json:"conversation_id,omitempty" jsonschema:"The conversation the user is looking at."`
	MessageID      string          `json:"message_id,omitempty" jsonschema:"The message in it the user picked. Omit for the latest message the user got."`
	AttentionID    string          `json:"attention_id,omitempty" jsonschema:"The attention the user is looking at (at_…)."`
	TaskID         string          `json:"task_id,omitempty" jsonschema:"The saved task the user is looking at; it brings the conversation it was made from."`
	EventID        string          `json:"event_id,omitempty" jsonschema:"The saved calendar event the user is looking at (calendar_list_events)."`
	ContactID      string          `json:"contact_id,omitempty" jsonschema:"The contact the user is looking at (contacts_list_contacts)."`
	Current        json.RawMessage `json:"current,omitempty" jsonschema:"What is on screen, as a JSON object the model reads as it is: the page (page, path), what its list shows (view), what is written in the composer (draft), and the task or event open in its editor with the user's unsaved edits (task, event: in the shape of this tool's task and event outputs; {} for a new one). The assistant writes those with its own tools."`
	ChatID         string          `json:"chat_id,omitempty" jsonschema:"The chat to continue (from an earlier answer or agents_list_chats). A new ID the client picked (ch_ and 8 to 64 letters, digits, - or _) starts a chat with it, so the client can follow its steps with agents_get_chat while the assistant works. Omit to start one."`
}

// AskOutput is the output of agents_ask.
type AskOutput struct {
	Answer string       `json:"answer" jsonschema:"What the assistant says to the user (Markdown)."`
	Draft  *reply.Draft `json:"draft,omitempty" jsonschema:"The message it wrote in the composer, for the conversation on screen: send it with inbox_reply, or edit it; nothing is sent."`
	Task   *task.Draft  `json:"task,omitempty" jsonschema:"The task it wrote in the editor, not saved: create it with todo_create_task (or, with existing, update that task with todo_update_task), passing from; for task_id, update that task."`
	Event  *event.Draft `json:"event,omitempty" jsonschema:"The whole event it wrote in the editor, not saved: save it with calendar_create_event, or for event_id the fields that differ with calendar_update_event."`
	Run    RunInfo      `json:"run" jsonschema:"The run that answered, with its cost."`
	Chat   ChatInfo     `json:"chat" jsonschema:"The chat with this ask, step by step; the calls the assistant wants to make that change something wait there (steps with held true; run or skip each with agents_answer_call)."`
}

// ChatInfo is a conversation with an agent, step by step.
type ChatInfo struct {
	ID        string     `json:"id" jsonschema:"Chat ID. Pass it as chat_id to continue it (agents_ask), delete it, or answer its calls."`
	Agent     string     `json:"agent" jsonschema:"The agent: assistant for the user's chats, a background agent for a case it worked on."`
	Subject   string     `json:"subject" jsonschema:"What it started about: task:<task ID>, event:<event ID>, conversation:<conversation ID>, contact:<contact ID>, or new: for nothing saved."`
	Title     string     `json:"title" jsonschema:"What the user asked first, or the case a background agent worked on."`
	Steps     []StepInfo `json:"steps" jsonschema:"Every step, oldest first."`
	CreatedAt string     `json:"created_at" jsonschema:"RFC 3339 in UTC."`
	UpdatedAt string     `json:"updated_at" jsonschema:"When it last changed, RFC 3339 in UTC."`
}

// StepInfo is one step of a chat.
type StepInfo struct {
	Seq     int             `json:"seq" jsonschema:"Its place in the chat."`
	Kind    string          `json:"kind" jsonschema:"user: what the model was given (text: the user's words, input: the case it read); reply: one reply of the model (with its cost), its parts the steps after it; thinking: the model's reasoning; text: what it said; call: a tool call (tool, input, output, status); server: a tool the API ran itself (tool search); error: what ended a run."`
	Text    string          `json:"text,omitempty" jsonschema:"The user's words, the reasoning, what the model said, or the error."`
	RunID   string          `json:"run_id,omitempty" jsonschema:"The run it belongs to (agents_get_run)."`
	CallID  string          `json:"call_id,omitempty" jsonschema:"A call's ID. Pass it as call_id to agents_answer_call for a held call."`
	Tool    string          `json:"tool,omitempty" jsonschema:"The tool called."`
	Input   json.RawMessage `json:"input,omitempty" jsonschema:"A call's input, or the case of a user step."`
	Output  string          `json:"output,omitempty" jsonschema:"What the model read back for a call."`
	IsError bool            `json:"is_error,omitempty" jsonschema:"True when the call failed or did not run."`
	Held    bool            `json:"held,omitempty" jsonschema:"True for a call held for the user, who runs or skips it."`
	Status  string          `json:"status,omitempty" jsonschema:"A call's state: ran, failed, refused (the background write policy), not_run; a held call pending (waits for the user), ran, failed (can be run again or skipped) or skipped."`
	Outcome string          `json:"outcome,omitempty" jsonschema:"What a held call returned once the user ran it, or its error."`
	CostUSD float64         `json:"cost_usd,omitempty" jsonschema:"What a reply cost, in US dollars at list prices."`
	At      string          `json:"at" jsonschema:"RFC 3339 in UTC."`
}

// ListChatsInput is the input of agents_list_chats.
type ListChatsInput struct {
	AgentRef
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"Only the chats about this conversation."`
	TaskID         string `json:"task_id,omitempty" jsonschema:"Only the chats about this task."`
	EventID        string `json:"event_id,omitempty" jsonschema:"Only the chats about this calendar event."`
	RunID          string `json:"run_id,omitempty" jsonschema:"Only the chats this run worked in."`
	Limit          int    `json:"limit,omitempty" jsonschema:"Max chats (1-200, default 50)."`
	Cursor         string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page."`
}

// ChatSummaryInfo is a chat in a list.
type ChatSummaryInfo struct {
	ID        string `json:"id" jsonschema:"Chat ID, for agents_get_chat or agents_ask chat_id."`
	Agent     string `json:"agent" jsonschema:"The agent."`
	Subject   string `json:"subject" jsonschema:"What it started about (see ChatInfo.subject)."`
	Title     string `json:"title" jsonschema:"What the user asked first, or the case."`
	Asks      int    `json:"asks" jsonschema:"How many times the user asked in it."`
	Calls     int    `json:"calls" jsonschema:"How many tool calls the model made in it."`
	Pending   int    `json:"pending" jsonschema:"Calls waiting for the user to run or skip."`
	CreatedAt string `json:"created_at" jsonschema:"RFC 3339 in UTC."`
	UpdatedAt string `json:"updated_at" jsonschema:"When it last changed, RFC 3339 in UTC."`
}

// ListChatsOutput is the output of agents_list_chats.
type ListChatsOutput struct {
	Chats []ChatSummaryInfo `json:"chats" jsonschema:"The chats, the one that changed last first."`
	connector.NextPage
}

// ChatRef names a chat.
type ChatRef struct {
	AgentRef
	ChatID string `json:"chat_id" jsonschema:"The chat's ID."`
}

// ChatOutput is the output of the tools that change a chat.
type ChatOutput struct {
	Chat ChatInfo `json:"chat" jsonschema:"The chat as it is now."`
}

// DeleteChatOutput is the output of agents_delete_chat.
type DeleteChatOutput struct {
	Deleted bool `json:"deleted" jsonschema:"True when the chat existed and is gone."`
}

// AnswerCallInput is the input of agents_answer_call.
type AnswerCallInput struct {
	ChatRef
	CallID string `json:"call_id" jsonschema:"The held call's ID."`
	Run    bool   `json:"run" jsonschema:"true runs the call now, as the caller of this tool and within its scopes; false skips it."`
	// Input is the call's input as the user edited it (a reply's text).
	Input json.RawMessage `json:"input,omitempty" jsonschema:"With run=true: the call's input as the user edited it (e.g. a reply's text), a JSON object in place of the held one; the same operation runs with it. Omit to run it as held."`
}

// AnswerCallOutput is the output of agents_answer_call.
type AnswerCallOutput struct {
	Call StepInfo `json:"call" jsonschema:"The call as it ended: ran, failed or skipped."`
	Chat ChatInfo `json:"chat" jsonschema:"The chat as it is now."`
}

// RunOutput is the output of agents_start_run.
type RunOutput struct {
	Run RunInfo `json:"run" jsonschema:"The run, which continues in the background; follow it with agents_get_run."`
}

// --- operations ---

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	local := "Reads and writes only Middlebird's own agents database. "
	statuses := api.Enum("statuses", agents.StatusRunning, agents.StatusOK, agents.StatusError)
	triggers := api.Enum("triggers", agents.TriggerChange, agents.TriggerManual, agents.TriggerRequest)
	return []api.Operation{
		api.New(api.Spec{
			Name:  "agents_list_agents",
			Route: "GET /v1/agents",
			Title: "List agents",
			Description: "Lists Middlebird's agents with whether they run on their own, their model, number of rules, the run in progress and the latest run, " +
				"and whether they can run (ready is false without a working Claude API key). " + local,
			Effect:  api.Read(false),
			Scope:   ScopeRead,
			NoAgent: true,
		}, c.listAgents),
		api.New(api.Spec{
			Name:  "agents_update_agent",
			Route: "PATCH /v1/agents/{agent}",
			Title: "Change an agent's settings",
			Description: "Pauses or resumes an agent (enabled), sets its Claude model, its effort, its instructions (the prompt it follows) or, with guide, the instructions of one of its guides; empty instructions restore the defaults. " +
				"Fields left out stay as they are. " + local,
			Effect:  api.WriteLocal(true, true),
			Input:   api.Schema[UpdateAgentInput](api.Refine(api.Required("agent"), api.Enum("effort", append([]string{""}, agents.Efforts...)...))),
			Scope:   ScopeWrite,
			NoAgent: true,
		}, c.updateAgent),
		api.New(api.Spec{
			Name:  "agents_list_rules",
			Route: "GET /v1/agents/{agent}/rules",
			Title: "List an agent's rules",
			Description: "Lists the rules an agent follows, in order, with their title, text and whether each is enabled. " +
				"Rules are the user's instructions to the agent in plain language; each can be edited, moved, disabled or deleted on its own. " + local,
			Effect:  api.Read(false),
			Input:   api.Schema[ListRulesInput](api.Required("agent")),
			Scope:   ScopeRead,
			NoAgent: true,
		}, c.listRules),
		api.New(api.Spec{
			Name:        "agents_create_rule",
			Route:       "POST /v1/agents/{agent}/rules",
			Title:       "Add a rule",
			Description: "Adds a rule to an agent, last unless position says otherwise. It applies from the agent's next run. " + local,
			Effect:      api.WriteLocal(false, false),
			Input:       api.Schema[CreateRuleInput](api.Required("agent", "title", "text")),
			Scope:       ScopeWrite,
			NoAgent:     true,
		}, c.createRule),
		api.New(api.Spec{
			Name:        "agents_update_rule",
			Route:       "PATCH /v1/agents/{agent}/rules/{rule_id}",
			Title:       "Change a rule",
			Description: "Changes a rule's title or text, enables or disables it, or moves it (position). Fields left out stay as they are. " + local,
			Effect:      api.WriteLocal(true, true),
			Input:       api.Schema[UpdateRuleInput](api.Required("agent", "rule_id")),
			Scope:       ScopeWrite,
			NoAgent:     true,
		}, c.updateRule),
		api.New(api.Spec{
			Name:        "agents_delete_rule",
			Route:       "DELETE /v1/agents/{agent}/rules/{rule_id}",
			Title:       "Delete a rule",
			Description: "Deletes a rule for good; disable it with agents_update_rule to keep it for later instead. " + local,
			Effect:      api.WriteLocal(true, true),
			Input:       api.Schema[RuleRef](api.Required("agent", "rule_id")),
			Scope:       ScopeWrite,
			NoAgent:     true,
		}, c.deleteRule),
		api.New(api.Spec{
			Name:        "agents_list_examples",
			Route:       "GET /v1/agents/{agent}/examples",
			Title:       "List an agent's examples",
			Description: "Lists the corrections the user made to an agent's work, newest first; the agent sees the newest 40 with its rules. " + local,
			Effect:      api.Read(false),
			Input:       api.Schema[ListExamplesInput](api.Refine(api.Required("agent"), api.Bounds("limit", 1, 200, 50))),
			Scope:       ScopeRead,
			NoAgent:     true,
		}, c.listExamples),
		api.New(api.Spec{
			Name:  "agents_create_example",
			Route: "POST /v1/agents/{agent}/examples",
			Title: "Add an example",
			Description: "Records a correction the user made to an agent's work, which the agent learns from on its next runs; " +
				"one of the same kind about the same subject replaces the older one. Each agent lists the kinds it learns from in agents_list_agents (corrections), with when to record each. " + local,
			Effect:  api.WriteLocal(false, true),
			Input:   api.Schema[CreateExampleInput](api.Required("agent", "kind", "title")),
			Scope:   ScopeWrite,
			NoAgent: true,
		}, c.createExample),
		api.New(api.Spec{
			Name:        "agents_delete_example",
			Route:       "DELETE /v1/agents/{agent}/examples/{example_id}",
			Title:       "Delete an example",
			Description: "Deletes a correction so the agent stops learning from it. " + local,
			Effect:      api.WriteLocal(true, true),
			Input:       api.Schema[DeleteExampleInput](api.Required("agent", "example_id")),
			Scope:       ScopeWrite,
			NoAgent:     true,
		}, c.deleteExample),
		api.New(api.Spec{
			Name:        "agents_list_runs",
			Route:       "GET /v1/agents/{agent}/runs",
			Title:       "List an agent's runs",
			Description: "Lists an agent's runs, newest first, with how each started, how it ended, what it did and what it cost. " + local,
			Effect:      api.Read(false),
			Input:       api.Schema[ListRunsInput](api.Refine(api.Required("agent"), statuses, triggers, api.Bounds("limit", 1, 100, 20))),
			Scope:       ScopeRead,
			NoAgent:     true,
		}, c.listRuns),
		api.New(api.Spec{
			Name:        "agents_get_run",
			Route:       "GET /v1/agents/{agent}/runs/{run_id}",
			Title:       "Get a run",
			Description: "Returns one run with the chats it worked in (its conversations with the model, step by step: agents_get_chat) and every operation call it made (from the audit log), in order. " + local,
			Effect:      api.Read(false),
			Input:       api.Schema[GetRunInput](api.Required("agent", "run_id")),
			Scope:       ScopeRead,
			NoAgent:     true,
		}, c.getRun),
		api.New(api.Spec{
			Name:  "agents_start_run",
			Route: "POST /v1/agents/{agent}/runs",
			Title: "Run an agent now",
			Description: "Starts a full run of a background agent now, even while it is paused, and returns at once; the run continues in the background. " +
				"Fails while the agent is already running or when Middlebird has no working Claude API key. Runs call the Claude API, which costs money.",
			Effect:  api.Effect{OpenWorld: true},
			Input:   api.Schema[AgentRef](api.Required("agent")),
			Scope:   ScopeWrite,
			NoAgent: true,
		}, c.startRun),
		api.New(api.Spec{
			Name:  "agents_ask",
			Route: "POST /v1/agents/ask",
			Title: "Ask the assistant",
			Description: "Has the assistant do what the user asks (text) about what they are looking at (the subject IDs and current: what is on screen), following its instructions, its guides and the user's past corrections, and returns its answer. " +
				"It works with every Middlebird tool: it reads the subject and looks up what bears on it (the calendar on a proposed day, the person's other conversations, open tasks). " +
				"What it proposes for the screen comes back unsaved: the reply in the composer (draft), the task or event in the editor (task, event). " +
				"Calls that would change something do not run: they are held for the user in the chat (steps with held true; run or skip each with agents_answer_call), " +
				"and the chat goes on with chat_id. Every step (the model's reasoning, what it said, each tool call with its result) is kept in the chat as it happens. " +
				"Each call is one run (agents_list_runs). Calls the Claude API, which costs money and can take a minute.",
			Effect:  api.Effect{OpenWorld: true},
			Input:   api.Schema[AskInput](api.Required("text")),
			Scope:   ScopeWrite,
			NoAgent: true,
		}, c.ask),
		api.New(api.Spec{
			Name:  "agents_list_chats",
			Route: "GET /v1/agents/{agent}/chats",
			Title: "List an agent's chats",
			Description: "Lists an agent's chats, the one that changed last first: the user's chats with the assistant (agents_ask), or the cases a background agent worked on, each with its title, how many asks and tool calls it holds and the calls waiting for the user. " +
				"conversation_id, task_id, event_id or run_id keep the chats about that item or of that run. " + local,
			Effect:  api.Read(false),
			Input:   api.Schema[ListChatsInput](api.Refine(api.Required("agent"), api.Bounds("limit", 1, 200, 50))),
			Scope:   ScopeRead,
			NoAgent: true,
		}, c.listChats),
		api.New(api.Spec{
			Name:        "agents_get_chat",
			Route:       "GET /v1/agents/{agent}/chats/{chat_id}",
			Title:       "Get a chat",
			Description: "Returns a chat step by step: what the model was given, its reasoning, what it said, every tool call with its input and result, the calls it held for the user and how they ended, and what ended a run. " + local,
			Effect:      api.Read(false),
			Input:       api.Schema[ChatRef](api.Required("agent", "chat_id")),
			Scope:       ScopeRead,
			NoAgent:     true,
		}, c.getChat),
		api.New(api.Spec{
			Name:        "agents_delete_chat",
			Route:       "DELETE /v1/agents/{agent}/chats/{chat_id}",
			Title:       "Delete a chat",
			Description: "Deletes a chat with all its steps; a pending call can then no longer run. " + local,
			Effect:      api.WriteLocal(true, true),
			Input:       api.Schema[ChatRef](api.Required("agent", "chat_id")),
			Scope:       ScopeWrite,
			NoAgent:     true,
		}, c.deleteChat),
		api.New(api.Spec{
			Name:  "agents_answer_call",
			Route: "POST /v1/agents/{agent}/chats/{chat_id}/calls/{call_id}",
			Title: "Run or skip a held call",
			Description: "Answers a call an agent held for the user in a chat: run=true runs the operation now, once, as the caller of this tool and within its scopes " +
				"(so the caller needs the operation's scope too), with input in place of the held one when the user edited it, and records what it returned; run=false skips it. The assistant reads the outcome with the next ask. " +
				"A failed call can be answered again: run=true tries it again (with the edited input), run=false drops it. " +
				"Fails with a conflict when the call already ran or was skipped.",
			Effect:  api.Write(false, false),
			Input:   api.Schema[AnswerCallInput](api.Required("agent", "chat_id", "call_id", "run")),
			Scope:   ScopeWrite,
			NoAgent: true,
		}, c.answerCall),
	}
}

// --- handlers ---

func (c *Connector) listAgents(ctx context.Context, _ ListAgentsInput) (ListAgentsOutput, string, error) {
	rt, err := c.runtime()
	if err != nil {
		return ListAgentsOutput{}, "", err
	}
	out := ListAgentsOutput{Agents: []AgentInfo{}}
	for _, a := range rt.Agents() {
		info, err := agentInfo(ctx, rt, a)
		if err != nil {
			return out, "", err
		}
		out.Agents = append(out.Agents, info)
	}
	return out, "", nil
}

func agentInfo(ctx context.Context, rt *agents.Runtime, a agents.Agent) (AgentInfo, error) {
	i := a.Info()
	st, err := rt.Settings(ctx, a)
	if err != nil {
		return AgentInfo{}, err
	}
	rules, err := rt.Store.Rules(ctx, i.Name, false)
	if err != nil {
		return AgentInfo{}, err
	}
	ready, why := rt.Model.Ready(i.Name)
	out := AgentInfo{
		Name: i.Name, Title: i.Title, Description: i.Description, Kind: agents.KindOf(a), Enabled: st.Enabled, Model: st.Model,
		WatchSeconds: int(i.Watch / time.Second), Effort: agents.EffortOf(i, st), Ready: ready, Detail: why,
		Instructions: agents.Instructions(a, st), Custom: st.Instructions != "", Rules: len(rules),
		Guides: make([]GuideInfo, len(i.Guides)), Corrections: make([]CorrectionInfo, len(i.Corrections)),
	}
	saved, err := rt.Store.Guides(ctx, i.Name)
	if err != nil {
		return AgentInfo{}, err
	}
	for j, g := range i.Guides {
		out.Guides[j] = GuideInfo{Name: g.Name, Title: g.Title, About: g.About, Instructions: cmp.Or(saved[g.Name], g.Default), Custom: saved[g.Name] != ""}
	}
	for j, x := range i.Corrections {
		out.Corrections[j] = CorrectionInfo{Kind: x.Kind, About: x.About}
	}
	out.RunningRun = rt.Running(i.Name)
	if last, ok, err := rt.Store.LastRun(ctx, i.Name); err != nil {
		return out, err
	} else if ok {
		ri := runInfo(last)
		out.LastRun = &ri
	}
	return out, nil
}

func (c *Connector) updateAgent(ctx context.Context, in UpdateAgentInput) (AgentOutput, string, error) {
	rt, a, err := c.agent(in.Agent)
	if err != nil {
		return AgentOutput{}, "", err
	}
	st, err := rt.Settings(ctx, a)
	if err != nil {
		return AgentOutput{}, "", err
	}
	if in.Enabled != nil {
		st.Enabled = *in.Enabled
	}
	if in.Model != nil {
		if !strings.HasPrefix(*in.Model, "claude-") {
			return AgentOutput{}, "", api.Invalid("model %q is not a Claude model ID (claude-…)", *in.Model)
		}
		st.Model = *in.Model
	}
	if in.Guide != "" {
		if in.Instructions == nil {
			return AgentOutput{}, "", api.Invalid("guide needs instructions")
		}
		i := slices.IndexFunc(a.Info().Guides, func(g agents.Guide) bool { return g.Name == in.Guide })
		if i < 0 {
			return AgentOutput{}, "", api.Invalid("%s has no guide %q; see guides in agents_list_agents", in.Agent, in.Guide)
		}
		// The default is stored as none, so it follows Middlebird's updates.
		text := strings.TrimSpace(*in.Instructions)
		if text == strings.TrimSpace(a.Info().Guides[i].Default) {
			text = ""
		}
		if err := rt.Store.PutGuide(ctx, in.Agent, in.Guide, text); err != nil {
			return AgentOutput{}, "", err
		}
		in.Instructions = nil
	}
	if in.Instructions != nil {
		if a.Info().Instructions == "" {
			return AgentOutput{}, "", api.Invalid("%s takes no instructions", in.Agent)
		}
		// The defaults are stored as "", so they follow Middlebird's updates.
		st.Instructions = strings.TrimSpace(*in.Instructions)
		if st.Instructions == strings.TrimSpace(a.Info().Instructions) {
			st.Instructions = ""
		}
	}
	if in.Effort != nil {
		if *in.Effort != "" && !slices.Contains(agents.Efforts, *in.Effort) {
			return AgentOutput{}, "", api.Invalid("effort %q is not one of %s", *in.Effort, strings.Join(agents.Efforts, ", "))
		}
		st.Effort = *in.Effort
	}
	if err := rt.Store.PutSettings(ctx, in.Agent, st); err != nil {
		return AgentOutput{}, "", err
	}
	info, err := agentInfo(ctx, rt, a)
	return AgentOutput{Agent: info}, "", err
}

func (c *Connector) agent(name string) (*agents.Runtime, agents.Agent, error) {
	rt, err := c.runtime()
	if err != nil {
		return nil, nil, err
	}
	a, err := rt.Agent(name)
	return rt, a, err
}

func ruleInfo(r agents.Rule) RuleInfo {
	return RuleInfo{ID: r.ID, Agent: r.Agent, Title: r.Title, Text: r.Text, Enabled: r.Enabled, Position: r.Position,
		CreatedAt: connector.RFC3339(r.Created), UpdatedAt: connector.RFC3339(r.Updated)}
}

func (c *Connector) listRules(ctx context.Context, in ListRulesInput) (ListRulesOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return ListRulesOutput{}, "", err
	}
	rs, err := rt.Store.Rules(ctx, in.Agent, false)
	out := ListRulesOutput{Rules: make([]RuleInfo, len(rs))}
	for i, r := range rs {
		out.Rules[i] = ruleInfo(r)
	}
	return out, "", err
}

func (c *Connector) createRule(ctx context.Context, in CreateRuleInput) (RuleOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return RuleOutput{}, "", err
	}
	r, err := rt.Store.CreateRule(ctx, in.Agent, strings.TrimSpace(in.Title), strings.TrimSpace(in.Text), in.Enabled == nil || *in.Enabled, in.Position)
	return RuleOutput{Rule: ruleInfo(r)}, "", err
}

// rule checks that rule ref exists and belongs to its agent.
func (c *Connector) rule(ctx context.Context, ref RuleRef) (*agents.Runtime, error) {
	rt, _, err := c.agent(ref.Agent)
	if err != nil {
		return nil, err
	}
	r, err := rt.Store.Rule(ctx, ref.RuleID)
	if errors.Is(err, agents.ErrNotFound) || (err == nil && r.Agent != ref.Agent) {
		return nil, api.NotFound("agent %s has no rule %q; see agents_list_rules", ref.Agent, ref.RuleID)
	}
	return rt, err
}

func (c *Connector) updateRule(ctx context.Context, in UpdateRuleInput) (RuleOutput, string, error) {
	rt, err := c.rule(ctx, in.RuleRef)
	if err != nil {
		return RuleOutput{}, "", err
	}
	for _, p := range []**string{&in.Title, &in.Text} {
		if *p != nil {
			v := strings.TrimSpace(**p)
			if v == "" {
				return RuleOutput{}, "", api.Invalid("title and text cannot be empty")
			}
			*p = &v
		}
	}
	r, err := rt.Store.UpdateRule(ctx, in.RuleID, agents.RuleChange{Title: in.Title, Text: in.Text, Enabled: in.Enabled, Position: in.Position})
	return RuleOutput{Rule: ruleInfo(r)}, "", err
}

func (c *Connector) deleteRule(ctx context.Context, in RuleRef) (RuleOutput, string, error) {
	rt, err := c.rule(ctx, in)
	if err != nil {
		return RuleOutput{}, "", err
	}
	r, err := rt.Store.DeleteRule(ctx, in.RuleID)
	return RuleOutput{Rule: ruleInfo(r)}, "", err
}

func (c *Connector) listExamples(ctx context.Context, in ListExamplesInput) (ListExamplesOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return ListExamplesOutput{}, "", err
	}
	xs, next, err := rt.Store.Examples(ctx, agents.ExampleQuery{Agent: in.Agent, Kinds: in.Kinds, Subject: in.Subject, Limit: in.Limit, Cursor: in.Cursor})
	if err != nil {
		return ListExamplesOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out := ListExamplesOutput{Examples: make([]ExampleInfo, len(xs)), NextPage: connector.NextPage{NextCursor: next}}
	for i, x := range xs {
		out.Examples[i] = exampleInfo(x)
	}
	return out, "", nil
}

func exampleInfo(x agents.Example) ExampleInfo {
	return ExampleInfo{ID: x.ID, Agent: x.Agent, Kind: x.Kind, Subject: x.Subject, Title: x.Title, Detail: x.Detail, At: connector.RFC3339(x.At)}
}

func (c *Connector) createExample(ctx context.Context, in CreateExampleInput) (ExampleOutput, string, error) {
	rt, a, err := c.agent(in.Agent)
	if err != nil {
		return ExampleOutput{}, "", err
	}
	x := agents.Example{Agent: in.Agent, Kind: strings.TrimSpace(in.Kind), Subject: in.Subject, Title: strings.TrimSpace(in.Title), Detail: in.Detail}
	kinds := make([]string, 0, len(a.Info().Corrections))
	for _, k := range a.Info().Corrections {
		kinds = append(kinds, k.Kind)
	}
	switch {
	case len(kinds) == 0:
		return ExampleOutput{}, "", api.Invalid("the %s agent learns from no corrections", in.Agent)
	case !slices.Contains(kinds, x.Kind):
		return ExampleOutput{}, "", api.Invalid("kind must be one of %s", strings.Join(kinds, ", "))
	case x.Title == "":
		return ExampleOutput{}, "", api.Invalid("title cannot be empty")
	}
	if len(x.Detail) > 0 && !json.Valid(x.Detail) {
		return ExampleOutput{}, "", api.Invalid("detail is not JSON")
	}
	x, err = rt.Store.AddExample(ctx, x)
	return ExampleOutput{Example: exampleInfo(x)}, "", err
}

func (c *Connector) deleteExample(ctx context.Context, in DeleteExampleInput) (DeleteExampleOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return DeleteExampleOutput{}, "", err
	}
	n, err := rt.Store.DeleteExamples(ctx, in.Agent, []string{in.ExampleID})
	return DeleteExampleOutput{Deleted: n > 0}, "", err
}

func runInfo(r agents.RunRecord) RunInfo {
	return RunInfo{
		ID: r.ID, Agent: r.Agent, Trigger: r.Trigger, Status: r.Status, StartedAt: connector.RFC3339(r.Started), FinishedAt: connector.RFC3339(r.Finished),
		Model: r.Model, Counts: r.Counts, Summary: r.Summary, Error: r.Error,
		Usage: UsageInfo{Calls: r.Usage.Calls, InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens,
			CacheReadTokens: r.Usage.CacheReadTokens, CacheWriteTokens: r.Usage.CacheWriteTokens, CostUSD: r.Usage.CostUSD},
	}
}

func (c *Connector) listRuns(ctx context.Context, in ListRunsInput) (ListRunsOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return ListRunsOutput{}, "", err
	}
	rs, next, err := rt.Store.Runs(ctx, agents.RunQuery{Agents: []string{in.Agent}, Statuses: in.Statuses, Triggers: in.Triggers, Limit: in.Limit, Cursor: in.Cursor})
	if err != nil {
		return ListRunsOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out := ListRunsOutput{Runs: make([]RunInfo, len(rs)), NextPage: connector.NextPage{NextCursor: next}}
	for i, r := range rs {
		out.Runs[i] = runInfo(r)
	}
	return out, "", nil
}

// MaxCalls is how many calls agents_get_run returns.
const MaxCalls = 500

func (c *Connector) getRun(ctx context.Context, in GetRunInput) (GetRunOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return GetRunOutput{}, "", err
	}
	r, err := rt.Store.GetRun(ctx, in.RunID)
	if errors.Is(err, agents.ErrNotFound) || (err == nil && r.Agent != in.Agent) {
		return GetRunOutput{}, "", api.NotFound("agent %s has no run %q; see agents_list_runs", in.Agent, in.RunID)
	}
	if err != nil {
		return GetRunOutput{}, "", err
	}
	c.mu.Lock()
	dir := c.dataDir
	c.mu.Unlock()
	// Entries are newest first; the run's calls lie after it started.
	es, _, err := audit.Read(dir, audit.Query{Run: r.ID, After: r.Started.Add(-time.Second), Limit: MaxCalls})
	if err != nil {
		return GetRunOutput{}, "", fmt.Errorf("reading the audit log: %w", err)
	}
	cs, _, err := rt.Store.Chats(ctx, agents.ChatQuery{Run: r.ID, Limit: 200})
	if err != nil {
		return GetRunOutput{}, "", err
	}
	out := GetRunOutput{Run: runInfo(r), Chats: make([]ChatSummaryInfo, len(cs)), Calls: make([]CallInfo, len(es))}
	for i, x := range cs {
		out.Chats[i] = summaryInfo(x)
	}
	for i, e := range es {
		out.Calls[len(es)-1-i] = CallInfo{Time: connector.RFC3339(e.Time), Tool: e.Tool, Args: e.Args, Outcome: e.Outcome, Error: e.Error, DurationMS: e.DurationMS}
	}
	return out, "", nil
}

func (c *Connector) startRun(ctx context.Context, in AgentRef) (RunOutput, string, error) {
	rt, err := c.runtime()
	if err != nil {
		return RunOutput{}, "", err
	}
	r, err := rt.Start(ctx, in.Agent, agents.TriggerManual)
	return RunOutput{Run: runInfo(r)}, "", err
}

func (c *Connector) ask(ctx context.Context, in AskInput) (AskOutput, string, error) {
	rt, err := c.runtime()
	if err != nil {
		return AskOutput{}, "", err
	}
	req := agents.Request{
		Subject: agents.Subject{ConversationID: in.ConversationID, MessageID: in.MessageID, AttentionID: in.AttentionID, TaskID: in.TaskID, EventID: in.EventID, ContactID: in.ContactID},
		Text:    in.Text, Current: in.Current, ChatID: in.ChatID,
	}
	res, rec, err := rt.Ask(ctx, req)
	out := AskOutput{Answer: res.Answer, Run: runInfo(rec), Chat: chatInfo(res.Chat)}
	if v, ok := res.Work[reply.ToolName].(reply.Draft); ok {
		out.Draft = &v
	}
	if v, ok := res.Work[task.ToolName].(task.Draft); ok {
		out.Task = &v
	}
	if v, ok := res.Work[event.ToolName].(event.Draft); ok {
		out.Event = &v
	}
	return out, cmp.Or(res.Answer, rec.Summary), err
}

func chatInfo(ch agents.Chat) ChatInfo {
	out := ChatInfo{ID: ch.ID, Agent: ch.Agent, Subject: ch.Subject, Title: ch.Title, Steps: make([]StepInfo, len(ch.Steps)),
		CreatedAt: connector.RFC3339(ch.Created), UpdatedAt: connector.RFC3339(ch.Updated)}
	for i, s := range ch.Steps {
		out.Steps[i] = stepInfo(s)
	}
	return out
}

func stepInfo(s agents.Step) StepInfo {
	return StepInfo{Seq: s.Seq, Kind: s.Kind, Text: s.Text, RunID: s.RunID, CallID: s.CallID, Tool: s.Tool, Input: s.Input, Output: s.Output,
		IsError: s.IsError, Held: s.Held, Status: s.Status, Outcome: s.Outcome, CostUSD: s.Usage.CostUSD, At: connector.RFC3339(s.At)}
}

func summaryInfo(x agents.ChatSummary) ChatSummaryInfo {
	return ChatSummaryInfo{ID: x.ID, Agent: x.Agent, Subject: x.Subject, Title: x.Title, Asks: x.Asks, Calls: x.Calls, Pending: x.Pending,
		CreatedAt: connector.RFC3339(x.Created), UpdatedAt: connector.RFC3339(x.Updated)}
}

func (c *Connector) listChats(ctx context.Context, in ListChatsInput) (ListChatsOutput, string, error) {
	rt, _, err := c.agent(in.Agent)
	if err != nil {
		return ListChatsOutput{}, "", err
	}
	subject, n := "", 0
	for _, id := range []string{in.ConversationID, in.TaskID, in.EventID} {
		if id != "" {
			n++
		}
	}
	if n > 1 {
		return ListChatsOutput{}, "", api.Invalid("give one of conversation_id, task_id and event_id")
	}
	if n == 1 {
		subject = agents.Subject{ConversationID: in.ConversationID, TaskID: in.TaskID, EventID: in.EventID}.Key()
	}
	cs, next, err := rt.Store.Chats(ctx, agents.ChatQuery{Agent: in.Agent, Subject: subject, Run: in.RunID, Limit: in.Limit, Cursor: in.Cursor})
	if err != nil {
		return ListChatsOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out := ListChatsOutput{Chats: make([]ChatSummaryInfo, len(cs)), NextPage: connector.NextPage{NextCursor: next}}
	for i, x := range cs {
		out.Chats[i] = summaryInfo(x)
	}
	return out, "", nil
}

// chat is chat ref, or a not-found error when its agent has none.
func (c *Connector) chat(ctx context.Context, ref ChatRef) (*agents.Runtime, agents.Chat, error) {
	rt, _, err := c.agent(ref.Agent)
	if err != nil {
		return nil, agents.Chat{}, err
	}
	ch, err := rt.Store.Chat(ctx, ref.ChatID)
	if errors.Is(err, agents.ErrNotFound) || (err == nil && ch.Agent != ref.Agent) {
		return rt, agents.Chat{}, api.NotFound("agent %s has no chat %q; see agents_list_chats", ref.Agent, ref.ChatID)
	}
	return rt, ch, err
}

func (c *Connector) getChat(ctx context.Context, in ChatRef) (ChatOutput, string, error) {
	_, ch, err := c.chat(ctx, in)
	return ChatOutput{Chat: chatInfo(ch)}, "", err
}

func (c *Connector) deleteChat(ctx context.Context, in ChatRef) (DeleteChatOutput, string, error) {
	rt, _, err := c.chat(ctx, in)
	switch {
	case api.KindOf(err) == api.KindNotFound && rt != nil:
		return DeleteChatOutput{}, "", nil
	case err != nil:
		return DeleteChatOutput{}, "", err
	}
	if err := rt.Store.DeleteChat(ctx, in.ChatID); err != nil {
		return DeleteChatOutput{}, "", err
	}
	return DeleteChatOutput{Deleted: true}, "", nil
}

func (c *Connector) answerCall(ctx context.Context, in AnswerCallInput) (AnswerCallOutput, string, error) {
	rt, _, err := c.chat(ctx, in.ChatRef)
	if err != nil {
		return AnswerCallOutput{}, "", err
	}
	status := agents.CallSkipped
	if in.Run {
		status = agents.CallRan
	}
	var edited json.RawMessage
	if in.Run && len(in.Input) > 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(in.Input, &obj); err != nil || obj == nil {
			return AnswerCallOutput{}, "", api.Invalid("input must be a JSON object: the call's input as edited")
		}
		edited = in.Input
	}
	call, err := rt.Store.ClaimCall(ctx, in.ChatID, in.CallID, status, edited)
	if errors.Is(err, agents.ErrNotFound) {
		return AnswerCallOutput{}, "", api.NotFound("chat %s has no held call %q", in.ChatID, in.CallID)
	}
	if err != nil {
		return AnswerCallOutput{}, "", err
	}
	if in.Run {
		// It runs as the user who said so, within their scopes, and is
		// audited as theirs.
		var res json.RawMessage
		if err := rt.Ops.Call(ctx, api.CallerOf(ctx), call.Tool, call.Input, &res); err != nil {
			call.Status, call.Outcome = agents.CallFailed, err.Error()
		} else {
			call.Outcome = connector.Clip(string(res), maxCallOutput)
		}
		if err := rt.Store.FinishCall(context.WithoutCancel(ctx), in.ChatID, in.CallID, call.Status, call.Outcome); err != nil {
			return AnswerCallOutput{}, "", err
		}
	}
	ch, err := rt.Store.Chat(ctx, in.ChatID)
	if err != nil {
		return AnswerCallOutput{}, "", err
	}
	return AnswerCallOutput{Call: stepInfo(call), Chat: chatInfo(ch)}, call.Tool + ": " + call.Status, nil
}

// maxCallOutput clips what a held call returned, as kept in its chat.
const maxCallOutput = 4000
