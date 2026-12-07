package todo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

// --- wire types ---

// TaskInfo describes a task in tool output.
type TaskInfo struct {
	ID          string     `json:"id" jsonschema:"Task ID, unique across Middlebird. Pass it as task_id to the other todo tools."`
	Title       string     `json:"title" jsonschema:"The task's title."`
	Notes       string     `json:"notes,omitempty" jsonschema:"The task's notes."`
	URL         string     `json:"url,omitempty" jsonschema:"Link attached to the task (Reminders only)."`
	Due         string     `json:"due,omitempty" jsonschema:"When the task is due: YYYY-MM-DD for a day, or RFC 3339 for a time of day. Omitted when there is no due date."`
	Overdue     bool       `json:"overdue" jsonschema:"True for open tasks past their due time, or past the end of their due day."`
	Priority    string     `json:"priority" jsonschema:"none, low, medium or high."`
	Completed   bool       `json:"completed" jsonschema:"True if the task is done."`
	CompletedAt string     `json:"completed_at,omitempty" jsonschema:"When the task was completed, RFC 3339 in UTC."`
	ListID      string     `json:"list_id" jsonschema:"ID of the task's list."`
	List        string     `json:"list" jsonschema:"Title of the task's list."`
	Account     string     `json:"account" jsonschema:"Account ID the task belongs to, e.g. reminders:icloud or gtasks:work."`
	Source      string     `json:"source" jsonschema:"Task app: reminders (Apple Reminders) or gtasks (Google Tasks)."`
	ParentID    string     `json:"parent_id,omitempty" jsonschema:"ID of the parent task, for subtasks."`
	From        *todo.From `json:"from,omitempty" jsonschema:"The message the task was made from, when it was made in Middlebird (with from on todo_create_task)."`
	CreatedAt   string     `json:"created_at,omitempty" jsonschema:"When the task was created, RFC 3339 in UTC."`
	UpdatedAt   string     `json:"updated_at,omitempty" jsonschema:"When the task last changed, RFC 3339 in UTC."`
}

// ListInfo describes a list in tool output.
type ListInfo struct {
	ID      string `json:"id" jsonschema:"List ID. Pass it (or the title) as list to the other todo tools."`
	Title   string `json:"title" jsonschema:"The list's title."`
	Default bool   `json:"default" jsonschema:"True for the account's default list for new tasks."`
	Open    int    `json:"open" jsonschema:"Open (not completed) tasks in the list."`
	Overdue int    `json:"overdue" jsonschema:"Open tasks that are overdue."`
}

// CapabilitiesInfo says which fields a source stores.
type CapabilitiesInfo struct {
	DueTime  bool `json:"due_time" jsonschema:"True if tasks can be due at a time of day, not only on a date."`
	Priority bool `json:"priority" jsonschema:"True if tasks have a priority."`
	URL      bool `json:"url" jsonschema:"True if tasks have a URL field."`
	Subtasks bool `json:"subtasks" jsonschema:"True if Middlebird can read and set subtasks (parent_id)."`
}

// AccountInfo describes an account in tool output.
type AccountInfo struct {
	Source       string           `json:"source" jsonschema:"Task app: reminders or gtasks."`
	SourceTitle  string           `json:"source_title" jsonschema:"The task app's name, e.g. Apple Reminders."`
	Account      string           `json:"account" jsonschema:"Account ID, e.g. reminders:icloud or gtasks:work. Pass it (or its alias) as account to the other tools."`
	Alias        string           `json:"alias" jsonschema:"Account alias, the part after the colon."`
	Name         string           `json:"name" jsonschema:"The account as the user knows it: an email address or the source's account name."`
	State        string           `json:"state" jsonschema:"starting: connecting; ok: synced and following changes; auth_error: access was denied or revoked, see detail for what the user must do; error: other problem, see detail (Middlebird retries); not_logged_in: in the index but no longer connected."`
	Detail       string           `json:"detail" jsonschema:"Human-readable explanation of the state."`
	LastSyncedAt string           `json:"last_synced_at,omitempty" jsonschema:"When Middlebird last synced the account, RFC 3339 in UTC."`
	Capabilities CapabilitiesInfo `json:"capabilities" jsonschema:"Which task fields this task app stores."`
	Lists        []ListInfo       `json:"lists" jsonschema:"The account's lists, default list first."`
}

// UpdateInfo is one change in todo_get_updates output.
type UpdateInfo struct {
	Change string   `json:"change" jsonschema:"new, updated, completed, reopened or deleted."`
	Task   TaskInfo `json:"task" jsonschema:"The task as it is now (as it was last seen, for deleted tasks)."`
}

// --- inputs and outputs ---

// ListAccountsInput is the input of todo_list_accounts.
type ListAccountsInput struct {
	Sources []string `json:"sources,omitempty" jsonschema:"Only these task apps. Omit for all your token may read."`
}

// ListAccountsOutput is the output of todo_list_accounts.
type ListAccountsOutput struct {
	Accounts []AccountInfo `json:"accounts" jsonschema:"Accounts per task app, with their lists."`
}

// Filters select tasks in todo_list_tasks and todo_get_updates.
type Filters struct {
	Sources  []string `json:"sources,omitempty" jsonschema:"Only these task apps: reminders, gtasks. Omit for every one your token may read."`
	Accounts []string `json:"accounts,omitempty" jsonschema:"Only these accounts, by ID (gtasks:work) or alias (work)."`
}

// ListTasksInput is the input of todo_list_tasks.
type ListTasksInput struct {
	Filters
	Query          string   `json:"query,omitempty" jsonschema:"Words to find in title and notes; every word must match as a word prefix, accents ignored. Results are then ranked by relevance."`
	Lists          []string `json:"lists,omitempty" jsonschema:"Only these lists, by ID or title."`
	Status         string   `json:"status,omitempty" jsonschema:"open (default), completed or all."`
	DueAfter       string   `json:"due_after,omitempty" jsonschema:"Only tasks due at or after this date (YYYY-MM-DD, start of that day) or time (RFC 3339). Leaves out tasks without a due date."`
	DueBefore      string   `json:"due_before,omitempty" jsonschema:"Only tasks due before this date (YYYY-MM-DD, start of that day, so pass tomorrow for everything due up to today) or time (RFC 3339). Leaves out tasks without a due date."`
	Overdue        bool     `json:"overdue,omitempty" jsonschema:"Only open tasks that are overdue."`
	ParentID       string   `json:"parent_id,omitempty" jsonschema:"Only subtasks of this task."`
	ConversationID string   `json:"conversation_id,omitempty" jsonschema:"Only tasks made from this conversation (see from)."`
	Order          string   `json:"order,omitempty" jsonschema:"due (default): soonest due first, undated last; updated: most recently changed first; created: newest first. Ignored with query."`
	Limit          int      `json:"limit,omitempty" jsonschema:"Maximum tasks to return, 1 to 200. Default 50."`
	connector.Page
}

// ListTasksOutput is the output of todo_list_tasks.
type ListTasksOutput struct {
	Tasks []TaskInfo `json:"tasks" jsonschema:"Matching tasks."`
	connector.NextPage
}

// GetTaskInput is the input of todo_get_task.
type GetTaskInput struct {
	TaskID string `json:"task_id" jsonschema:"ID of the task."`
}

// GetTaskOutput is the output of todo_get_task.
type GetTaskOutput struct {
	Task     TaskInfo   `json:"task" jsonschema:"The task with its full notes."`
	Subtasks []TaskInfo `json:"subtasks" jsonschema:"The task's subtasks, open ones first."`
}

// GetUpdatesInput is the input of todo_get_updates.
type GetUpdatesInput struct {
	Filters
	connector.Follow
	Limit int `json:"limit,omitempty" jsonschema:"Maximum changes to return, 1 to 500. Default 100."`
}

// GetUpdatesOutput is the output of todo_get_updates.
type GetUpdatesOutput struct {
	Updates []UpdateInfo `json:"updates" jsonschema:"Changes since the cursor, oldest first; a task appears once per call with its latest state."`
	connector.Followed
}

// CreateTaskInput is the input of todo_create_task.
type CreateTaskInput struct {
	Title    string     `json:"title" jsonschema:"The task's title."`
	Notes    string     `json:"notes,omitempty" jsonschema:"Notes or details."`
	Due      string     `json:"due,omitempty" jsonschema:"Due date YYYY-MM-DD, or a date and time (2026-10-31T09:00 in the user's time zone, or RFC 3339) where the task app supports times."`
	Priority string     `json:"priority,omitempty" jsonschema:"none (default), low, medium or high, where the task app supports priorities."`
	URL      string     `json:"url,omitempty" jsonschema:"A link to attach, where the task app supports it (Reminders); otherwise put it in notes."`
	List     string     `json:"list,omitempty" jsonschema:"List to put the task in, by ID or title. Omit for the user's default list."`
	Account  string     `json:"account,omitempty" jsonschema:"Account (ID or alias) whose list to use: narrows list by title, or picks that account's default list."`
	ParentID string     `json:"parent_id,omitempty" jsonschema:"Make the task a subtask of this task (Google Tasks). The task goes in the parent's list."`
	From     *todo.From `json:"from,omitempty" jsonschema:"The message the task is made from. Middlebird keeps it with the task (task apps have no such field) and shows it as from."`
}

// TaskOutput is the output of the tools that change one task.
type TaskOutput struct {
	Task TaskInfo `json:"task" jsonschema:"The task as the task app now has it."`
}

// UpdateTaskInput is the input of todo_update_task.
type UpdateTaskInput struct {
	TaskID   string     `json:"task_id" jsonschema:"ID of the task to change."`
	Title    *string    `json:"title,omitempty" jsonschema:"New title."`
	Notes    *string    `json:"notes,omitempty" jsonschema:"New notes, replacing the old ones; empty clears them."`
	Due      *string    `json:"due,omitempty" jsonschema:"New due date (YYYY-MM-DD) or date and time; empty clears it."`
	Priority *string    `json:"priority,omitempty" jsonschema:"New priority: none, low, medium or high."`
	URL      *string    `json:"url,omitempty" jsonschema:"New link (Reminders); empty clears it."`
	List     *string    `json:"list,omitempty" jsonschema:"Move the task to this list of the same account, by ID or title."`
	ParentID *string    `json:"parent_id,omitempty" jsonschema:"Make the task a subtask of this task in the same list (Google Tasks); empty makes it a top-level task."`
	From     *todo.From `json:"from,omitempty" jsonschema:"The message the task is about now; an empty conversation_id forgets it."`
}

// CompleteTasksInput is the input of todo_complete_task.
type CompleteTasksInput struct {
	TaskIDs   []string `json:"task_ids" jsonschema:"IDs of the tasks to complete or reopen, 1 to 50."`
	Completed *bool    `json:"completed,omitempty" jsonschema:"true (default) marks the tasks done; false reopens them."`
}

// CompleteTasksOutput is the output of todo_complete_task.
type CompleteTasksOutput struct {
	Tasks  []TaskInfo `json:"tasks" jsonschema:"The tasks as the task app now has them, including those that were already in that state."`
	Failed []string   `json:"failed" jsonschema:"Tasks that could not be changed, as '<task ID>: <reason>'."`
}

// DeleteTaskInput is the input of todo_delete_task.
type DeleteTaskInput struct {
	TaskID string `json:"task_id" jsonschema:"ID of the task to delete. Its subtasks are deleted with it."`
}

// DeleteTaskOutput is the output of todo_delete_task.
type DeleteTaskOutput struct {
	Deleted TaskInfo `json:"deleted" jsonschema:"The task as it was before it was deleted."`
}

// --- tool definitions ---

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	read := func(t api.Operation) api.Operation { return t.WithAnyOf(domain.Scopes("read")...) }
	write := func(t api.Operation) api.Operation { return t.WithAnyOf(domain.Scopes("write")...) }
	local := "Reads Middlebird's local index of the user's task apps, which Middlebird keeps in sync, so it is fast and contacts nobody. "
	live := "The change is made in the task app right away (and syncs to the user's devices); Middlebird's index is updated with the result. "
	sourceEnum := api.Enum("sources", todo.SourceOrder...)
	return []api.Operation{
		read(api.New(api.Spec{
			Name:  "todo_list_accounts",
			Route: "GET /v1/todo/accounts",
			Title: "List task apps, accounts and lists",
			Description: "Lists the user's task apps (Apple Reminders, Google Tasks), each account with its connection state, what fields its tasks support, " +
				"and its lists with open and overdue counts. Call it first to learn list names and IDs, and when other todo tools return nothing or fail: " +
				"its detail says when the user has to grant access or log in again. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[ListAccountsInput](sourceEnum),
			Scope:  ScopeRead,
		}, c.listAccounts)),

		read(api.New(api.Spec{
			Name:  "todo_list_tasks",
			Route: "GET /v1/todo/tasks",
			Title: "List or search tasks",
			Description: "Lists the user's tasks across every task app: by default open tasks, soonest due first and undated last. " +
				"Filter by sources, accounts, lists (ID or title), status (open, completed, all), due_after/due_before, overdue, parent_id for subtasks, or conversation_id for the tasks made from a conversation; " +
				"with query, finds tasks whose title or notes contain the words, best match first. Examples: overdue=true for what is late; " +
				"due_before=<tomorrow> for everything due up to today. Results are paged with cursor. " + local,
			Effect: api.Read(false),
			Input: api.Schema[ListTasksInput](api.Refine(sourceEnum, api.Bounds("limit", 1, 200, 50),
				api.Enum("status", todo.StatusOpen, todo.StatusCompleted, todo.StatusAll), api.Enum("order", todo.OrderDue, todo.OrderUpdated, todo.OrderCreated))),
			Scope: ScopeRead,
		}, c.listTasks)),

		read(api.New(api.Spec{
			Name:  "todo_get_task",
			Route: "GET /v1/todo/tasks/{task_id}",
			Title: "Get task",
			Description: "Returns one task with its full notes, due date, priority, list and completion, plus its subtasks. " +
				"Fails if the task_id is unknown; deleted tasks are returned with their last known content. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[GetTaskInput](api.Required("task_id")),
			Scope:  ScopeRead,
		}, c.getTask)),

		read(api.New(api.Spec{
			Name:  "todo_get_updates",
			Route: "GET /v1/todo/updates",
			Title: "Get task updates",
			Description: "Returns tasks created, changed, completed, reopened or deleted in any task app since the previous call, for agents that follow the user's tasks. " +
				connector.FollowHow + "Middlebird picks up changes from Reminders within seconds and from Google Tasks within about a minute. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[GetUpdatesInput](api.Refine(sourceEnum, api.Bounds("limit", 1, 500, 100))),
			Scope:  ScopeRead,
		}, c.getUpdates)),

		write(api.New(api.Spec{
			Name:  "todo_create_task",
			Route: "POST /v1/todo/tasks",
			Title: "Create task",
			Description: "Creates a task (a reminder in Apple Reminders, a task in Google Tasks) with a title and optionally notes, due date or time, priority, link, " +
				"or as a subtask. Without list it goes to the user's default list: Apple Reminders' default list when Reminders is connected, otherwise the first connected account's. " +
				"Name a list by title or ID to choose another; pass account when list titles repeat across accounts. " +
				"Fails, before changing anything, when the task app does not store a field that was given (see capabilities in todo_list_accounts). " + live,
			Effect: api.Write(false, false),
			Input:  api.Schema[CreateTaskInput](api.Refine(api.Required("title"), api.Enum("priority", "none", "low", "medium", "high"))),
			Scope:  ScopeWrite,
		}, c.createTask)),

		write(api.New(api.Spec{
			Name:  "todo_update_task",
			Route: "PATCH /v1/todo/tasks/{task_id}",
			Title: "Update task",
			Description: "Changes a task's title, notes, due date, priority or link, moves it to another list of the same account, or makes it a subtask. " +
				"Only the fields given change; pass an empty string to clear notes, due or url. To tick a task off use todo_complete_task. " +
				"The task keeps its ID when moved. Fails when the task app does not store a field that was given. " + live,
			Effect: api.Write(true, true),
			Input:  api.Schema[UpdateTaskInput](api.Refine(api.Required("task_id"), api.Enum("priority", "none", "low", "medium", "high"))),
			Scope:  ScopeWrite,
		}, c.updateTask)),

		write(api.New(api.Spec{
			Name:  "todo_complete_task",
			Route: "POST /v1/todo/tasks/complete",
			Title: "Complete or reopen tasks",
			Description: "Marks one or more tasks done, in any task app, or reopens them with completed=false. Tasks that are already in that state are returned unchanged. " +
				"Each task is changed on its own: failures are listed in failed and do not stop the others. " + live,
			Effect: api.Write(false, true),
			Input:  api.Schema[CompleteTasksInput](api.Refine(api.Items("task_ids", 1, 50), api.Default("completed", true))),
			Scope:  ScopeWrite,
		}, c.completeTasks)),

		write(api.New(api.Spec{
			Name:  "todo_delete_task",
			Route: "DELETE /v1/todo/tasks/{task_id}",
			Title: "Delete task",
			Description: "Deletes a task, with its subtasks, from its task app. This cannot be undone through Middlebird (Google Tasks keeps no trash; Reminders' recently deleted list may), " +
				"so only delete when the user asked for it; to finish a task use todo_complete_task instead. Returns the task as it was. " + live,
			Effect: api.Write(true, true),
			Input:  api.Schema[DeleteTaskInput](api.Required("task_id")),
			Scope:  ScopeWrite,
		}, c.deleteTask)),
	}
}

// --- conversion ---

// namer resolves list titles for output.
type namer struct {
	ctx   context.Context
	s     *todo.Store
	now   time.Time
	lists map[string]string
}

func (n *namer) list(id string) string {
	if t, ok := n.lists[id]; ok {
		return t
	}
	l, _ := n.s.GetList(n.ctx, id)
	n.lists[id] = l.Title
	return l.Title
}

func newNamer(ctx context.Context, s *todo.Store, now time.Time) *namer {
	return &namer{ctx: ctx, s: s, now: now, lists: map[string]string{}}
}

func (n *namer) info(t todo.Task) TaskInfo {
	p, _ := todo.ParseID(t.AccountID)
	var from *todo.From
	if f, ok, _ := n.s.From(n.ctx, t.ID); ok {
		from = &f
	}
	return TaskInfo{
		ID: t.ID, Title: t.Title, Notes: t.Notes, URL: t.URL, Due: t.Due.String(), Overdue: !t.Completed && t.Due.Overdue(n.now, n.s.Loc),
		Priority: priorityName(t.Priority), Completed: t.Completed, CompletedAt: connector.RFC3339(t.CompletedAt),
		ListID: t.ListID, List: n.list(t.ListID), Account: t.AccountID, Source: p.Source, ParentID: t.ParentID, From: from,
		CreatedAt: connector.RFC3339(t.CreatedAt), UpdatedAt: connector.RFC3339(t.UpdatedAt),
	}
}

func line(t TaskInfo) string {
	box := "[ ]"
	if t.Completed {
		box = "[x]"
	}
	extra := []string{t.List}
	if t.Due != "" {
		d := "due " + t.Due
		if t.Overdue {
			d += " (overdue)"
		}
		extra = append(extra, d)
	}
	if t.Priority != "none" {
		extra = append(extra, t.Priority+" priority")
	}
	return fmt.Sprintf("- %s %s (%s) %s\n", box, t.Title, strings.Join(extra, ", "), t.ID)
}

// --- handlers ---

func (c *Connector) listAccounts(ctx context.Context, in ListAccountsInput) (ListAccountsOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	out := ListAccountsOutput{Accounts: []AccountInfo{}}
	var b strings.Builder
	err = domain.EachAccount(ctx, s, in.Sources, &b, func(name string, src todo.Source, ok bool, st sources.AccountStatus) error {
		title, caps := name, todo.Capabilities{}
		if ok {
			title, caps = src.Title(), src.Capabilities()
		}
		ai := AccountInfo{
			Source: name, SourceTitle: title, Account: st.Account.ID, Alias: st.Account.Alias, Name: st.Account.Name, State: st.State, Detail: st.Detail,
			LastSyncedAt: connector.RFC3339(st.LastSyncedAt), Capabilities: CapabilitiesInfo(caps), Lists: []ListInfo{},
		}
		ls, err := s.Lists(ctx, st.Account.ID)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %s (%s): %s %s\n", title, ai.Account, ai.Name, ai.State, ai.Detail)
		for _, l := range ls {
			ai.Lists = append(ai.Lists, ListInfo{ID: l.ID, Title: l.Title, Default: l.Default, Open: l.Open, Overdue: l.Overdue})
			def := ""
			if l.Default {
				def = " (default)"
			}
			fmt.Fprintf(&b, "  - %s%s: %d open, %d overdue (%s)\n", l.Title, def, l.Open, l.Overdue, l.ID)
		}
		out.Accounts = append(out.Accounts, ai)
		return nil
	})
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) listTasks(ctx context.Context, in ListTasksInput) (ListTasksOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return ListTasksOutput{}, "", err
	}
	q := todo.TaskQuery{Text: in.Query, ParentID: in.ParentID, FromConversation: in.ConversationID, Status: in.Status, Overdue: in.Overdue, Order: in.Order, Limit: in.Limit, Cursor: in.Cursor}
	if q.Sources, q.AccountIDs, err = domain.Filter(ctx, s, in.Sources, in.Accounts); err != nil {
		return ListTasksOutput{}, "", err
	}
	for _, ref := range in.Lists {
		l, err := resolveList(ctx, s, ref, q.AccountIDs)
		if err != nil {
			return ListTasksOutput{}, "", err
		}
		q.ListIDs = append(q.ListIDs, l.ID)
	}
	if q.DueAfter, err = connector.ParseBound("due_after", in.DueAfter, s.Loc); err != nil {
		return ListTasksOutput{}, "", err
	}
	if q.DueBefore, err = connector.ParseBound("due_before", in.DueBefore, s.Loc); err != nil {
		return ListTasksOutput{}, "", err
	}
	tasks, next, err := s.Tasks(ctx, q)
	if err := connector.CursorError(err, sqlindex.ErrBadCursor); err != nil {
		return ListTasksOutput{}, "", err
	}
	n := newNamer(ctx, s, c.now())
	out := ListTasksOutput{Tasks: make([]TaskInfo, 0, len(tasks)), NextCursor: next}
	var b strings.Builder
	b.WriteString(connector.Summary(len(tasks), "task", next))
	for _, t := range tasks {
		ti := n.info(t)
		out.Tasks = append(out.Tasks, ti)
		b.WriteString(line(ti))
	}
	return out, connector.Text(b.String()), nil
}

// readTask returns a task the caller may read (access "read") or change
// ("write").
func readTask(ctx context.Context, s *todo.Store, id, access string) (todo.Task, error) {
	return sources.ReadItem(ctx, domain, id, access, s.GetTask)
}

// writeTask returns task id and its source, for a change.
func writeTask(ctx context.Context, s *todo.Store, id string) (todo.Task, todo.Source, error) {
	return sources.WriteItem(ctx, domain, id, s.GetTask, func(t todo.Task) bool { return t.Deleted })
}

func (c *Connector) getTask(ctx context.Context, in GetTaskInput) (GetTaskOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return GetTaskOutput{}, "", err
	}
	t, err := readTask(ctx, s, in.TaskID, "read")
	if err != nil {
		return GetTaskOutput{}, "", err
	}
	subs, err := s.Subtasks(ctx, t.ID)
	if err != nil {
		return GetTaskOutput{}, "", err
	}
	n := newNamer(ctx, s, c.now())
	out := GetTaskOutput{Task: n.info(t), Subtasks: make([]TaskInfo, 0, len(subs))}
	var b strings.Builder
	if t.Deleted {
		b.WriteString("(deleted) ")
	}
	b.WriteString(strings.TrimPrefix(line(out.Task), "- "))
	if t.Notes != "" {
		b.WriteString("\n" + t.Notes + "\n")
	}
	for _, st := range subs {
		si := n.info(st)
		out.Subtasks = append(out.Subtasks, si)
		b.WriteString("  " + line(si))
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) getUpdates(ctx context.Context, in GetUpdatesInput) (GetUpdatesOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return GetUpdatesOutput{}, "", err
	}
	q := todo.UpdatesQuery{Cursor: in.Cursor, Limit: in.Limit}
	if q.Since, q.Sources, q.AccountIDs, err = domain.UpdatesFilter(ctx, s, in.Since, in.Sources, in.Accounts); err != nil {
		return GetUpdatesOutput{}, "", err
	}
	tasks, cur, more, err := s.Updates(ctx, q)
	if err := connector.CursorError(err, sqlindex.ErrBadCursor); err != nil {
		return GetUpdatesOutput{}, "", err
	}
	n := newNamer(ctx, s, c.now())
	out := GetUpdatesOutput{Updates: make([]UpdateInfo, 0, len(tasks)), Cursor: cur, HasMore: more}
	var b strings.Builder
	b.WriteString(connector.UpdatesSummary(len(tasks), cur, more))
	for _, t := range tasks {
		u := UpdateInfo{Change: t.ChangeKind, Task: n.info(t)}
		out.Updates = append(out.Updates, u)
		b.WriteString(u.Change + " " + line(u.Task))
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) createTask(ctx context.Context, in CreateTaskInput) (TaskOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return TaskOutput{}, "", err
	}
	f := todo.Fields{Title: strings.TrimSpace(in.Title), Notes: in.Notes, URL: in.URL, ParentID: in.ParentID}
	if f.Title == "" {
		return TaskOutput{}, "", api.Invalid("title is empty")
	}
	if in.From != nil && in.From.ConversationID == "" {
		return TaskOutput{}, "", api.Invalid("from needs a conversation_id")
	}
	if f.Due, err = todo.ParseDue(in.Due, s.Loc); err != nil {
		return TaskOutput{}, "", err
	}
	if in.Priority != "" {
		if f.Priority, err = parsePriority(in.Priority); err != nil {
			return TaskOutput{}, "", err
		}
	}
	srcs, err := domain.Allowed(ctx, nil, "write")
	if err != nil {
		return TaskOutput{}, "", err
	}
	var accounts []string
	if in.Account != "" {
		if accounts, err = domain.ResolveAccounts(ctx, s, []string{in.Account}, srcs); err != nil {
			return TaskOutput{}, "", err
		}
	}
	var list todo.List
	switch {
	case in.ParentID != "":
		parent, err := readTask(ctx, s, in.ParentID, "write")
		if err != nil {
			return TaskOutput{}, "", err
		}
		if list, err = s.GetList(ctx, parent.ListID); err != nil {
			return TaskOutput{}, "", err
		}
	case in.List != "":
		if list, err = resolveList(ctx, s, in.List, accounts); err != nil {
			return TaskOutput{}, "", err
		}
	default:
		if list, err = defaultList(ctx, s, srcs, accounts); err != nil {
			return TaskOutput{}, "", err
		}
	}
	src, err := domain.Writable(ctx, list.ID)
	if err != nil {
		return TaskOutput{}, "", err
	}
	if err := check(src, &f.Due, &f.Priority, &f.URL, &f.ParentID); err != nil {
		return TaskOutput{}, "", err
	}
	t, err := src.Create(ctx, list, f)
	if err != nil {
		return TaskOutput{}, "", fmt.Errorf("%s did not create the task: %w", src.Title(), err)
	}
	return c.stored(ctx, s, t, in.From, "Created")
}

// stored puts a task a source returned into the index, with the message
// it is from when from is given, and renders it.
func (c *Connector) stored(ctx context.Context, s *todo.Store, t todo.Task, from *todo.From, verb string) (TaskOutput, string, error) {
	t, err := s.PutTask(ctx, t)
	if err != nil {
		return TaskOutput{}, "", sources.NotStored(err)
	}
	if from != nil {
		if err := s.SetFrom(ctx, t.ID, *from); err != nil {
			return TaskOutput{}, "", sources.NotStored(err)
		}
	}
	out := TaskOutput{Task: newNamer(ctx, s, c.now()).info(t)}
	return out, connector.Text(verb + " " + strings.TrimPrefix(line(out.Task), "- ")), nil
}

func (c *Connector) updateTask(ctx context.Context, in UpdateTaskInput) (TaskOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return TaskOutput{}, "", err
	}
	t, src, err := writeTask(ctx, s, in.TaskID)
	if err != nil {
		return TaskOutput{}, "", err
	}
	ch := todo.Changes{Title: in.Title, Notes: in.Notes, URL: in.URL, ParentID: in.ParentID}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return TaskOutput{}, "", api.Invalid("title cannot be empty")
	}
	if in.Due != nil {
		d, err := todo.ParseDue(*in.Due, s.Loc)
		if err != nil {
			return TaskOutput{}, "", err
		}
		ch.Due = &d
	}
	if in.Priority != nil {
		p, err := parsePriority(*in.Priority)
		if err != nil {
			return TaskOutput{}, "", err
		}
		ch.Priority = &p
	}
	if in.List != nil {
		l, err := resolveList(ctx, s, *in.List, []string{t.AccountID})
		if err != nil {
			return TaskOutput{}, "", err
		}
		ch.ListID = &l.ID
	}
	if in.ParentID != nil && *in.ParentID != "" {
		parent, err := readTask(ctx, s, *in.ParentID, "write")
		if err != nil {
			return TaskOutput{}, "", err
		}
		target := t.ListID
		if ch.ListID != nil {
			target = *ch.ListID
		}
		if parent.ListID != target || parent.ID == t.ID {
			return TaskOutput{}, "", api.Invalid("parent_id must be another task in the same list")
		}
	}
	if err := check(src, ch.Due, ch.Priority, ch.URL, ch.ParentID); err != nil {
		return TaskOutput{}, "", err
	}
	nt, err := src.Update(ctx, t, ch)
	if err != nil {
		return TaskOutput{}, "", fmt.Errorf("%s did not update the task: %w", src.Title(), err)
	}
	return c.stored(ctx, s, nt, in.From, "Updated")
}

func (c *Connector) completeTasks(ctx context.Context, in CompleteTasksInput) (CompleteTasksOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return CompleteTasksOutput{}, "", err
	}
	done := true
	if in.Completed != nil {
		done = *in.Completed
	}
	out := CompleteTasksOutput{Tasks: []TaskInfo{}, Failed: []string{}}
	n := newNamer(ctx, s, c.now())
	var b strings.Builder
	var failure error
	for _, id := range slices.Compact(slices.Clone(in.TaskIDs)) {
		t, err := c.complete(ctx, s, id, done)
		if err != nil {
			failure = cmp.Or(failure, err)
			out.Failed = append(out.Failed, id+": "+err.Error())
			fmt.Fprintf(&b, "- failed %s: %v\n", id, err)
			continue
		}
		ti := n.info(t)
		out.Tasks = append(out.Tasks, ti)
		b.WriteString(line(ti))
	}
	head := fmt.Sprintf("%d task(s) %s, %d failed\n", len(out.Tasks), map[bool]string{true: "completed", false: "reopened"}[done], len(out.Failed))
	text := connector.Text(head + b.String())
	if len(out.Tasks) == 0 && failure != nil {
		// Nothing changed: the call failed, as the first failure did.
		return CompleteTasksOutput{}, "", api.Classify(api.KindOf(failure), errors.New(text))
	}
	return out, text, nil
}

func (c *Connector) complete(ctx context.Context, s *todo.Store, id string, done bool) (todo.Task, error) {
	t, err := readTask(ctx, s, id, "write")
	if err != nil {
		return t, err
	}
	if t.Deleted {
		return t, api.Conflict("the task was deleted")
	}
	if t.Completed == done {
		return t, nil
	}
	src, err := domain.Writable(ctx, t.ID)
	if err != nil {
		return t, err
	}
	nt, err := src.Update(ctx, t, todo.Changes{Completed: &done})
	if err != nil {
		return t, fmt.Errorf("%s did not update the task: %w", src.Title(), err)
	}
	if nt, err = s.PutTask(ctx, nt); err != nil {
		return t, sources.NotStored(err)
	}
	return nt, nil
}

func (c *Connector) deleteTask(ctx context.Context, in DeleteTaskInput) (DeleteTaskOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return DeleteTaskOutput{}, "", err
	}
	t, src, err := writeTask(ctx, s, in.TaskID)
	if err != nil {
		return DeleteTaskOutput{}, "", err
	}
	if err := src.Delete(ctx, t); err != nil {
		return DeleteTaskOutput{}, "", fmt.Errorf("%s did not delete the task: %w", src.Title(), err)
	}
	out := DeleteTaskOutput{Deleted: newNamer(ctx, s, c.now()).info(t)}
	if err := s.DeleteTask(ctx, t.ID); err != nil {
		return DeleteTaskOutput{}, "", sources.NotStored(err)
	}
	return out, connector.Text("Deleted " + strings.TrimPrefix(line(out.Deleted), "- ")), nil
}
