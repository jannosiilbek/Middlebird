package e2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// scenario is one scenario's state. Given steps describe the world; the
// first other step starts Middlebird on it (see running), so a scenario reads
// as world, then actions, then outcomes.
type scenario struct {
	suite *suite
	name  string
	dir   string
	world *sim.World
	g     *middlebird
	// google is the alias of the user's Google account: the first Gmail
	// account a step names, or work.
	google string

	// lastErr is the error of the last action (see act), nil when it
	// worked; unchecked marks one that failed and that no step has
	// checked yet (see checked), which fails the next action and the
	// scenario.
	lastErr   error
	unchecked bool
	// last is the output of the last action, for Then steps about it.
	last map[string]any
	// chat is the chat with the assistant the scenario's asks continue.
	chat string
}

func newScenario(s *suite, name string) (*scenario, error) {
	dir, err := os.MkdirTemp(s.out, slug(name)+"-")
	if err != nil {
		return nil, err
	}
	w, err := sim.ParseWorld([]byte("{}"))
	if err != nil {
		return nil, err
	}
	w.LLM = append(w.LLM, s.answers...)
	return &scenario{suite: s, name: name, dir: dir, world: w}, nil
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = strings.Trim(nonWord.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// startup is how much simulated time Middlebird gets to settle after it
// starts, before the scenario's first action.
const startup = 10 * time.Second

// running starts Middlebird on the world described so far, once.
func (sc *scenario) running(ctx context.Context) (*middlebird, error) {
	if sc.g != nil {
		return sc.g, nil
	}
	if sc.suite.bin == "" {
		return nil, errors.New("the middlebird binary was not built")
	}
	g, err := startMiddlebird(ctx, sc.suite.bin, sc.dir, sc.world)
	if err != nil {
		return nil, err
	}
	sc.g = g
	// Middlebird indexes the world's history and links its people in the
	// background, within seconds (the linker polls every 5).
	return g, g.sim(ctx, http.MethodPost, "settle", map[string]string{"advance": startup.String()}, nil)
}

// booted reports whether Middlebird runs already: world steps after that are
// mistakes in the feature.
func (sc *scenario) booted() error {
	if sc.g != nil {
		return errors.New("the world is fixed once Middlebird runs; put this step before the first When or Then")
	}
	return nil
}

// person returns the world's person called name (their key is the name
// as a slug: ann-example), adding them when new.
func (sc *scenario) person(name string) *sim.Person {
	key := slug(name)
	if p, ok := sc.world.People[key]; ok {
		return p
	}
	p := &sim.Person{Key: key, Name: name}
	sc.world.People[key] = p
	return p
}

// key is the world key of the person called name, or sim.MeKey for I/me.
func (sc *scenario) key(name string) string {
	switch strings.ToLower(name) {
	case "i", "me":
		return sim.MeKey
	}
	return sc.person(name).Key
}

// on checks a network or Gmail account the way features name them
// (whatsapp, gmail:work) and returns its simulation name. Before Middlebird
// runs, naming one puts the user on it.
func (sc *scenario) on(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if sc.g != nil {
		return n
	}
	if !sim.IsGmail(n) {
		if !slices.Contains(sc.world.Me.Networks, n) {
			sc.world.Me.Networks = append(sc.world.Me.Networks, n)
		}
		return n
	}
	alias := strings.TrimPrefix(n, "gmail:")
	if sc.world.Me.Gmail == nil {
		sc.world.Me.Gmail = map[string]string{}
	}
	if _, ok := sc.world.Me.Gmail[alias]; !ok {
		sc.world.Me.Gmail[alias] = "me@" + alias + ".example"
	}
	if sc.google == "" {
		sc.google = alias
	}
	return n
}

// googleAccount is the alias of the user's Google account, which holds
// their tasks, events and contacts (see scenario.google).
func (sc *scenario) googleAccount() string {
	if sc.google == "" {
		sc.on("gmail:work")
	}
	return sc.google
}

// reachable is the world key of the person called name, with what on
// needs to reach them (sim.World.Reachable).
func (sc *scenario) reachable(name, on string) string {
	key := sc.key(name)
	if key != sim.MeKey {
		if err := sc.world.Reachable(sc.world.People[key], on); err != nil {
			panic(err)
		}
	}
	return key
}

// --- targets: a person or a group on a network ---

// whoRe is how features name whom a conversation is with: a person (Ann
// Example) or a group (the group "Book club").
const whoRe = `(\w[\w ]*?|the group "[^"]*")`

var groupName = regexp.MustCompile(`^the group "([^"]*)"$`)

// target is a conversation as a feature names it: with a person, or a
// group, on a network or Gmail account.
type target struct {
	who   string // the person's name, or the group's
	group bool
	on    string
}

func (sc *scenario) target(who, on string) target {
	if m := groupName.FindStringSubmatch(who); m != nil {
		return target{who: m[1], group: true, on: sc.on(on)}
	}
	return target{who: who, on: sc.on(on)}
}

func (t target) String() string {
	if t.group {
		return fmt.Sprintf("the group %q on %s", t.who, t.on)
	}
	return fmt.Sprintf("the conversation with %s on %s", t.who, t.on)
}

// worldConversation is the world's conversation for t (with subject, for
// email), created when new.
func (sc *scenario) worldConversation(t target, subject string) *sim.Conversation {
	key := ""
	if !t.group {
		key = sc.reachable(t.who, t.on)
	}
	for _, c := range sc.world.Conversations {
		if c.On == t.on && c.With == key && (!t.group || c.Group == t.who) && (subject == "" || c.Subject == subject) {
			return c
		}
	}
	c := &sim.Conversation{On: t.on, With: key, Subject: subject}
	if t.group {
		c.Group = t.who
	}
	if sim.IsGmail(t.on) && subject == "" {
		c.Subject = "Hello"
	}
	sc.world.Conversations = append(sc.world.Conversations, c)
	return c
}

// conversation finds t's conversation through the inbox, as a client
// would, and checks it is t's: on its network, with the person (or the
// group's name).
func (sc *scenario) conversation(ctx context.Context, t target) (map[string]any, error) {
	args := map[string]any{"limit": 50}
	if sim.IsGmail(t.on) {
		args["accounts"] = []string{t.on}
	} else {
		args["sources"] = []string{t.on}
	}
	if t.group {
		args["types"], args["name_contains"] = []string{"group"}, t.who
	} else {
		args["types"], args["contact"] = []string{"direct", "email"}, sc.person(t.who).Name
	}
	out, err := sc.call(ctx, "inbox_list_conversations", args)
	if err != nil {
		return nil, err
	}
	want := t.who
	if !t.group {
		want = sc.person(t.who).Name
	}
	for _, c := range list(out, "conversations") {
		id := str(c, "id")
		if !strings.HasPrefix(id, t.on+":") && !strings.HasPrefix(id, t.on+"/") {
			continue
		}
		// An email thread is named by its subject; the contact filter
		// is what ties it to the person.
		if str(c, "type") == "email" || str(c, "name") == want {
			return c, nil
		}
	}
	return nil, absent("%s", t)
}

// conversationID is the ID of t's conversation.
func (sc *scenario) conversationID(ctx context.Context, t target) (string, error) {
	c, err := sc.conversation(ctx, t)
	return str(c, "id"), err
}

// --- actions and their outcomes ---

// call runs an operation, for a lookup: nothing is kept.
func (sc *scenario) call(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	g, err := sc.running(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := g.op(ctx, op, args, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// do runs an operation as the user's action: its output is the last
// result, and an error Middlebird answers with is the action's outcome (see
// act), as is the first item of a batch's failed list.
func (sc *scenario) do(ctx context.Context, op string, args map[string]any) error {
	if err := sc.ready(); err != nil {
		return err
	}
	out, err := sc.call(ctx, op, args)
	sc.last = out
	if err == nil {
		if failed, _ := out["failed"].([]any); len(failed) > 0 {
			err = &apiError{Status: http.StatusOK, Code: "failed", Message: fmt.Sprint(failed[0])}
		}
	}
	return sc.act(err)
}

// ready fails an action that follows one whose failure no step checked:
// the scenario would go on from a state it did not mean.
func (sc *scenario) ready() error {
	if sc.unchecked {
		return fmt.Errorf("an earlier action failed and no step checked it (that fails with …): %w", sc.lastErr)
	}
	return nil
}

// act keeps the outcome of an action: an error Middlebird answered with is for
// a Then step to check (that fails with), anything else fails the step.
func (sc *scenario) act(err error) error {
	if err := sc.ready(); err != nil {
		return err
	}
	sc.lastErr, sc.unchecked = nil, false
	if err == nil {
		return nil
	}
	if _, ok := asAPIError(err); !ok {
		return err
	}
	sc.lastErr, sc.unchecked = err, true
	return nil
}

// outcome is the last action's error for a step that checks it: it
// counts as checked.
func (sc *scenario) outcome() error {
	sc.unchecked = false
	return sc.lastErr
}

// result is the last action's output, for a step that reads it; an
// action that failed fails the step.
func (sc *scenario) result() (map[string]any, error) {
	if err := sc.outcome(); err != nil {
		return nil, fmt.Errorf("the last action failed: %w", err)
	}
	return sc.last, nil
}

// settle lets simulated time pass and waits until Middlebird is quiet.
func (sc *scenario) settle(ctx context.Context, d time.Duration) error {
	g, err := sc.running(ctx)
	if err != nil {
		return err
	}
	return g.sim(ctx, http.MethodPost, "settle", map[string]string{"advance": d.String()}, nil)
}

// --- absence ---

// absence is a lookup that found nothing: the one error a step that
// expects nothing accepts (see absent).
type absence struct{ what string }

func (a absence) Error() string { return "no " + a.what }

func absent(format string, args ...any) error { return absence{fmt.Sprintf(format, args...)} }

// none is the outcome of a step that expects a lookup to find nothing:
// it passes when the lookup found nothing, fails with what it found
// (shown by found), and fails with any other error.
func none(err error, found func() string) error {
	if err == nil {
		return errors.New(found())
	}
	if errors.As(err, new(absence)) {
		return nil
	}
	return err
}

// --- reading features ---

// ago turns "2 hours", "3 days" or "5 minutes" into the relative world
// time -2h, -3d, -5m.
func ago(s string) (string, error) {
	d, err := duration(s)
	if err != nil {
		return "", err
	}
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("-%dd", d/(24*time.Hour)), nil
	}
	return "-" + d.String(), nil
}

// duration reads "90 seconds", "5 minutes", "2 hours", "3 days", "1 week".
func duration(s string) (time.Duration, error) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0, fmt.Errorf("%q: want a count and a unit, such as 5 minutes", s)
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return 0, fmt.Errorf("%q: %w", s, err)
	}
	units := map[string]time.Duration{"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour, "week": 7 * 24 * time.Hour}
	u, ok := units[strings.TrimSuffix(f[1], "s")]
	if !ok {
		return 0, fmt.Errorf("%q: the unit is seconds, minutes, hours, days or weeks", s)
	}
	return time.Duration(n) * u, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' }) {
		for _, q := range strings.Split(p, " and ") {
			if q = strings.TrimSpace(q); q != "" {
				out = append(out, q)
			}
		}
	}
	return out
}

// quoted reads a feature's list of quoted strings ("A", "B" and "C");
// none is the empty list.
func quoted(s string) []string {
	parts := strings.Split(s, `"`)
	var out []string
	for i := 1; i < len(parts); i += 2 {
		out = append(out, parts[i])
	}
	return out
}

// --- reading JSON ---

// str reads a string at a dotted path of a decoded JSON value; "" when
// the path is missing (see field for a value that must be there).
func str(v any, path string) string {
	s, _ := field(v, path)
	return s
}

// field reads the value at a dotted path of a decoded JSON value as text,
// and whether it is there.
func field(v any, path string) (string, bool) {
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		if v, ok = m[k]; !ok {
			return "", false
		}
	}
	if v == nil {
		return "", true
	}
	return fmt.Sprint(v), true
}

// list reads a list at a key of a decoded JSON object.
func list(v map[string]any, key string) []map[string]any {
	raw, _ := v[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, x := range raw {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// sortedKeys are m's keys, sorted.
func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// set puts v in args under k unless it is empty.
func set(args map[string]any, k, v string) {
	if v != "" {
		args[k] = v
	}
}
