package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/event"
	"github.com/jannosiilbek/Middlebird/internal/reply"
	"github.com/jannosiilbek/Middlebird/internal/task"
)

// script replies as scripted, turn by turn, and keeps the turns.
type script struct {
	replies []agents.Reply
	turns   []agents.Turn
}

func (m *script) Ready(string) (bool, string) { return true, "" }
func (m *script) Next(_ context.Context, t agents.Turn) (agents.Reply, agents.Usage, error) {
	m.turns = append(m.turns, t)
	return m.replies[len(m.turns)-1], agents.Usage{Calls: 1}, nil
}

var replies = map[string]string{
	"todo_get_task": `{"task":{"id":"t1","title":"Call Ann","list_id":"gtasks:work/lists/a","completed":false}}`,
	"todo_list_accounts": `{"accounts":[{"account":"gtasks:work","state":"ok","capabilities":{"due_time":false,"priority":false,"url":false},
		"lists":[{"id":"gtasks:work/lists/a","title":"Work","default":true}]}]}`,
	"contacts_get_contact": `{"contact":{"id":"p1","name":"Ann Example"}}`,
}

func run(t *testing.T, m *script) *agents.Run {
	t.Helper()
	ops := &api.Ops{}
	ops.Bind(func(_ context.Context, _ api.Caller, name string, _ json.RawMessage) (json.RawMessage, error) {
		if replies[name] == "" {
			return nil, api.Unavailable("%s is down", name)
		}
		return json.RawMessage(replies[name]), nil
	}, nil)
	s, err := agents.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return agents.NewRun(ops, agents.Simulated(m), s, New(), nil)
}

// The assistant writes the task open on screen with its own tool, and
// answers in text.
func TestAnswerRewritesTheTaskOnScreen(t *testing.T) {
	m := &script{replies: []agents.Reply{
		{Calls: []agents.Call{{ID: "c1", Name: task.ToolName, Input: json.RawMessage(`{"title":"Call Ann Example","notes":"","due":"","priority":"none","list_id":"","existing_task_id":"","why":"named her"}`)}}},
		{Text: "Named Ann."},
	}}
	r := run(t, m)
	req := agents.Request{Subject: agents.Subject{TaskID: "t1"}, Text: "Name her",
		Current: json.RawMessage(`{"page":"tasks","task":{"title":"Call Ann","notes":"","priority":"none","list":"gtasks:work/lists/a"}}`)}
	out, err := r.Answer(t.Context(), New(), req, agents.Chat{})
	if err != nil {
		t.Fatal(err)
	}
	d, ok := out.Work[task.ToolName].(task.Draft)
	if out.Answer != "Named Ann." || !ok || d.Title != "Call Ann Example" || d.List != "gtasks:work/lists/a" || len(out.Work) != 1 {
		t.Fatalf("outcome = %+v", out)
	}
	first := m.turns[0]
	if !strings.Contains(first.Messages[0].Text, `"page":"tasks"`) || !strings.Contains(first.Messages[0].Text, `"title":"Call Ann"`) || first.Schema != nil {
		t.Fatalf("case = %s", first.Messages[0].Text)
	}
	var names []string
	for _, x := range first.Tools {
		names = append(names, x.Name)
	}
	if strings.Join(names, ",") != strings.Join([]string{reply.ToolName, task.ToolName, event.ToolName}, ",") {
		t.Fatalf("tools = %v", names)
	}
	sys := strings.Join(first.System, "\n")
	for _, g := range []string{"replies", "tasks", "events"} {
		if !strings.Contains(sys, "# The user's instructions for "+g) {
			t.Errorf("no %s guide in the system", g)
		}
	}
	if !strings.Contains(sys, strings.TrimSpace(contract)) {
		t.Error("no contract in the system")
	}
}

// A screen tool for what is not on screen comes back to the model as an
// error it can work with.
func TestAnswerAboutAContact(t *testing.T) {
	m := &script{replies: []agents.Reply{
		{Calls: []agents.Call{{ID: "c1", Name: reply.ToolName, Input: json.RawMessage(`{"text":"Hi Ann"}`)}}},
		{Text: "Ann is your landlord."},
	}}
	out, err := run(t, m).Answer(t.Context(), New(), agents.Request{Subject: agents.Subject{ContactID: "p1"}, Text: "who is she?"}, agents.Chat{})
	if err != nil || out.Answer != "Ann is your landlord." || len(out.Work) != 0 {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	if !strings.Contains(m.turns[0].Messages[0].Text, `"contact":{"id":"p1"`) {
		t.Fatalf("case = %s", m.turns[0].Messages[0].Text)
	}
	if res := m.turns[1].Messages[2].Results[0]; !res.IsError || !strings.Contains(res.Output, "no conversation is open") {
		t.Fatalf("result = %+v", res)
	}
}

func TestInfo(t *testing.T) {
	i := New().Info()
	if agents.KindOf(New()) != agents.KindOnRequest || len(i.Guides) != 3 || len(i.Corrections) != 1 || i.Contract == "" {
		t.Fatalf("info = %+v", i)
	}
}
