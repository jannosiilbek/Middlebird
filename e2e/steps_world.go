package e2e

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// worldSteps describe the world before Middlebird starts, and the faults of
// its networks.
func worldSteps(sc stepper) {
	sc.Step(`^the user is on (.+) only$`, func(ctx context.Context, names string) error {
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		st.world.Me.Networks = []string{}
		for _, n := range splitList(names) {
			st.on(n)
		}
		return nil
	})
	sc.Step(`^(\w[\w ]*?) has the (phone number|email address) (\S+)$`, func(ctx context.Context, name, what, v string) error {
		return current(ctx).describe(name, func(p *sim.Person) {
			if what == "phone number" {
				p.Phone = v
			} else {
				p.Email = v
			}
		})
	})
	sc.Step(`^(\w[\w ]*?) works at (.+)$`, func(ctx context.Context, name, org string) error {
		return current(ctx).describe(name, func(p *sim.Person) { p.Org = org })
	})
	sc.Step(`^(\w[\w ]*?) is an automated sender$`, func(ctx context.Context, name string) error {
		return current(ctx).describe(name, func(p *sim.Person) { p.Automated = true })
	})

	// History: what was said before Middlebird starts.
	sc.Step(`^(\w[\w ]*?) wrote(?: to `+whoRe+`)? on (\S+)(?: about "([^"]*)")? (\d+ \w+) ago: "([^"]*)"$`, func(ctx context.Context, name, who, on, subject, when, text string) error {
		st := current(ctx)
		if st.key(name) == sim.MeKey && who == "" {
			return fmt.Errorf("say whom I wrote to: I wrote to Ann Example on %s …", on)
		}
		t := st.target(cmp.Or(who, name), on)
		if st.key(name) != sim.MeKey && who != "" && !t.group {
			return fmt.Errorf("%s writes to me or to a group, not to %s", name, who)
		}
		return st.history(name, t, subject, when, text)
	})
	sc.Step(`^I (read|archived) my conversation with `+whoRe+` on (\S+)$`, func(ctx context.Context, what, who, on string) error {
		st := current(ctx)
		if err := st.booted(); err != nil {
			return err
		}
		c := st.worldConversation(st.target(who, on), "")
		if what == "archived" {
			c.Archived = true
		}
		for _, m := range c.Messages {
			m.Read = true
		}
		return nil
	})

	// Faults: a network or Google account that fails, then works again.
	sc.Step(`^(\S+) fails to (send|update|sync)(?: because (`+faultReasons+`))?(?: (\d+) times?)?$`, func(ctx context.Context, on, op, why, times string) error {
		st := current(ctx)
		g, err := st.running(ctx)
		if err != nil {
			return err
		}
		n, _ := strconv.Atoi(times)
		return g.sim(ctx, http.MethodPost, "faults", sim.Fault{Target: st.on(on), Op: op, Kind: faultKinds[why], Count: n}, nil)
	})
	sc.Step(`^(\S+) works again$`, func(ctx context.Context, on string) error {
		st := current(ctx)
		g, err := st.running(ctx)
		if err != nil {
			return err
		}
		return g.sim(ctx, http.MethodDelete, "faults?target="+url.QueryEscape(st.on(on)), nil, nil)
	})
}

// faultKinds are the kinds of Google failure (googlefake.Kinds) as
// features say them; none is unreachable.
var faultKinds = map[string]string{
	"it is unavailable":     googlefake.Unavailable,
	"it is rate limited":    googlefake.RateLimited,
	"the login was revoked": googlefake.AuthRevoked,
	"the scope is missing":  googlefake.ScopeMissing,
	"the history expired":   googlefake.NotFound,
}

var faultReasons = strings.Join(sortedKeys(faultKinds), "|")

// describe changes the person called name before Middlebird starts.
func (sc *scenario) describe(name string, change func(*sim.Person)) error {
	if err := sc.booted(); err != nil {
		return err
	}
	change(sc.person(name))
	return nil
}

// history adds a message from the person called from (or I) to t's
// conversation in the world.
func (sc *scenario) history(from string, t target, subject, when, text string) error {
	if err := sc.booted(); err != nil {
		return err
	}
	at, err := ago(when)
	if err != nil {
		return err
	}
	c := sc.worldConversation(t, subject)
	sender := sc.reachable(from, t.on)
	if t.group && sender != sim.MeKey && !slices.Contains(c.Members, sender) {
		c.Members = append(c.Members, sender)
	}
	c.Messages = append(c.Messages, &sim.Message{From: sender, At: at, Text: text})
	return nil
}
