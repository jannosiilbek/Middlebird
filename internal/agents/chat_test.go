package agents

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

func TestChats(t *testing.T) {
	ctx := t.Context()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if cs, _, err := s.Chats(ctx, ChatQuery{Agent: "assistant"}); len(cs) != 0 || err != nil {
		t.Fatalf("no chat yet: %v, %v", cs, err)
	}
	c, err := s.StartChat(ctx, "", "assistant", Subject{TaskID: "t1"}.Key(), "Shorter title")
	if err != nil {
		t.Fatal(err)
	}
	native := json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":"Done."},{"type":"tool_use","id":"w1","name":"inbox_reply","input":{"text":"hi"}}]}`)
	if err := s.AddSteps(ctx, c.ID,
		Step{Kind: StepUser, Text: "Shorter title", Input: json.RawMessage(`{"user_text":"Shorter title"}`), RunID: "run_1"},
		Step{Kind: StepReply, Native: native, RunID: "run_1", Usage: Usage{CostUSD: 0.25}},
		Step{Kind: StepThinking, Text: "The user wants it short.", RunID: "run_1"},
		Step{Kind: StepText, Text: "Done.", RunID: "run_1"},
		Step{Kind: StepCall, CallID: "w1", Tool: "inbox_reply", Input: json.RawMessage(`{"text":"hi"}`), Output: notRunResult, IsError: true, Status: CallNotRun, RunID: "run_1"},
	); err != nil {
		t.Fatal(err)
	}
	if err := s.SetResults(ctx, c.ID, []Step{{CallID: "w1", Output: heldResult, Held: true, Status: CallPending}}); err != nil {
		t.Fatal(err)
	}
	if c, err = s.Chat(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if len(c.Steps) != 5 || c.Steps[0].Seq != 1 || c.Steps[4].Seq != 5 || c.Steps[1].Usage.CostUSD != 0.25 || c.Steps[2].Text != "The user wants it short." ||
		len(c.Held()) != 1 || c.Held()[0].Status != CallPending || string(c.Held()[0].Input) != `{"text":"hi"}` || c.Title != "Shorter title" {
		t.Fatalf("chat = %+v", c)
	}
	h, err := s.History(ctx, c.ID)
	if err != nil || len(h) != 3 || h[0].OfUser == nil || h[1].OfAssistant == nil || h[2].OfUser == nil ||
		h[2].OfUser.Content[0].OfToolResult == nil || h[2].OfUser.Content[0].OfToolResult.ToolUseID != "w1" {
		t.Fatalf("history = %+v, %v", h, err)
	}
	later := time.Now().Add(time.Minute)
	s.now = func() time.Time { return later }
	other, err := s.StartChat(ctx, "ch_client_chosen", "attention", Subject{ContactID: "p1"}.Key(), "Case")
	if err != nil || other.ID != "ch_client_chosen" {
		t.Fatal(other, err)
	}
	if err := s.AddSteps(ctx, other.ID, Step{Kind: StepUser, RunID: "run_2"}); err != nil {
		t.Fatal(err)
	}
	cs, _, err := s.Chats(ctx, ChatQuery{Agent: "assistant", Subject: "task:t1"})
	if err != nil || len(cs) != 1 || cs[0].ID != c.ID || cs[0].Asks != 1 || cs[0].Calls != 1 || cs[0].Pending != 1 {
		t.Fatalf("chats about t1 = %+v, %v", cs, err)
	}
	if cs, _, err = s.Chats(ctx, ChatQuery{Run: "run_2"}); err != nil || len(cs) != 1 || cs[0].ID != other.ID || cs[0].Asks != 0 {
		t.Fatalf("chats of run_2 = %+v, %v", cs, err)
	}
	cs, next, err := s.Chats(ctx, ChatQuery{Limit: 1})
	if err != nil || len(cs) != 1 || cs[0].ID != other.ID || other.Subject != "contact:p1" || next == "" {
		t.Fatalf("first page = %+v, %q, %v", cs, next, err)
	}
	if cs, next, err = s.Chats(ctx, ChatQuery{Limit: 1, Cursor: next}); err != nil || len(cs) != 1 || cs[0].ID != c.ID || next != "" {
		t.Fatalf("second page = %+v, %q, %v", cs, next, err)
	}

	// A call runs at most once, with the input as the user edited it.
	edited := json.RawMessage(`{"conversation_id":"c1","text":"Edited"}`)
	got, err := s.ClaimCall(ctx, c.ID, "w1", CallRan, edited)
	if err != nil || got.Tool != "inbox_reply" || got.Status != CallRan || string(got.Input) != string(edited) {
		t.Fatalf("claim = %+v, %v", got, err)
	}
	if _, err := s.ClaimCall(ctx, c.ID, "w1", CallSkipped, nil); api.KindOf(err) != api.KindConflict {
		t.Fatalf("second claim: %v", err)
	}
	if err := s.FinishCall(ctx, c.ID, "w1", CallFailed, "network down"); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.Chat(ctx, c.ID); c.Steps[4].Status != CallFailed || c.Steps[4].Outcome != "network down" || c.Steps[4].Output != heldResult || string(c.Steps[4].Input) != string(edited) {
		t.Fatalf("finished call = %+v", c.Steps[4])
	}
	// A failed call can be tried again, with a new edit; once it ran it is done.
	again := json.RawMessage(`{"conversation_id":"c1","text":"Edited again"}`)
	if got, err = s.ClaimCall(ctx, c.ID, "w1", CallRan, again); err != nil || got.Status != CallRan || string(got.Input) != string(again) {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if _, err := s.ClaimCall(ctx, c.ID, "w1", CallRan, nil); api.KindOf(err) != api.KindConflict {
		t.Fatalf("claim after the retry ran: %v", err)
	}
	if _, err := s.ClaimCall(ctx, c.ID, "nope", CallRan, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim of no call: %v", err)
	}

	if err := s.DeleteChat(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Chat(ctx, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted chat: %v", err)
	}
	if err := s.DeleteChat(ctx, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete again: %v", err)
	}
	if err := s.AddSteps(ctx, "ch_nope", Step{Kind: StepUser}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("steps of no chat: %v", err)
	}
	if !ValidChatID("ch_abcdefgh") || ValidChatID("ch_nope") || ValidChatID("x_abcdefgh") {
		t.Fatal("ValidChatID")
	}
}
