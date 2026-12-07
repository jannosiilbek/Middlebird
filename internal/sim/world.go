// Package sim is Middlebird's simulator: `middlebird serve --sim <world.yaml>` runs
// the real gateway, the real domain connectors and the real agents against
// simulated outside ports, so end-to-end tests (e2e/) can drive Middlebird as a
// black box.
//
// The rule is to simulate at the narrowest interface Middlebird already owns:
//
//   - the chat networks (WhatsApp, Telegram, LinkedIn, Messenger, iMessage)
//     are replaced whole by Chat, a connector under the same ID that plugs
//     into the inbox exactly as the live one does (messaging.OpenConnector)
//     and copies its capabilities from the live connector's configs;
//   - the Google connectors (Gmail, Tasks, Calendar, Contacts) keep their
//     real code, with an in-memory fake of their Google API per account
//     (gmail.Fake, gtasks.Fake, gcal.Fake, gcontacts.Fake) behind their
//     private API interface;
//   - the agents call Model, which answers from scripted fixtures, and the
//     inbox embeds with messaging.HashEmbedder;
//   - time is a manual clock.Manual, so timers fire only when the test
//     moves time on (see Sim.Settle);
//   - secrets live in memory; Apple's apps (Reminders, Calendar, Contacts)
//     run switched off, and any other connector is refused.
//
// A World (YAML) is the outside world at boot: the user, the people they
// talk to, the conversations so far, their tasks and events, and the
// model's scripted answers.
package sim

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// ChatNetworks are the chat networks the simulator stands in for.
var ChatNetworks = []string{"whatsapp", "telegram", "linkedin", "messenger", "imessage"}

// Gmail is the email network.
const Gmail = "gmail"

// World is the simulated outside world at boot.
type World struct {
	// Now is when the simulation starts (default 2026-10-30T09:00:00Z).
	Now time.Time `yaml:"now"`
	// Timezone is the user's (default Europe/Tallinn).
	Timezone string `yaml:"timezone"`
	// Me is the user.
	Me Me `yaml:"me"`
	// People are the people the user talks to, by key (e.g. ann).
	People map[string]*Person `yaml:"people"`
	// Conversations are the history so far.
	Conversations []*Conversation `yaml:"conversations"`
	// Tasks are the tasks in the user's Google Tasks.
	Tasks []*Task `yaml:"tasks"`
	// Events are the events in the user's Google Calendars.
	Events []*Event `yaml:"events"`
	// Include are files of scripted answers (YAML lists of Answer, paths
	// relative to the world file), scripted before LLM.
	Include []string `yaml:"include"`
	// LLM are the model's scripted answers (see Model).
	LLM []Answer `yaml:"llm"`
	// Agents are the agents that run; none by default, so a scenario that
	// does not script the model never calls it.
	Agents []string `yaml:"agents"`
}

// Me is the user.
type Me struct {
	Name  string `yaml:"name"`
	Phone string `yaml:"phone"`
	// Gmail are the user's Gmail accounts: alias → address.
	Gmail map[string]string `yaml:"gmail"`
	// Networks are the chat networks the user is logged in to (default all).
	Networks []string `yaml:"networks"`
}

// Person is someone the user talks to.
type Person struct {
	Key   string `yaml:"-"`
	Name  string `yaml:"name"`
	Phone string `yaml:"phone"`
	Email string `yaml:"email"`
	Org   string `yaml:"org"`
	// Automated marks a sender that is a system (a newsletter, a bot),
	// which Middlebird tells by its address: it needs a no-reply one, such as
	// newsletter@acme.example (see Reachable).
	Automated bool `yaml:"automated"`
	// Contact are the Google accounts (aliases of me.gmail) whose Google
	// Contacts hold this person.
	Contact []string `yaml:"contact"`
}

// Task is a task in a Google account's Google Tasks.
type Task struct {
	// Account is the Google account's alias; default the only one.
	Account string `yaml:"account"`
	// List is the task list's title; default My Tasks, which every
	// account has. Another title makes that list.
	List  string `yaml:"list"`
	Title string `yaml:"title"`
	Notes string `yaml:"notes"`
	// Due is a date (YYYY-MM-DD) or a day relative to Now (+2d, -1d).
	Due  string `yaml:"due"`
	Done bool   `yaml:"done"`
}

// Event is an event in a Google account's primary calendar.
type Event struct {
	// Account is the Google account's alias; default the only one.
	Account string `yaml:"account"`
	Title   string `yaml:"title"`
	// Start and End are times as Message.At reads them; End defaults to an
	// hour after Start.
	Start       string `yaml:"start"`
	End         string `yaml:"end"`
	Location    string `yaml:"location"`
	Description string `yaml:"description"`
	// With are the people invited, by key; the first organises it.
	With []string `yaml:"with"`
}

// Conversation is one conversation of the history: with a person, or a
// group (Group names it, Members are who is in it), on a network
// (whatsapp, …) or a Gmail account (gmail:work).
type Conversation struct {
	With     string     `yaml:"with"`
	Group    string     `yaml:"group"`
	Members  []string   `yaml:"members"`
	On       string     `yaml:"on"`
	Subject  string     `yaml:"subject"`
	Archived bool       `yaml:"archived"`
	Messages []*Message `yaml:"messages"`
}

// Message is one message: from me or a person's key, at a time (RFC 3339,
// or relative to Now such as -2h or -3d), with text.
type Message struct {
	ID   string `yaml:"id"`
	From string `yaml:"from"`
	At   string `yaml:"at"`
	Text string `yaml:"text"`
	// Read marks a message from someone else as read already.
	Read bool `yaml:"read"`
}

// MeKey is the key of the user in From and Members.
const MeKey = "me"

// LoadWorld reads and checks a world file and the answers it includes.
func LoadWorld(path string) (*World, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the world file is the simulator's input, chosen by the test
	if err != nil {
		return nil, err
	}
	w, err := ParseWorld(b)
	if err != nil {
		return nil, err
	}
	var included []Answer
	for _, inc := range w.Include {
		if !filepath.IsAbs(inc) {
			inc = filepath.Join(filepath.Dir(path), inc)
		}
		as, err := LoadAnswers(inc)
		if err != nil {
			return nil, err
		}
		included = append(included, as...)
	}
	w.LLM = append(included, w.LLM...)
	return w, nil
}

// LoadAnswers reads a file of scripted answers (a YAML list of Answer).
func LoadAnswers(path string) ([]Answer, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a fixture file, chosen by the test
	if err != nil {
		return nil, err
	}
	var as []Answer
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&as); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i := range as {
		if err := as[i].check(); err != nil {
			return nil, fmt.Errorf("%s: answer %d: %w", path, i+1, err)
		}
	}
	return as, nil
}

// ParseWorld parses and checks a world.
func ParseWorld(b []byte) (*World, error) {
	w := &World{}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(w); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("world: %w", err)
	}
	if err := w.check(); err != nil {
		return nil, fmt.Errorf("world: %w", err)
	}
	return w, nil
}

func (w *World) check() error {
	if w.Now.IsZero() {
		w.Now = time.Date(2026, 10, 30, 9, 0, 0, 0, time.UTC)
	}
	if w.Timezone == "" {
		w.Timezone = "Europe/Tallinn"
	}
	if _, err := time.LoadLocation(w.Timezone); err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	if w.Me.Name == "" {
		w.Me.Name = "Sim User"
	}
	if w.Me.Phone == "" {
		w.Me.Phone = "+12025550155"
	}
	if w.Me.Networks == nil {
		w.Me.Networks = ChatNetworks
	}
	for _, n := range w.Me.Networks {
		if !slices.Contains(ChatNetworks, n) {
			return fmt.Errorf("me.networks: %q is not a chat network (%s)", n, strings.Join(ChatNetworks, ", "))
		}
	}
	if w.People == nil {
		w.People = map[string]*Person{}
	}
	for k, p := range w.People {
		if k == MeKey {
			return fmt.Errorf("people: %q is the user's key", k)
		}
		p.Key = k
		if p.Name == "" {
			return fmt.Errorf("people.%s: no name", k)
		}
		if p.Phone != "" && messaging.NormalizePhone(p.Phone) == "" {
			return fmt.Errorf("people.%s: phone %q is not a phone number", k, p.Phone)
		}
		if p.Automated && p.Email != "" && email.ReadsReplies(p.Email) {
			return fmt.Errorf("people.%s: automated, but %q is a person's address; give a no-reply one such as newsletter@…", k, p.Email)
		}
	}
	for i, c := range w.Conversations {
		if err := w.checkConversation(c); err != nil {
			return fmt.Errorf("conversations[%d]: %w", i, err)
		}
	}
	for i, t := range w.Tasks {
		if err := w.checkTask(t); err != nil {
			return fmt.Errorf("tasks[%d]: %w", i, err)
		}
	}
	for i, e := range w.Events {
		if err := w.checkEvent(e); err != nil {
			return fmt.Errorf("events[%d]: %w", i, err)
		}
	}
	for k, p := range w.People {
		for _, alias := range p.Contact {
			if _, ok := w.Me.Gmail[alias]; !ok {
				return fmt.Errorf("people.%s.contact: %q is not one of me.gmail", k, alias)
			}
		}
	}
	for i := range w.LLM {
		if err := w.LLM[i].check(); err != nil {
			return fmt.Errorf("llm[%d]: %w", i, err)
		}
	}
	for _, a := range w.Agents {
		if !slices.Contains(AgentNames, a) {
			return fmt.Errorf("agents: %q is not an agent (%s)", a, strings.Join(AgentNames, ", "))
		}
	}
	return nil
}

func (w *World) checkConversation(c *Conversation) error {
	if (c.With == "") == (c.Group == "") {
		return errors.New("name either with (a person) or group")
	}
	if err := w.checkOn(c.On); err != nil {
		return err
	}
	if c.With != "" {
		p, err := w.Person(c.With)
		if err != nil {
			return err
		}
		if !reaches(p, c.On) {
			return fmt.Errorf("with: %s has no %s, which %s needs", c.With, Reach(c.On), c.On)
		}
	}
	if IsGmail(c.On) && (c.Group != "" || len(c.Members) > 0) {
		return errors.New("email has no groups or members; name the person with with")
	}
	if !IsGmail(c.On) && c.Subject != "" {
		return fmt.Errorf("subject: %s has no subjects", c.On)
	}
	for _, m := range c.Members {
		p, err := w.Person(m)
		if err != nil {
			return fmt.Errorf("members: %w", err)
		}
		if !reaches(p, c.On) {
			return fmt.Errorf("members: %s has no %s, which %s needs", m, Reach(c.On), c.On)
		}
	}
	for j, m := range c.Messages {
		if m.From != MeKey && m.From != c.With && !slices.Contains(c.Members, m.From) {
			return fmt.Errorf("messages[%d]: from %q is not in the conversation", j, m.From)
		}
		if _, err := w.Time(m.At); err != nil {
			return fmt.Errorf("messages[%d]: %w", j, err)
		}
	}
	return nil
}

func (w *World) checkTask(t *Task) error {
	if t.Title == "" {
		return errors.New("no title")
	}
	if err := w.account(&t.Account); err != nil {
		return err
	}
	if t.Due != "" {
		if _, err := time.Parse(time.DateOnly, t.Due); err != nil {
			at, err := w.Time(t.Due)
			if err != nil {
				return fmt.Errorf("due: %w", err)
			}
			t.Due = at.In(w.Location()).Format(time.DateOnly)
		}
	}
	return nil
}

func (w *World) checkEvent(e *Event) error {
	if e.Title == "" {
		return errors.New("no title")
	}
	if err := w.account(&e.Account); err != nil {
		return err
	}
	start, err := w.Time(e.Start)
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if e.End == "" {
		e.End = start.Add(time.Hour).Format(time.RFC3339)
	}
	if end, err := w.Time(e.End); err != nil || !end.After(start) {
		return fmt.Errorf("end %q: want a time after start", e.End)
	}
	for _, k := range e.With {
		p, err := w.Person(k)
		if err != nil {
			return fmt.Errorf("with: %w", err)
		}
		if p.Email == "" {
			return fmt.Errorf("with: %s has no email address", k)
		}
	}
	return nil
}

// account checks a Google account alias, defaulting an empty one to the
// user's only account.
func (w *World) account(alias *string) error {
	if *alias == "" {
		if len(w.Me.Gmail) != 1 {
			return errors.New("name the account (one of me.gmail)")
		}
		*alias = w.gmailAliases()[0]
	}
	if _, ok := w.Me.Gmail[*alias]; !ok {
		return fmt.Errorf("account: %q is not one of me.gmail", *alias)
	}
	return nil
}

// checkTarget checks a fault's target: a network, or a Google account of
// one of GoogleSources (gtasks:<alias>, …).
func (w *World) checkTarget(t string) error {
	source, alias, ok := strings.Cut(t, ":")
	if !ok || !slices.Contains(GoogleSources, source) {
		return w.checkOn(t)
	}
	if _, ok := w.Me.Gmail[alias]; !ok {
		return fmt.Errorf("target: %q is not one of me.gmail", alias)
	}
	return nil
}

// checkOn checks a network or Gmail account name.
func (w *World) checkOn(on string) error {
	if IsGmail(on) {
		alias := strings.TrimPrefix(on, Gmail+":")
		if _, ok := w.Me.Gmail[alias]; !ok {
			return fmt.Errorf("on: %q is not one of me.gmail", on)
		}
		return nil
	}
	if !slices.Contains(w.Me.Networks, on) {
		return fmt.Errorf("on: %q is not one of the user's networks (%s) or a Gmail account (gmail:<alias>)", on, strings.Join(w.Me.Networks, ", "))
	}
	return nil
}

// gmailAliases are the aliases of the user's Gmail accounts, sorted.
func (w *World) gmailAliases() []string { return slices.Sorted(maps.Keys(w.Me.Gmail)) }

// Reach is what a person needs for on (a network or gmail:<alias>) to
// reach them: "phone" on the networks whose IDs are phone numbers
// (WhatsApp, iMessage), "email" on Gmail, nothing on the others, whose IDs
// are their own.
func Reach(on string) string {
	switch {
	case IsGmail(on):
		return "email"
	case on == "whatsapp" || on == "imessage":
		return "phone"
	}
	return ""
}

// Reachable gives p what on needs to reach them (see Reach) when p has
// none, derived from their key and name: a phone number, or an email
// address. An automated sender's address is a no-reply one, as Middlebird
// tells automated senders by their address. Tests use it to keep worlds
// short; a world file names what it needs.
func (w *World) Reachable(p *Person, on string) error {
	switch Reach(on) {
	case "email":
		if p.Email == "" {
			p.Email = slug(p.Name) + "@example.com"
			if p.Automated {
				p.Email = "newsletter@" + slug(p.Name) + ".example"
			}
		}
	case "phone":
		if p.Phone == "" {
			// UK drama mobile numbers. Probe occupied slots so distinct people
			// cannot acquire the same phone number and merge in the index.
			used := map[string]bool{messaging.NormalizePhone(w.Me.Phone): true}
			for _, person := range w.People {
				used[messaging.NormalizePhone(person.Phone)] = true
			}
			start := int(number(p.Key) % 1000)
			for i := 0; i < 1000; i++ {
				phone := fmt.Sprintf("+447700900%03d", (start+i)%1000)
				if !used[phone] {
					p.Phone = phone
					return nil
				}
			}
			return fmt.Errorf("simulated phone numbers exhausted for %s", p.Key)
		}
	}
	return nil
}

// reaches reports whether p has what on needs (see Reach). WhatsApp
// reaches a person without a phone number too, by an @lid ID; iMessage
// reaches an email address too.
func reaches(p *Person, on string) bool {
	switch {
	case IsGmail(on):
		return p.Email != ""
	case on == "imessage":
		return p.Phone != "" || p.Email != ""
	}
	return true
}

// IsGmail reports whether on names a Gmail account (gmail:<alias>).
func IsGmail(on string) bool { return strings.HasPrefix(on, Gmail+":") }

// Person returns the person with key k.
func (w *World) Person(k string) (*Person, error) {
	if p, ok := w.People[k]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("no person %q in the world", k)
}

// Location is the user's time zone.
func (w *World) Location() *time.Location {
	loc, _ := time.LoadLocation(w.Timezone)
	return loc
}

// Time reads a message time: RFC 3339, or a duration relative to the
// start (-2h, -3d, +10m); empty is the start.
func (w *World) Time(s string) (time.Time, error) {
	return relTime(w.Now, s)
}

func relTime(now time.Time, s string) (time.Time, error) {
	if s == "" {
		return now, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(days, "%d", &n); err == nil {
			return now.AddDate(0, 0, n), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("time %q: want RFC 3339 or a relative time such as -2h or -3d", s)
	}
	return now.Add(d), nil
}
