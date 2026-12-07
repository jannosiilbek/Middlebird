package e2e

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// products names the Google apps as features name them, by source.
var products = map[string]string{"Google Tasks": "gtasks", "Google Calendar": "gcal", "Google Contacts": "gcontacts"}

// appSteps are the user's tasks, calendar and contacts: what is in their
// Google account, what the user does with them in Middlebird and what Google
// was told.
func appSteps(sc stepper) {
	sc.Step(`^my (?:"([^"]*)" list|tasks) (?:has|have) "([^"]*)"(?: due (\S+))?( done)?$`, func(ctx context.Context, listName, title, due, done string) error {
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		st.world.Tasks = append(st.world.Tasks, &sim.Task{Account: st.googleAccount(), List: listName, Title: title, Due: due, Done: done != ""})
		return nil
	})
	sc.Step(`^my calendar has "([^"]*)" at (\S+)(?: with (.+))?$`, func(ctx context.Context, title, at, with string) error {
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		e := &sim.Event{Account: st.googleAccount(), Title: title, Start: st.local(at)}
		for _, name := range splitList(with) {
			e.With = append(e.With, st.reachable(name, "gmail:"+st.googleAccount()))
		}
		st.world.Events = append(st.world.Events, e)
		return nil
	})
	sc.Step(`^(\w[\w ]*?) is in my Google contacts$`, func(ctx context.Context, name string) error {
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		p := st.person(name)
		p.Contact = append(p.Contact, st.googleAccount())
		return nil
	})

	sc.Step(`^I add the task "([^"]*)"(?: to "([^"]*)")?(?: due (\S+))?$`, func(ctx context.Context, title, listName, due string) error {
		st := current(ctx)
		args := map[string]any{"title": title}
		set(args, "list", listName)
		set(args, "due", due)
		return st.do(ctx, "todo_create_task", args)
	})
	sc.Step(`^I (complete|reopen) the task "([^"]*)"$`, func(ctx context.Context, verb, title string) error {
		st := current(ctx)
		id, err := st.taskID(ctx, title)
		if err != nil {
			return err
		}
		return st.do(ctx, "todo_complete_task", map[string]any{"task_ids": []string{id}, "completed": verb == "complete"})
	})
	sc.Step(`^I delete the task "([^"]*)"$`, func(ctx context.Context, title string) error {
		st := current(ctx)
		id, err := st.taskID(ctx, title)
		if err != nil {
			return err
		}
		return st.do(ctx, "todo_delete_task", map[string]any{"task_id": id})
	})
	sc.Step(`^I cancel the event "([^"]*)"$`, func(ctx context.Context, title string) error {
		st := current(ctx)
		id, err := st.eventID(ctx, title)
		if err != nil {
			return err
		}
		return st.do(ctx, "calendar_delete_event", map[string]any{"event_id": id})
	})
	sc.Step(`^I schedule "([^"]*)" at (\S+)(?: with (.+))?$`, func(ctx context.Context, title, at, with string) error {
		st := current(ctx)
		args := map[string]any{"title": title, "start": at}
		var emails []string
		for _, name := range splitList(with) {
			emails = append(emails, st.world.People[st.reachable(name, "gmail:"+st.googleAccount())].Email)
		}
		if len(emails) > 0 {
			args["attendees"] = emails
		}
		return st.do(ctx, "calendar_create_event", args)
	})
	sc.Step(`^I move "([^"]*)" to (\S+)$`, func(ctx context.Context, title, at string) error {
		st := current(ctx)
		id, err := st.eventID(ctx, title)
		if err != nil {
			return err
		}
		return st.do(ctx, "calendar_update_event", map[string]any{"event_id": id, "start": at})
	})

	sc.Step(`^my (open|completed) tasks (?:are|is) (.+)$`, func(ctx context.Context, status, titles string) error {
		st := current(ctx)
		out, err := st.call(ctx, "todo_list_tasks", map[string]any{"status": status, "limit": 200})
		if err != nil {
			return err
		}
		var got []string
		for _, t := range list(out, "tasks") {
			got = append(got, str(t, "title"))
		}
		want := quoted(titles)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return fmt.Errorf("my %s tasks are %q", status, got)
		}
		return nil
	})
	sc.Step(`^the task "([^"]*)" (?:is due (\S+)|has no due date)$`, func(ctx context.Context, title, due string) error {
		t, err := current(ctx).task(ctx, title)
		if err != nil {
			return err
		}
		if got := str(t, "due"); got != due {
			return fmt.Errorf("%q is due %q", title, got)
		}
		return nil
	})

	sc.Step(`^the task "([^"]*)" is in "([^"]*)"$`, func(ctx context.Context, title, listName string) error {
		t, err := current(ctx).task(ctx, title)
		if err != nil {
			return err
		}
		if got := str(t, "list"); got != listName {
			return fmt.Errorf("%q is in %q", title, got)
		}
		return nil
	})
	sc.Step(`^my calendar shows "([^"]*)" at (\S+)$`, func(ctx context.Context, title, at string) error {
		st := current(ctx)
		e, err := st.event(ctx, title)
		if err != nil {
			return err
		}
		if got := str(e, "start"); !strings.HasPrefix(got, at) {
			return fmt.Errorf("%q starts at %s", title, got)
		}
		return nil
	})
	sc.Step(`^my calendar does not show "([^"]*)"$`, func(ctx context.Context, title string) error {
		e, err := current(ctx).event(ctx, title)
		return none(err, func() string { return fmt.Sprintf("my calendar shows %q at %s", title, str(e, "start")) })
	})
	sc.Step(`^"([^"]*)" invites (.+)$`, func(ctx context.Context, title, names string) error {
		st := current(ctx)
		e, err := st.event(ctx, title)
		if err != nil {
			return err
		}
		var got []string
		attendees, _ := e["attendees"].([]any)
		for _, a := range attendees {
			if m, ok := a.(map[string]any); ok && str(m, "self") != "true" {
				got = append(got, str(m, "email"))
			}
		}
		var want []string
		for _, name := range splitList(names) {
			want = append(want, st.person(name).Email)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return fmt.Errorf("%q invites %q, not %q", title, got, want)
		}
		return nil
	})
	sc.Step(`^my contact (\w[\w ]*?) has (?:a (Google Contacts) card|an? (\S+) handle)$`, func(ctx context.Context, name, product, network string) error {
		st := current(ctx)
		c, err := st.contact(ctx, name)
		if err != nil {
			return err
		}
		key, source := "handles", strings.SplitN(st.on(network), ":", 2)[0]
		if product != "" {
			key, source = "cards", products[product]
		}
		var have []string
		for _, h := range list(c, key) {
			if str(h, "source") == source {
				return nil
			}
			have = append(have, str(h, "source"))
		}
		return fmt.Errorf("%s's %s are on %v, not %s", name, key, have, source)
	})
	sc.Step(`^(\w[\w ]*?) and (\w[\w ]*?) are different contacts$`, func(ctx context.Context, a, b string) error {
		st := current(ctx)
		ca, err := st.contact(ctx, a)
		if err != nil {
			return err
		}
		cb, err := st.contact(ctx, b)
		if err != nil {
			return err
		}
		if str(ca, "id") == str(cb, "id") {
			return fmt.Errorf("%s and %s are one contact, %s", a, b, str(ca, "id"))
		}
		return nil
	})
	sc.Step(`^my contact (\w[\w ]*?) is at (.+)$`, func(ctx context.Context, name, org string) error {
		c, err := current(ctx).contact(ctx, name)
		if err != nil {
			return err
		}
		if got := str(c, "organization"); got != org {
			return fmt.Errorf("%s works at %q", name, got)
		}
		return nil
	})
	sc.Step(`^(Google \w+) was told to (create|update|complete|reopen|delete) "([^"]*)"$`, func(ctx context.Context, product, verb, title string) error {
		st := current(ctx)
		on := products[product] + ":" + st.googleAccount()
		kind := map[string]string{"reopen": sim.EffectUpdate}[verb]
		es, err := st.effects(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(es, func(e sim.Effect) bool { return e.On == on && e.Kind == cmp.Or(kind, verb) && e.Text == title }) {
			return nil
		}
		return fmt.Errorf("%s was not told to %s %q; it was told: %s", on, verb, title, describe(es))
	})
}

// local reads a feature's time of day, 2026-10-30T10:00 in the user's
// time zone, as the world's RFC 3339.
func (sc *scenario) local(at string) string {
	t, err := time.ParseInLocation("2006-01-02T15:04", at, sc.world.Location())
	if err != nil {
		return at // the world's check reports it
	}
	return t.Format(time.RFC3339)
}

// task is the task titled title, open or done.
func (sc *scenario) task(ctx context.Context, title string) (map[string]any, error) {
	out, err := sc.call(ctx, "todo_list_tasks", map[string]any{"status": "all", "limit": 200})
	if err != nil {
		return nil, err
	}
	for _, t := range list(out, "tasks") {
		if str(t, "title") == title {
			return t, nil
		}
	}
	return nil, absent("task %q", title)
}

func (sc *scenario) taskID(ctx context.Context, title string) (string, error) {
	t, err := sc.task(ctx, title)
	return str(t, "id"), err
}

// event is the event titled title in the user's calendars, from a week
// before the world's start to a year after.
func (sc *scenario) event(ctx context.Context, title string) (map[string]any, error) {
	now := sc.world.Now
	out, err := sc.call(ctx, "calendar_list_events", map[string]any{"after": now.AddDate(0, 0, -7).Format(time.RFC3339), "before": now.AddDate(1, 0, 0).Format(time.RFC3339), "limit": 200})
	if err != nil {
		return nil, err
	}
	for _, e := range list(out, "events") {
		if str(e, "title") == title {
			return e, nil
		}
	}
	return nil, absent("event %q", title)
}

func (sc *scenario) eventID(ctx context.Context, title string) (string, error) {
	e, err := sc.event(ctx, title)
	return str(e, "id"), err
}

// contact is the contact called name, with its handles and cards.
func (sc *scenario) contact(ctx context.Context, name string) (map[string]any, error) {
	out, err := sc.call(ctx, "contacts_list_contacts", map[string]any{"query": sc.person(name).Name, "limit": 5})
	if err != nil {
		return nil, err
	}
	for _, c := range list(out, "contacts") {
		if str(c, "name") == sc.person(name).Name {
			return c, nil
		}
	}
	return nil, absent("contact %s", name)
}
