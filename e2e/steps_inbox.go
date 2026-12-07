package e2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// arrival is how long an arriving message takes to show: Gmail's
// connector polls the mailbox's history every 45 seconds.
const arrival = time.Minute

// middlebirdOnly names the changes as the accounts' middlebird_only lists do.
var middlebirdOnly = map[string]string{"read": "read", "unread": "unread", "archive": "archive", "unarchive": "archive"}

// inboxSteps are what arrives, what the user does in the inbox and what
// the networks were told.
func inboxSteps(sc stepper) {
	sc.Step(`^(\w[\w ]*?) writes(?: to `+whoRe+`)? on (\S+)(?: about "([^"]*)")?: "([^"]*)"$`, func(ctx context.Context, name, who, on, subject, text string) error {
		st := current(ctx)
		t := st.target(name, on)
		if who != "" {
			if t = st.target(who, on); !t.group {
				return fmt.Errorf("%s writes to me or to a group, not to %s", name, who)
			}
		}
		return st.arrive(ctx, name, t, subject, text)
	})
	sc.Step(`^(\d+ \w+) pass(?:es)?$`, func(ctx context.Context, d string) error {
		dur, err := duration(d)
		if err != nil {
			return err
		}
		return current(ctx).settle(ctx, dur)
	})

	sc.Step(`^I reply to `+whoRe+` on (\S+): "([^"]*)"$`, func(ctx context.Context, who, on, text string) error {
		st := current(ctx)
		id, err := st.conversationID(ctx, st.target(who, on))
		if err != nil {
			return err
		}
		return st.do(ctx, "inbox_reply", map[string]any{"conversation_id": id, "text": text})
	})
	sc.Step(`^I (mark|archive|unarchive) my conversation with `+whoRe+` on (\S+)(?: as (read|unread))?$`, func(ctx context.Context, verb, who, on, state string) error {
		st := current(ctx)
		id, err := st.conversationID(ctx, st.target(who, on))
		if err != nil {
			return err
		}
		args := map[string]any{"ids": []string{id}}
		if verb == "mark" {
			args["read"] = state == "read"
		} else {
			args["archived"] = verb == "archive"
		}
		return st.do(ctx, "inbox_update_conversations", args)
	})

	sc.Step(`^(\S+) delivered to `+whoRe+`: "([^"]*)"$`, func(ctx context.Context, on, who, text string) error {
		st := current(ctx)
		t := st.target(who, on)
		id, err := st.conversationID(ctx, t)
		if err != nil {
			return err
		}
		es, err := st.effects(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(es, func(e sim.Effect) bool {
			return e.Kind == sim.EffectSend && e.On == t.on && e.ConversationID == id && written(e.Text) == text
		}) {
			return nil
		}
		return fmt.Errorf("%s did not deliver %q to %s (%s); it was told: %s", t.on, text, t, id, describe(es))
	})
	sc.Step(`^nothing was sent$`, func(ctx context.Context) error {
		es, err := current(ctx).effects(ctx)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(es, func(e sim.Effect) bool { return e.Kind == sim.EffectSend }); i >= 0 {
			return fmt.Errorf("something was sent: %s", describe(es[i:i+1]))
		}
		return nil
	})
	sc.Step(`^(\S+) (was|was not) told to (read|unread|archive|unarchive) my conversation with `+whoRe+`$`, func(ctx context.Context, on, was, kind, who string) error {
		st := current(ctx)
		t := st.target(who, on)
		id, err := st.conversationID(ctx, t)
		if err != nil {
			return err
		}
		es, err := st.effects(ctx)
		if err != nil {
			return err
		}
		told := slices.ContainsFunc(es, func(e sim.Effect) bool { return e.Kind == kind && e.On == t.on && e.ConversationID == id })
		if told != (was == "was") {
			return fmt.Errorf("%s %s told to %s %s (%s); it was told: %s", t.on, map[bool]string{true: "was", false: "was not"}[told], kind, t, id, describe(es))
		}
		return nil
	})
	sc.Step(`^(\S+) was told nothing$`, func(ctx context.Context, on string) error {
		st := current(ctx)
		on = st.on(on)
		es, err := st.effects(ctx)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(es, func(e sim.Effect) bool { return e.On == on }); i >= 0 {
			return fmt.Errorf("%s was told: %s", on, describe(es[i:i+1]))
		}
		return nil
	})
	sc.Step(`^my conversation with `+whoRe+` on (\S+) ends with (my|\w[\w ]*?'s) message "([^"]*)"$`, func(ctx context.Context, who, on, whose, text string) error {
		st := current(ctx)
		t := st.target(who, on)
		id, err := st.conversationID(ctx, t)
		if err != nil {
			return err
		}
		out, err := st.call(ctx, "inbox_get_messages", map[string]any{"conversation_id": id, "limit": 1})
		if err != nil {
			return err
		}
		ms := list(out, "messages")
		if len(ms) == 0 {
			return fmt.Errorf("%s has no messages", t)
		}
		m := ms[0]
		fromMe := str(m, "from_me") == "true"
		ok := fromMe == (whose == "my") && strings.TrimSpace(str(m, "text")) == text
		if ok && !fromMe {
			ok = str(m, "sender_name") == st.person(strings.TrimSuffix(whose, "'s")).Name
		}
		if !ok {
			return fmt.Errorf("%s ends with %q from %s (from me: %t)", t, str(m, "text"), str(m, "sender_name"), fromMe)
		}
		return nil
	})
	sc.Step(`^my conversation with `+whoRe+` on (\S+) is (read|unread|archived|in the inbox)$`, func(ctx context.Context, who, on, state string) error {
		st := current(ctx)
		t := st.target(who, on)
		c, err := st.conversation(ctx, t)
		if err != nil {
			return err
		}
		count, ok1 := field(c, "unread_count")
		archived, ok2 := field(c, "archived")
		if !ok1 || !ok2 {
			return fmt.Errorf("%s has no unread_count or archived: %v", t, c)
		}
		unread, isArchived := count != "0", archived == "true"
		if !map[string]bool{"read": !unread, "unread": unread, "archived": isArchived, "in the inbox": !isArchived}[state] {
			return fmt.Errorf("%s is not %s: unread_count %s, archived %t", t, state, count, isArchived)
		}
		return nil
	})
	sc.Step(`^that fails with "([^"]*)"$`, func(ctx context.Context, text string) error {
		err := current(ctx).outcome()
		if err == nil {
			return errors.New("it did not fail")
		}
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(text)) {
			return fmt.Errorf("it failed with: %w", err)
		}
		return nil
	})
	sc.Step(`^that works$`, func(ctx context.Context) error {
		if err := current(ctx).outcome(); err != nil {
			return fmt.Errorf("it failed: %w", err)
		}
		return nil
	})
	sc.Step(`^the (\S+) account is (ok|error|auth_error|not_logged_in)$`, func(ctx context.Context, on, state string) error {
		a, err := current(ctx).account(ctx, on)
		if err != nil {
			return err
		}
		if got := str(a, "state"); got != state {
			return fmt.Errorf("%s is %s: %s", on, got, str(a, "detail"))
		}
		return nil
	})
	sc.Step(`^the (\S+) account says (read|unread|archive|unarchive) is (made on the network|kept in Middlebird only)$`, func(ctx context.Context, on, change, where string) error {
		a, err := current(ctx).account(ctx, on)
		if err != nil {
			return err
		}
		only, _ := a["middlebird_only"].([]any)
		kept := slices.ContainsFunc(only, func(x any) bool { return fmt.Sprint(x) == middlebirdOnly[change] })
		if kept != (where == "kept in Middlebird only") {
			return fmt.Errorf("%s: middlebird_only is %v, so %s is not %s", on, only, change, where)
		}
		return nil
	})
}

// accountOps are the operations that list each kind of source's accounts.
var accountOps = map[string]string{"gtasks": "todo_list_accounts", "gcal": "calendar_list_accounts", "gcontacts": "contacts_list_accounts"}

// account is the account on (a network, gmail:<alias>, or a Google Tasks,
// Calendar or Contacts account such as gtasks:work), as its domain lists
// it.
func (sc *scenario) account(ctx context.Context, on string) (map[string]any, error) {
	on = sc.on(on)
	source, _, _ := strings.Cut(on, ":")
	op, ok := accountOps[source]
	if !ok {
		op = "inbox_list_accounts"
	}
	out, err := sc.call(ctx, op, nil)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, a := range list(out, "accounts") {
		id := cmp.Or(str(a, "id"), str(a, "account"))
		if id == on {
			return a, nil
		}
		ids = append(ids, id)
	}
	return nil, fmt.Errorf("no account %s among %v", on, ids)
}

// arrive delivers a message from the person called name to t's
// conversation and lets it arrive.
func (sc *scenario) arrive(ctx context.Context, name string, t target, subject, text string) error {
	in := sim.Inbound{From: sc.reachable(name, t.on), On: t.on, Subject: subject, Text: text}
	if t.group {
		in.Group = t.who
	}
	g, err := sc.running(ctx)
	if err != nil {
		return err
	}
	if err := g.sim(ctx, http.MethodPost, "inbound", in, nil); err != nil {
		return err
	}
	return sc.settle(ctx, arrival)
}

// effects is what Middlebird did on the networks so far.
func (sc *scenario) effects(ctx context.Context) ([]sim.Effect, error) {
	g, err := sc.running(ctx)
	if err != nil {
		return nil, err
	}
	var out []sim.Effect
	return out, g.sim(ctx, http.MethodGet, "outbox", nil, &out)
}

// written is what the user wrote of a message sent: its first paragraph,
// before what an email reply quotes.
func written(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	first, _, _ := strings.Cut(text, "\n\n")
	return strings.TrimSpace(first)
}

func describe(es []sim.Effect) string {
	if len(es) == 0 {
		return "nothing"
	}
	var b strings.Builder
	for i, e := range es {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s %s %s", e.On, e.Kind, cmp.Or(e.ConversationID, e.Item))
		if e.Text != "" {
			fmt.Fprintf(&b, " %q", e.Text)
		}
	}
	return b.String()
}
