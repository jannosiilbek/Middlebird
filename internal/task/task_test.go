package task

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
)

// replies are what the fake operations answer, by name.
var replies = map[string]string{
	"inbox_get_messages": `{"conversation":{"id":"whatsapp:avery","source":"whatsapp","type":"direct","name":"Avery Example","app_url":"https://example.org/chat/fixture-a"},
		"messages":[{"id":"m3","conversation_id":"whatsapp:avery","from_me":true,"sender_name":"Casey","time":"2026-10-31T09:00:00Z","kind":"text","text":"I will check"},
		{"id":"m2","conversation_id":"whatsapp:avery","sender_id":"whatsapp:fixture-a","sender_name":"Avery","time":"2026-10-31T08:14:00Z","kind":"document","text":"Could you send the reviewed demo slides by Thursday?","media":{"file_name":"Demo Council-deck-v3.pdf"}},
		{"id":"m1","conversation_id":"whatsapp:avery","sender_id":"whatsapp:fixture-a","sender_name":"Avery","time":"2026-10-28T08:00:00Z","kind":"text","text":"Tere"}]}`,
	"attention_get_attention": `{"attention":{"kind":"act","title":"Avery: the signed slides by Thursday","summary":"Wants the signed slides","why":"A deadline","urgency":2,"due":"2026-11-05",
		"conversations":[{"id":"whatsapp:avery","source":"whatsapp","name":"Avery Example"},{"id":"gmail:work/t9","source":"gmail","name":"Slides"}],
		"messages":[{"id":"e1","conversation_id":"gmail:work/t9","message":{"id":"e1","sender_name":"Avery","time":"2026-10-29T08:00:00Z","kind":"text","text":"Deck attached"}},
		{"id":"m2","conversation_id":"whatsapp:avery","message":{"id":"m2","sender_name":"Avery","time":"2026-10-31T08:14:00Z","kind":"text","text":"Could you send the reviewed demo slides by Thursday?"}}]}}`,
	"todo_list_accounts": `{"accounts":[{"account":"gtasks:work","name":"me@work.example","source_title":"Google Tasks","state":"ok","capabilities":{"due_time":false,"priority":false,"url":false},
		"lists":[{"id":"gtasks:work/lists/a","title":"Work","default":true}]},
		{"account":"reminders:icloud","name":"iCloud","source_title":"Apple Reminders","state":"ok","capabilities":{"due_time":true,"priority":true,"url":true},
		"lists":[{"id":"reminders:icloud/lists/r","title":"Reminders","default":true}]}]}`,
}

// assistant is the agent the tool works for.
type assistant struct{}

func (assistant) Info() agents.Info { return agents.Info{Name: "assistant"} }

// writer runs the task tool in a run of the assistant; calls are the
// operations it called, by name.
type writer struct {
	t     *testing.T
	run   *agents.Run
	calls map[string][]map[string]any
}

func newWriter(t *testing.T, fail map[string]bool) *writer {
	t.Helper()
	k := &writer{t: t, calls: map[string][]map[string]any{}}
	ops := &api.Ops{}
	ops.Bind(func(_ context.Context, c api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
		if c.Name != "agent:assistant" {
			return nil, fmt.Errorf("called as %s", c.Name)
		}
		var in map[string]any
		_ = json.Unmarshal(args, &in)
		k.calls[name] = append(k.calls[name], in)
		if fail[name] || replies[name] == "" {
			return nil, api.Unavailable("%s is down", name)
		}
		return json.RawMessage(replies[name]), nil
	}, nil)
	k.run = agents.NewRun(ops, nil, nil, assistant{}, nil)
	k.run.Started = time.Date(2026, 10, 31, 9, 30, 0, 0, time.UTC)
	return k
}

// newEditor is what is on screen with a new task open in the editor.
var newEditor = json.RawMessage(`{"page":"inbox","task":{}}`)

// write has the model write task in, for req, with what the runtime
// reads of its subject; seen is that.
func (k *writer) write(req agents.Request, in string) (Draft, agents.Seen, error) {
	ctx := k.t.Context()
	seen, err := k.run.See(ctx, req.Subject)
	if err != nil {
		return Draft{}, seen, err
	}
	v, err := Tool(k.run, agents.Case{Request: req, Seen: seen}).Run(ctx, json.RawMessage(in))
	d, _ := v.(Draft)
	return d, seen, err
}

func TestDraft(t *testing.T) {
	in := `{"title":" Send Avery the signed Demo Council slides ","notes":"Avery wants the signed slides.","due":"2026-11-05T17:00","priority":"high",
		"list_id":"reminders:icloud/lists/r","existing_task_id":"","why":"Asked for Thursday"}`
	k := newWriter(t, nil)
	d, c, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery", AttentionID: "at_1"}, Text: "slides only", Current: newEditor}, in)
	if err != nil {
		t.Fatalf("draft = %+v, %v", d, err)
	}
	want := Draft{
		Fields: Fields{Title: "Send Avery the signed Demo Council slides", Due: "2026-11-05T17:00", Priority: "high", List: "reminders:icloud/lists/r",
			Notes: "Avery wants the signed slides.\n\nOpen in app: https://example.org/chat/fixture-a"},
		URL: "https://example.org/chat/fixture-a",
		Why: "Asked for Thursday",
	}
	want.From.ConversationID, want.From.MessageID = "whatsapp:avery", "m2"
	if fmt.Sprint(d) != fmt.Sprint(want) {
		t.Fatalf("draft =\n%+v\nwant\n%+v", d, want)
	}

	// The model saw the thread with its focus (the attention's message
	// from others) and the attention with its messages on every network;
	// the rest it looks up itself.
	if cv := c.Conversation; cv == nil || len(cv.Messages) != 3 || cv.Focus != "m2" || len(cv.Messages[1].Files) != 1 || cv.AppURL != "https://example.org/chat/fixture-a" {
		t.Fatalf("conversation = %+v", c.Conversation)
	}
	if at := c.Attention; at == nil || at.Kind != "act" || at.Summary != "Wants the signed slides" || at.Due != "2026-11-05" || len(at.Messages) != 2 ||
		at.Messages[0].Conversation != "Slides" || at.Messages[0].Text != "Deck attached" || at.Messages[1].Conversation != "Avery Example" {
		t.Fatalf("case = %+v", c)
	}
	if len(k.calls) != 3 || k.calls["todo_list_accounts"] == nil || k.calls["attention_get_attention"] == nil || k.calls["inbox_get_messages"][0]["conversation_id"] != "whatsapp:avery" {
		t.Fatalf("calls = %v", k.calls)
	}
}

// From an attention the focus is its newest message from others in the
// conversation, even when newer ones came since, and not the user's own.
func TestDraftFocusesOnTheAttention(t *testing.T) {
	old := replies["attention_get_attention"]
	t.Cleanup(func() { replies["attention_get_attention"] = old })
	replies["attention_get_attention"] = `{"attention":{"kind":"reply","title":"Avery: hello","summary":"Said hello",
		"messages":[{"id":"m1","conversation_id":"whatsapp:avery"},{"id":"m3","conversation_id":"whatsapp:avery","from_me":true},{"id":"e1","conversation_id":"gmail:work/t9"}]}}`
	k := newWriter(t, nil)
	d, c, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery", AttentionID: "at_1"}, Current: newEditor},
		`{"title":"Say hello to Avery","notes":"x","due":"","priority":"none","list_id":"","existing_task_id":"","why":""}`)
	if err != nil {
		t.Fatal(err)
	}
	if d.From.MessageID != "m1" || c.Conversation.Focus != "m1" || c.Attention == nil || c.Attention.Summary != "Said hello" {
		t.Fatalf("draft %+v case %+v", d.From, c)
	}
}

func TestDraftKeepsToWhatTheListStores(t *testing.T) {
	replies["todo_get_task"] = `{"task":{"id":"reminders:icloud/t1","title":"Send Avery the slides","list_id":"reminders:icloud/lists/r"}}`
	t.Cleanup(func() { delete(replies, "todo_get_task") })
	// An unknown list falls back to the default (Google Tasks: no time, no
	// priority, no URL field); an open task the model names is the existing one.
	in := `{"title":"Send Avery the slides","notes":"x","due":"2026-11-05T17:00","priority":"high","list_id":"nope","existing_task_id":"reminders:icloud/t1","why":""}`
	k := newWriter(t, nil)
	d, _, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery", MessageID: "m1"}, Current: newEditor}, in)
	if err != nil {
		t.Fatal(err)
	}
	if d.List != "gtasks:work/lists/a" || d.Due != "2026-11-05" || d.Priority != "none" || d.URL != "" || d.From.MessageID != "m1" {
		t.Fatalf("draft = %+v", d)
	}
	if d.Existing == nil || d.Existing.ID != "reminders:icloud/t1" {
		t.Fatalf("existing = %+v", d.Existing)
	}

	// A message that is not in the conversation, no title, or no task
	// editor on screen fails.
	if _, _, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery", MessageID: "zz"}, Current: newEditor}, in); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("unknown message: %v", err)
	}
	if _, _, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery"}, Current: newEditor},
		`{"title":" ","notes":"","due":"","priority":"none","list_id":"","existing_task_id":"","why":""}`); err == nil {
		t.Fatal("empty title")
	}
	if _, _, err := k.write(agents.Request{Subject: agents.Subject{ConversationID: "whatsapp:avery"}, Current: json.RawMessage(`{"page":"inbox"}`)}, in); err == nil || !strings.Contains(err.Error(), "no task editor") {
		t.Fatalf("no task on screen: %v", err)
	}
}

// A saved task on screen: the tool reads it and the conversation it came
// from; the rewrite stays in the list the editor shows and keeps its links
// once.
func TestRewriteASavedTask(t *testing.T) {
	replies["todo_get_task"] = `{"task":{"id":"reminders:icloud/t1","title":"Send Avery the slides","notes":"old","list":"Reminders","list_id":"reminders:icloud/lists/r",
		"priority":"none","from":{"conversation_id":"whatsapp:avery","message_id":"m2"}}}`
	t.Cleanup(func() { delete(replies, "todo_get_task") })
	in := `{"title":"Send Avery the signed slides","notes":"Signed slides for Demo Council.\n\nOpen in app: https://example.org/chat/fixture-a","due":"2026-11-05","priority":"none",
		"list_id":"gtasks:work/lists/a","existing_task_id":"reminders:icloud/t1","why":"Shorter"}`
	k := newWriter(t, nil)
	current, _ := json.Marshal(map[string]any{"task": Fields{Title: "Send Avery the slides (edited)", Notes: "old", Priority: "none", List: "reminders:icloud/lists/r"}})
	d, c, err := k.write(agents.Request{Subject: agents.Subject{TaskID: "reminders:icloud/t1"}, Text: "Make the title shorter", Current: current}, in)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Send Avery the signed slides" || d.List != "reminders:icloud/lists/r" || d.Existing != nil ||
		d.Notes != "Signed slides for Demo Council.\n\nOpen in app: https://example.org/chat/fixture-a" ||
		d.From.ConversationID != "whatsapp:avery" || d.From.MessageID != "m2" {
		t.Fatalf("draft = %+v", d)
	}
	if c.Task["id"] != "reminders:icloud/t1" || c.Conversation == nil || c.Conversation.Focus != "m2" {
		t.Fatalf("case = %+v", c)
	}

	// A task not made from a message: no conversation to read.
	replies["todo_get_task"] = `{"task":{"id":"gtasks:work/t2","title":"Renew the passport","list":"Work","list_id":"gtasks:work/lists/a","priority":"none"}}`
	k = newWriter(t, nil)
	d, _, err = k.write(agents.Request{Subject: agents.Subject{TaskID: "gtasks:work/t2"}, Text: "my"},
		`{"title":"Renew my passport","notes":"","due":"","priority":"none","list_id":"","existing_task_id":"","why":""}`)
	if err != nil || d.Title != "Renew my passport" || d.List != "gtasks:work/lists/a" || d.From.ConversationID != "" || d.Notes != "" || len(k.calls["inbox_get_messages"]) != 0 {
		t.Fatalf("task without a message = %+v, %v, calls %v", d, err, k.calls)
	}

	// A saved task goes on when its conversation is gone.
	replies["todo_get_task"] = `{"task":{"id":"reminders:icloud/t1","title":"Send Avery the slides","list_id":"reminders:icloud/lists/r","from":{"conversation_id":"whatsapp:avery"}}}`
	k = newWriter(t, map[string]bool{"inbox_get_messages": true})
	if d, c, err = k.write(agents.Request{Subject: agents.Subject{TaskID: "reminders:icloud/t1"}, Text: "x"}, in); err != nil || d.From.ConversationID != "whatsapp:avery" || c.Conversation != nil {
		t.Fatalf("without its conversation = %+v, %v", d, err)
	}
}
