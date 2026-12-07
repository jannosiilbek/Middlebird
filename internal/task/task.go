// Package task is the assistant's task work: the user's instructions for
// what a good task holds (the Tasks guide) and the tool that writes the
// task open in the editor (screen_set_task): from a message, from what
// the user describes, or a saved task rewritten as the user asks. The tool
// checks the task against what the user's task apps store and adds the
// links back; the user reviews it and saves it, and their edits of what
// it wrote are the assistant's examples.
package task

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

// Name is the task guide's name.
const Name = "task"

// ToolName is the name of the tool that writes the task on screen.
const ToolName = "screen_set_task"

//go:embed instructions.md
var instructions string

//go:embed tool.md
var description string

// notesChars bounds a task's notes.
const notesChars = 4000

// Guide is the user's instructions for what a good task holds.
var Guide = agents.Guide{
	Name:    Name,
	Title:   "Tasks",
	About:   "What a good task holds: the assistant follows it whenever it writes a task (the Task button, or when you ask in the composer).",
	Default: instructions,
}

// Correction is the correction the assistant learns tasks from.
var Correction = agents.Correction{Kind: "edited",
	About: "the user changed a task you wrote before saving it; its detail has the task as you wrote it (draft) and as the user saved it (saved)."}

// Fields are what the user edits of a task.
type Fields struct {
	Title    string `json:"title" jsonschema:"The task's title: one concrete action."`
	Notes    string `json:"notes" jsonschema:"What the user needs to do it without reopening the thread, ending with links back to it."`
	Due      string `json:"due,omitempty" jsonschema:"Due date (YYYY-MM-DD), or date and time (YYYY-MM-DDTHH:MM in the user's time zone) where the list's task app stores times. Omitted when there is none."`
	Priority string `json:"priority" jsonschema:"none, low, medium or high; none where the list's task app has no priorities."`
	List     string `json:"list" jsonschema:"ID of the list to save it in: the one the instructions pick, else the user's default list."`
}

// Draft is a task the agent wrote, not saved yet: the fields of
// todo_create_task, or of todo_update_task for Existing or a saved task.
type Draft struct {
	Fields
	URL      string    `json:"url,omitempty" jsonschema:"Link to the source conversation, where the list's task app has a URL field (Reminders)."`
	From     todo.From `json:"from" jsonschema:"The message it is made from; pass it to todo_create_task (or todo_update_task) as from."`
	Existing *Existing `json:"existing,omitempty" jsonschema:"An open task that already covers this ask. Title and notes are then that task updated: save them with todo_update_task."`
	Why      string    `json:"why" jsonschema:"What the agent read and decided, in a line, for the user reviewing the task; not part of it."`
}

// Existing is an open task a draft updates.
type Existing struct {
	ID    string `json:"id" jsonschema:"The task's ID, for todo_update_task."`
	Title string `json:"title" jsonschema:"Its title now."`
}

// Input is what the model writes of a task (the tool's input).
type Input struct {
	Title          string `json:"title" jsonschema:"The task's title."`
	Notes          string `json:"notes" jsonschema:"The task's notes, plain text, without links back to the conversation."`
	Due            string `json:"due" jsonschema:"YYYY-MM-DD, or YYYY-MM-DDTHH:MM in the user's time zone; empty when there is none."`
	Priority       string `json:"priority" jsonschema:"none, low, medium or high."`
	ListID         string `json:"list_id" jsonschema:"The ID of the list to save it in; empty for the default list."`
	ExistingTaskID string `json:"existing_task_id" jsonschema:"The ID of the open task this updates; empty for none."`
	Why            string `json:"why" jsonschema:"At most 120 characters: what you read and decided."`
}

// Tool is the tool that writes the task on screen, for case c in run r.
func Tool(r *agents.Run, c agents.Case) agents.LocalTool {
	return agents.LocalTool{
		Name: ToolName, Description: strings.TrimSpace(description), Input: agents.AnswerSchema[Input](),
		Run: func(ctx context.Context, in json.RawMessage) (any, error) {
			var screen struct {
				Task json.RawMessage `json:"task"`
			}
			if len(c.Current) > 0 {
				_ = json.Unmarshal(c.Current, &screen) // the runtime checked it is an object
			}
			if len(screen.Task) == 0 && c.Seen.Task == nil {
				return nil, errors.New("no task editor is open: to create a task call todo_create_task, to change one todo_update_task (both wait for the user)")
			}
			var x Input
			if err := json.Unmarshal(in, &x); err != nil {
				return nil, fmt.Errorf("reading the task: %w", err)
			}
			return finish(ctx, r, c, screen.Task, x)
		},
	}
}

// savedTask is a task as todo_get_task returns it.
type savedTask struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	ListID    string     `json:"list_id"`
	Completed bool       `json:"completed"`
	From      *todo.From `json:"from"`
}

type caps struct {
	DueTime  bool `json:"due_time"`
	Priority bool `json:"priority"`
	URL      bool `json:"url"`
}

// finish checks the model's task ans, for case c with the task current
// on screen, against what the task apps store and adds the links back.
func finish(ctx context.Context, r *agents.Run, c agents.Case, current json.RawMessage, ans Input) (Draft, error) {
	listCaps, defList, err := lists(ctx, r)
	if err != nil {
		return Draft{}, err
	}
	var saved *savedTask
	if c.Seen.Task != nil {
		saved = &savedTask{}
		if err := remarshal(c.Seen.Task, saved); err != nil {
			return Draft{}, err
		}
	}
	conv := c.Seen.Conversation
	d := Draft{
		Fields: Fields{Title: connector.Clip(strings.TrimSpace(ans.Title), 200), Priority: "none", List: defList},
		Why:    connector.Clip(strings.TrimSpace(ans.Why), 200),
	}
	if d.Title == "" {
		return Draft{}, errors.New("the task has no title")
	}
	if conv != nil {
		d.From = todo.From{ConversationID: conv.ID, MessageID: conv.Focus}
	}
	switch {
	case saved != nil: // a saved task stays in its list (the editor moves it)
		d.List = saved.ListID
		var screen Fields
		if len(current) > 0 && json.Unmarshal(current, &screen) == nil && screen.List != "" {
			d.List = screen.List
		}
		if saved.From != nil {
			d.From = *saved.From
		}
	case ans.ListID != "":
		if _, ok := listCaps[ans.ListID]; ok {
			d.List = ans.ListID
		}
	}
	cp := listCaps[d.List]
	if due, err := todo.ParseDue(ans.Due, connector.UserZone()); ans.Due != "" && err == nil && due.Date != "" {
		d.Due = due.Date
		if due.HasTime() && cp.DueTime {
			d.Due = due.At.In(connector.UserZone()).Format("2006-01-02T15:04")
		}
	}
	if cp.Priority && slices.Contains([]string{"low", "medium", "high"}, ans.Priority) {
		d.Priority = ans.Priority
	}
	if ans.ExistingTaskID != "" && saved == nil {
		var out struct {
			Task savedTask `json:"task"`
		}
		if err := r.Call(ctx, "todo_get_task", map[string]any{"task_id": ans.ExistingTaskID}, &out); err == nil && !out.Task.Completed {
			d.Existing = &Existing{ID: out.Task.ID, Title: out.Task.Title}
		}
	}
	d.Notes = connector.Clip(strings.TrimSpace(ans.Notes), notesChars)
	if conv != nil {
		link := conv.AppURL
		if cp.URL {
			d.URL = link
		}
		if link != "" && !strings.Contains(d.Notes, link) {
			d.Notes = strings.TrimSpace(d.Notes + "\n\nOpen in app: " + link)
		}
	}
	return d, nil
}

// lists reads which fields each of the user's task lists stores, and the
// default list: the first connected account's default, as
// todo_create_task picks it.
func lists(ctx context.Context, r *agents.Run) (map[string]caps, string, error) {
	var out struct {
		Accounts []struct {
			State        string `json:"state"`
			Capabilities caps   `json:"capabilities"`
			Lists        []struct {
				ID string `json:"id"`
			} `json:"lists"`
		} `json:"accounts"`
	}
	if err := r.Call(ctx, "todo_list_accounts", map[string]any{}, &out); err != nil {
		return nil, "", err
	}
	all, def := map[string]caps{}, ""
	for _, a := range out.Accounts {
		for _, l := range a.Lists {
			if def == "" && a.State == "ok" {
				def = l.ID
			}
			all[l.ID] = a.Capabilities
		}
	}
	if def == "" {
		return nil, "", errors.New("no connected task app has a list to put the task in; check Sources")
	}
	return all, def, nil
}

// remarshal decodes v, a decoded JSON value, into out.
func remarshal(v, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
