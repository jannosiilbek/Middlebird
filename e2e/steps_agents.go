package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/assistant"
	"github.com/jannosiilbek/Middlebird/internal/reply"
	"github.com/jannosiilbek/Middlebird/internal/sim"
	"github.com/jannosiilbek/Middlebird/internal/task"
)

// modelFailures are the ways the model fails (sim.Failures) as features
// say them.
var modelFailures = map[string]string{
	"is overloaded":        "unavailable",
	"rejects the key":      "key_rejected",
	"refuses":              "refused",
	"runs out of tokens":   "too_long",
	"answers invalid JSON": "invalid_json",
}

// reviewStates are the states of a message's review as features say them
// (see attention_list_reviews).
var reviewStates = map[string][]string{
	"waiting":      {"pending", "queued", "reviewing"},
	"skipped":      {"skipped"},
	"no attention": {"no_attention"},
	"linked":       {"attention"},
	"failed":       {"failed"},
}

// agentSteps script the model, run the agents and check what they made
// (attentions and the reviews of messages, reply drafts and task drafts)
// and what they asked the model.
func agentSteps(sc stepper) {
	sc.Step(`^the (assistant|\w+(?: agent)?) is on$`, func(ctx context.Context, agent string) error {
		agent = strings.TrimSuffix(agent, " agent")
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		if !slices.Contains(st.world.Agents, agent) {
			st.world.Agents = append(st.world.Agents, agent)
		}
		return nil
	})
	// The attention agent decides about one conversation's new messages; an
	// answer is for the conversation with the person (who is among its
	// messages), and for whether the case shows an attention yet: a new
	// ask makes one, more from the person or the user's reply continues
	// the first one shown.
	sc.Step(`^the model makes an? (reply|act|info) attention for (\w[\w ]*?): "([^"]*)"$`, func(ctx context.Context, kind, name, summary string) error {
		st := current(ctx)
		full := st.person(name).Name
		input := map[string]any{"kind": kind, "title": full, "summary": summary}
		return st.script(ctx, sim.Answer{Name: "attention for " + name, Extends: "attention-create", When: st.about(name, "attentions.0.id", map[string]any{"absent": true}),
			Turns: []sim.Turn{{Calls: []sim.ToolCall{{Input: input}}}}})
	})
	sc.Step(`^the model adds (\w[\w ]*?)'s next messages to the attention$`, func(ctx context.Context, name string) error {
		st := current(ctx)
		return st.script(ctx, sim.Answer{Name: "more from " + name, Extends: "attention-update", When: st.about(name, "attentions.0.id", has("at_"), "messages.-1.me", false)})
	})
	sc.Step(`^the model closes the attention when I reply to (\w[\w ]*?): "([^"]*)"$`, func(ctx context.Context, name, note string) error {
		st := current(ctx)
		return st.script(ctx, sim.Answer{Name: "my reply to " + name, Extends: "attention-close", When: st.about(name, "attentions.0.id", has("at_"), "messages.-1.me", true),
			Turns: []sim.Turn{{Calls: []sim.ToolCall{{Input: map[string]any{"note": note}}}}}})
	})
	sc.Step(`^the model finds (\w[\w ]*?)'s messages need nothing: "([^"]*)"$`, func(ctx context.Context, name, reason string) error {
		st := current(ctx)
		why, err := json.Marshal(reason)
		if err != nil {
			return err
		}
		final := `{"reasons":[{"message_ids":{{json .in.decide}},"reason":` + string(why) + `}]}`
		return st.script(ctx, sim.Answer{Name: "nothing from " + name, Agent: "attention", When: st.about(name), Turns: []sim.Turn{{Final: final}}})
	})
	// The assistant is asked about one conversation; the answer is for the
	// one with the person (who is in its messages): it writes the reply in
	// the composer, then says so.
	sc.Step(`^the model drafts the reply "([^"]*)" to (\w[\w ]*?)$`, func(ctx context.Context, text, name string) error {
		st := current(ctx)
		return st.script(ctx, sim.Answer{Agent: assistant.Name, When: st.aboutConversation(name), Turns: []sim.Turn{
			{Calls: []sim.ToolCall{{Name: reply.ToolName, Input: map[string]any{"text": text}}}},
			{Final: "Wrote it in the composer."},
		}})
	})
	// The assistant looks up what bears on the case itself: the model
	// calls a tool, then writes on screen.
	sc.Step(`^the model reads my calendar on (\S+), then drafts the reply "([^"]*)" to (\w[\w ]*?)$`, func(ctx context.Context, day, text, name string) error {
		st := current(ctx)
		d, err := time.Parse(time.DateOnly, day)
		if err != nil {
			return err
		}
		look := sim.ToolCall{Name: "calendar_list_events", Input: map[string]any{"after": day, "before": d.AddDate(0, 0, 1).Format(time.DateOnly)}}
		return st.script(ctx, lookThen(st.aboutConversation(name), look, sim.ToolCall{Name: reply.ToolName, Input: map[string]any{"text": text}}))
	})
	sc.Step(`^the model looks for my open tasks about (\w[\w ]*?), then drafts the task "([^"]*)"(?: due (\S+))?$`, func(ctx context.Context, name, title, due string) error {
		st := current(ctx)
		look := sim.ToolCall{Name: "todo_list_tasks", Input: map[string]any{"query": strings.Fields(st.person(name).Name)[0]}}
		return st.script(ctx, lookThen(st.aboutConversation(name), look, sim.ToolCall{Name: task.ToolName, Input: taskDraft(title, due)}))
	})
	// The assistant rewrites the task or event on screen.
	sc.Step(`^the model rewrites the (task|event) as "([^"]*)" when I ask "([^"]*)", replying "([^"]*)"$`, func(ctx context.Context, kind, title, ask, reply string) error {
		a := sim.Answer{Extends: "assistant-task"}
		if kind == "event" {
			a = sim.Answer{Extends: "assistant-event"}
		}
		a.When, a.Turns = map[string]any{"user_text": ask}, []sim.Turn{{Calls: []sim.ToolCall{{Input: map[string]any{"title": title}}}}, {Final: reply}}
		return current(ctx).script(ctx, a)
	})

	// The model calls todo_complete_task on the task on screen, then
	// answers.
	sc.Step(`^the model wants to complete the task when I ask "([^"]*)"$`, func(ctx context.Context, ask string) error {
		return current(ctx).script(ctx, sim.Answer{Agent: assistant.Name, When: map[string]any{"user_text": ask}, Turns: []sim.Turn{
			{Calls: []sim.ToolCall{{Name: "todo_complete_task", Input: map[string]any{"task_ids": []any{"{{.in.task.id}}"}}}}},
			{Final: "It is done once you run it."},
		}})
	})
	sc.Step(`^the model (`+strings.Join(sortedKeys(modelFailures), "|")+`) when (\w+) asks$`, func(ctx context.Context, how, agent string) error {
		return current(ctx).script(ctx, sim.Answer{Agent: agent, Fail: modelFailures[how]})
	})

	sc.Step(`^I run the (\w+) agent$`, func(ctx context.Context, agent string) error {
		st := current(ctx)
		if err := st.do(ctx, "agents_start_run", map[string]any{"agent": agent}); err != nil {
			return err
		}
		return st.settle(ctx, 0)
	})
	sc.Step(`^I pause the (\w+) agent$`, func(ctx context.Context, agent string) error {
		return current(ctx).do(ctx, "agents_update_agent", map[string]any{"agent": agent, "enabled": false})
	})
	sc.Step(`^I add the filter rule "([^"]*)" that skips messages from (\w[\w ]*?)$`, func(ctx context.Context, title, name string) error {
		st := current(ctx)
		when := []any{map[string]any{"field": "sender_name", "op": "is", "values": []string{st.person(name).Name}}}
		return st.do(ctx, "attention_create_filter", map[string]any{"title": title, "action": "skip", "conditions": when})
	})
	sc.Step(`^I send (\w[\w ]*?)'s message "([^"]*)" back to the attention agent$`, func(ctx context.Context, name, text string) error {
		st := current(ctx)
		r, err := st.review(ctx, name, text)
		if err != nil {
			return err
		}
		return st.do(ctx, "attention_update_reviews", map[string]any{"message_ids": []string{str(r, "message_id")}, "action": "review_again"})
	})
	// The assistant, asked from the conversation as an API client asks it:
	// the composer's reply button, or a task made from the message (an
	// empty task editor on screen).
	sc.Step(`^I ask for a (reply|task) (?:to|from) `+whoRe+` on (\S+)$`, func(ctx context.Context, what, who, on string) error {
		st := current(ctx)
		id, err := st.conversationID(ctx, st.target(who, on))
		if err != nil {
			return err
		}
		args := map[string]any{"conversation_id": id, "text": "Write my reply in the composer.", "current": map[string]any{"page": "inbox"}}
		if what == "task" {
			args["text"], args["current"] = "Make a task from this message.", map[string]any{"page": "inbox", "task": map[string]any{}}
		}
		return st.ask(ctx, args)
	})
	// The assistant, asked through the API with the task or event as the
	// client has it on screen; asks continue the scenario's chat.
	sc.Step(`^I ask the assistant about the (task|event) "([^"]*)": "([^"]*)"$`, func(ctx context.Context, kind, title, ask string) error {
		st := current(ctx)
		id, err := st.itemID(ctx, kind, title)
		if err != nil {
			return err
		}
		return st.ask(ctx, map[string]any{kind + "_id": id, "text": ask, "current": map[string]any{"page": kind + "s"}})
	})
	sc.Step(`^I ask the assistant for a new task: "([^"]*)"$`, func(ctx context.Context, ask string) error {
		blank := map[string]any{"title": "", "notes": "", "due": "", "priority": "none", "list": ""}
		return current(ctx).ask(ctx, map[string]any{"text": ask, "current": map[string]any{"page": "tasks", "task": blank}})
	})
	sc.Step(`^the agent replies "([^"]*)"$`, func(ctx context.Context, text string) error {
		out, err := current(ctx).result()
		if err != nil {
			return err
		}
		if got := str(out, "answer"); got != text {
			return fmt.Errorf("the agent replies %q", got)
		}
		return nil
	})
	sc.Step(`^the agent holds a call of (\w+)$`, func(ctx context.Context, tool string) error {
		c, err := current(ctx).heldCall()
		if err != nil {
			return err
		}
		if str(c, "tool") != tool || str(c, "status") != "pending" {
			return fmt.Errorf("the held call is %v", c)
		}
		return nil
	})
	sc.Step(`^I (run|skip) the held call$`, func(ctx context.Context, verb string) error {
		st := current(ctx)
		ch, err := st.call(ctx, "agents_get_chat", map[string]any{"agent": assistant.Name, "chat_id": st.chat})
		if err != nil {
			return err
		}
		st.last = ch
		c, err := st.heldCall()
		if err != nil {
			return err
		}
		return st.do(ctx, "agents_answer_call", map[string]any{"agent": assistant.Name, "chat_id": st.chat, "call_id": str(c, "call_id"), "run": verb == "run"})
	})
	sc.Step(`^the chat about the (task|event) "([^"]*)" has (\d+) asks?$`, func(ctx context.Context, kind, title string, n int) error {
		st := current(ctx)
		id, err := st.itemID(ctx, kind, title)
		if err != nil {
			return err
		}
		out, err := st.call(ctx, "agents_list_chats", map[string]any{"agent": assistant.Name, kind + "_id": id})
		if err != nil {
			return err
		}
		chats := list(out, "chats")
		if len(chats) != 1 || chats[0]["asks"] != float64(n) {
			return fmt.Errorf("the chats about it are %v", chats)
		}
		return nil
	})
	sc.Step(`^I save the drafted task$`, func(ctx context.Context) error {
		st := current(ctx)
		out, err := st.result()
		if err != nil {
			return err
		}
		d, ok := out["task"].(map[string]any)
		if !ok {
			return fmt.Errorf("the last action drafted no task: %v", out)
		}
		args := map[string]any{"title": str(d, "title"), "list": str(d, "list"), "from": d["from"]}
		set(args, "notes", str(d, "notes"))
		set(args, "due", str(d, "due"))
		return st.do(ctx, "todo_create_task", args)
	})
	sc.Step(`^the draft (?:says|is titled) "([^"]*)"$`, func(ctx context.Context, text string) error {
		out, err := current(ctx).result()
		if err != nil {
			return err
		}
		if got := cmp.Or(str(out, "draft.text"), str(out, "task.title"), str(out, "event.title")); got != text {
			return fmt.Errorf("the draft says %q", got)
		}
		return nil
	})
	sc.Step(`^the drafted task comes from my conversation with `+whoRe+` on (\S+)$`, func(ctx context.Context, who, on string) error {
		st := current(ctx)
		out, err := st.result()
		if err != nil {
			return err
		}
		id, err := st.conversationID(ctx, st.target(who, on))
		if err != nil {
			return err
		}
		if got := str(out, "task.from.conversation_id"); got != id {
			return fmt.Errorf("the drafted task comes from %q, not %s (%s)", got, st.target(who, on), id)
		}
		return nil
	})

	sc.Step(`^Attention shows an? (reply|act|info) attention for (\w[\w ]*?) saying "([^"]*)"$`, func(ctx context.Context, kind, name, summary string) error {
		at, err := current(ctx).attention(ctx, name, "open")
		if err != nil {
			return err
		}
		if str(at, "kind") != kind || str(at, "summary") != summary {
			return fmt.Errorf("%s's attention is %s: %q", name, str(at, "kind"), str(at, "summary"))
		}
		return nil
	})
	sc.Step(`^Attention shows no attention for (\w[\w ]*?)$`, func(ctx context.Context, name string) error {
		at, err := current(ctx).attention(ctx, name, "open")
		return none(err, func() string {
			return fmt.Sprintf("Attention shows %s: %s %q", name, str(at, "kind"), str(at, "summary"))
		})
	})
	sc.Step(`^Attention shows one attention for (\w[\w ]*?), on (.+)$`, func(ctx context.Context, name, ons string) error {
		st := current(ctx)
		at, err := st.attention(ctx, name, "open")
		if err != nil {
			return err
		}
		var want []string
		for _, on := range splitList(ons) {
			id, err := st.conversationID(ctx, st.target(name, on))
			if err != nil {
				return err
			}
			want = append(want, id)
		}
		var got []string
		for _, c := range list(at, "conversations") {
			got = append(got, str(c, "id"))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return fmt.Errorf("%s's attention covers %v, not %v", name, got, want)
		}
		return nil
	})
	sc.Step(`^(\w[\w ]*?)'s attention is done: "([^"]*)"$`, func(ctx context.Context, name, note string) error {
		at, err := current(ctx).attention(ctx, name, "done")
		if err != nil {
			return err
		}
		if str(at, "done_reason") != "agent" || str(at, "note") != note {
			return fmt.Errorf("%s's attention is done by %s: %q", name, str(at, "done_reason"), str(at, "note"))
		}
		return nil
	})
	sc.Step(`^the review of (\w[\w ]*?)'s message "([^"]*)" is (`+strings.Join(sortedKeys(reviewStates), "|")+`)(?:: "([^"]*)")?$`, func(ctx context.Context, name, text, state, reason string) error {
		r, err := current(ctx).review(ctx, name, text)
		if err != nil {
			return err
		}
		if !slices.Contains(reviewStates[state], str(r, "status")) || (reason != "" && str(r, "reason") != reason) {
			return fmt.Errorf("the review of %s's message %q is %s: %q", name, text, str(r, "status"), str(r, "reason"))
		}
		return nil
	})

	sc.Step(`^the model was asked by (\w+) about (\w[\w ]*?)(?:, given "([^"]*)")?$`, func(ctx context.Context, agent, name, given string) error {
		st := current(ctx)
		calls, err := st.calls(ctx)
		if err != nil {
			return err
		}
		full := st.person(name).Name
		for _, c := range calls {
			var in any
			if c.Agent != agent || json.Unmarshal(c.Input, &in) != nil {
				continue
			}
			if hasString(in, func(s string) bool { return s == full }) && (given == "" || hasString(in, func(s string) bool { return strings.Contains(s, given) })) {
				return nil
			}
		}
		return fmt.Errorf("%s did not ask the model about %s%s (%d calls; see llm-calls.json)", agent, full, map[bool]string{true: "", false: ", given " + given}[given == ""], len(calls))
	})
	sc.Step(`^the (assistant|\w+ agent) looked up "([^"]*)"$`, func(ctx context.Context, agent, text string) error {
		agent = strings.TrimSuffix(agent, " agent")
		calls, err := current(ctx).calls(ctx)
		if err != nil {
			return err
		}
		for _, c := range calls {
			if c.Agent == agent && slices.ContainsFunc(c.Results, func(r agents.Result) bool { return !r.IsError && strings.Contains(r.Output, text) }) {
				return nil
			}
		}
		return fmt.Errorf("no tool result the %s agent read holds %q (%d model calls; see llm-calls.json)", agent, text, len(calls))
	})
	sc.Step(`^the model was not asked$`, func(ctx context.Context) error {
		calls, err := current(ctx).calls(ctx)
		if err != nil {
			return err
		}
		if len(calls) > 0 {
			return fmt.Errorf("the model was asked %d times, first by %s", len(calls), calls[0].Agent)
		}
		return nil
	})
}

// about is the When of an answer about the conversation with the person
// called name (they are among its messages' senders), with more paths and
// values to match (see sim.Answer).
func (sc *scenario) about(name string, more ...any) map[string]any {
	when := map[string]any{"messages": has(sc.person(name).Name)}
	for i := 0; i+1 < len(more); i += 2 {
		when[more[i].(string)] = more[i+1]
	}
	return when
}

// aboutConversation is the When of an on-request answer about the
// conversation with the person called name (they are among its messages'
// senders).
func (sc *scenario) aboutConversation(name string) map[string]any {
	return map[string]any{"conversation.messages": has(sc.person(name).Name)}
}

// taskDraft is the whole input of screen_set_task: a task titled title,
// due due ("" for none).
func taskDraft(title, due string) map[string]any {
	return map[string]any{"title": title, "notes": "", "due": due, "priority": "none", "list_id": "", "existing_task_id": "", "why": "The message asks for it."}
}

// lookThen is the assistant's answer when: it makes call look, then
// writes on screen with call write, then says it did.
func lookThen(when map[string]any, look, write sim.ToolCall) sim.Answer {
	return sim.Answer{Agent: assistant.Name, When: when, Turns: []sim.Turn{{Calls: []sim.ToolCall{look}}, {Calls: []sim.ToolCall{write}}, {Final: "Done."}}}
}

// has is the When value that holds text, without case.
func has(text string) map[string]any { return map[string]any{"contains": text} }

// hasString reports whether a decoded JSON value holds a string for which
// ok is true, at any depth.
func hasString(v any, ok func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return ok(x)
	case []any:
		return slices.ContainsFunc(x, func(e any) bool { return hasString(e, ok) })
	case map[string]any:
		for _, e := range x {
			if hasString(e, ok) {
				return true
			}
		}
	}
	return false
}

// script adds a scripted answer: to the world before Middlebird runs, to the
// running simulation after.
func (sc *scenario) script(ctx context.Context, a sim.Answer) error {
	if sc.g == nil {
		sc.world.LLM = append(sc.world.LLM, a)
		return nil
	}
	return sc.g.sim(ctx, http.MethodPost, "llm", a, nil)
}

// calls are the model calls so far.
func (sc *scenario) calls(ctx context.Context) ([]sim.Call, error) {
	g, err := sc.running(ctx)
	if err != nil {
		return nil, err
	}
	var out []sim.Call
	return out, g.sim(ctx, http.MethodGet, "llm/calls", nil, &out)
}

// attention is the one attention in status (open, done, …) whose person
// is the one called name.
func (sc *scenario) attention(ctx context.Context, name, status string) (map[string]any, error) {
	out, err := sc.call(ctx, "attention_list_attentions", map[string]any{"statuses": []string{status}, "limit": 100})
	if err != nil {
		return nil, err
	}
	full := sc.person(name).Name
	var found []map[string]any
	for _, at := range list(out, "attentions") {
		if str(at, "person.name") == full {
			found = append(found, at)
		}
	}
	switch len(found) {
	case 0:
		return nil, absent("%s attention for %s", status, name)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%d %s attentions for %s, not one", len(found), status, name)
}

// review is the review of the message from the person called name that
// says text: the one the intake took.
func (sc *scenario) review(ctx context.Context, name, text string) (map[string]any, error) {
	out, err := sc.call(ctx, "attention_list_reviews", map[string]any{"limit": 200})
	if err != nil {
		return nil, err
	}
	full := sc.person(name).Name
	var found []map[string]any
	for _, r := range list(out, "reviews") {
		if str(r, "message.sender_name") == full && str(r, "message.text") == text {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return nil, absent("review of %s's message %q", name, text)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%d reviews of %s's message %q, not one", len(found), name, text)
}

// strict fails a scenario whose agents made a model call the script does
// not cover (see sim.Model), that scripted answers it did not use up,
// whose last failed action no step checked, or that logged a panic.
func (sc *scenario) strict(ctx context.Context) error {
	var errs []error
	if sc.unchecked {
		errs = append(errs, fmt.Errorf("an action failed and no step checked it (that fails with …): %w", sc.lastErr))
	}
	calls, err := sc.calls(ctx)
	if err != nil {
		return err
	}
	for _, c := range calls {
		if c.Violation {
			errs = append(errs, fmt.Errorf("model call %d by %s failed: %s", c.Seq, c.Agent, c.Error))
		}
	}
	var unused []string
	if err := sc.g.sim(ctx, http.MethodGet, "llm/unused", nil, &unused); err != nil {
		return err
	}
	for _, u := range unused {
		errs = append(errs, fmt.Errorf("the scenario scripted an answer the model was not asked for: %s", u))
	}
	if b, err := sc.g.log(); err == nil && strings.Contains(b, "panic:") {
		errs = append(errs, errors.New("middlebird panicked; see middlebird.log"))
	}
	return errors.Join(errs...)
}

// heldCall is the first call held since the user last asked, in the chat
// of the last output.
func (sc *scenario) heldCall() (map[string]any, error) {
	chat, _ := sc.last["chat"].(map[string]any)
	steps := list(chat, "steps")
	if len(steps) == 0 {
		return nil, fmt.Errorf("the last action holds no chat: %v", sc.last)
	}
	var held map[string]any
	for _, st := range steps {
		switch {
		case str(st, "kind") == "user":
			held = nil
		case held == nil && st["held"] == true:
			held = st
		}
	}
	if held == nil {
		return nil, errors.New("the agent held no call")
	}
	return held, nil
}

// itemID is the ID of the task or event titled title.
func (sc *scenario) itemID(ctx context.Context, kind, title string) (string, error) {
	if kind == "task" {
		return sc.taskID(ctx, title)
	}
	return sc.eventID(ctx, title)
}

// ask asks the assistant with args, continuing the scenario's chat.
func (sc *scenario) ask(ctx context.Context, args map[string]any) error {
	set(args, "chat_id", sc.chat)
	err := sc.do(ctx, "agents_ask", args)
	if id := str(sc.last, "chat.id"); id != "" {
		sc.chat = id
	}
	return err
}
