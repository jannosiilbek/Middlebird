package sim

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/jannosiilbek/Middlebird/connectors/gcal"
	"github.com/jannosiilbek/Middlebird/connectors/gcontacts"
	"github.com/jannosiilbek/Middlebird/connectors/gmail"
	"github.com/jannosiilbek/Middlebird/connectors/gtasks"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

// GoogleSources are the Google connectors, each with an account per alias
// of me.gmail (one Google login serves them all).
var GoogleSources = []string{Gmail, "gtasks", "gcal", "gcontacts"}

// googleAccount is one Google account of the user, as each Google
// connector's fake API serves it.
type googleAccount struct {
	mail     *gmail.Fake
	tasks    *gtasks.Fake
	cal      *gcal.Fake
	contacts *gcontacts.Fake
}

// labelEffects are the conversation changes Gmail label changes make.
var labelEffects = []struct {
	label string
	add   bool
	kind  string
}{
	{"UNREAD", false, EffectRead}, {"UNREAD", true, EffectUnread},
	{"INBOX", false, EffectArchive}, {"INBOX", true, EffectUnarchive},
}

// seedGoogle logs every Google account in and fills its fakes from the
// world: mail, tasks, events and contacts.
func (s *Sim) seedGoogle() error {
	if err := s.seedSecrets(); err != nil {
		return err
	}
	for _, alias := range s.World.gmailAliases() {
		s.google[alias] = s.newGoogleAccount(alias, s.World.Me.Gmail[alias])
	}
	s.seedMail()
	for _, t := range s.World.Tasks {
		s.google[t.Account].tasks.AddTask(gtasks.Task{List: t.List, Title: t.Title, Notes: t.Notes, Due: t.Due, Done: t.Done})
	}
	for _, e := range s.World.Events {
		start, _ := s.World.Time(e.Start)
		end, _ := s.World.Time(e.End)
		ev := gcal.Event{Title: e.Title, Start: start, End: end, Location: e.Location, Description: e.Description}
		for _, k := range e.With {
			ev.Attendees = append(ev.Attendees, s.World.People[k].Email)
		}
		s.google[e.Account].cal.AddEvent(ev)
	}
	for _, k := range slices.Sorted(maps.Keys(s.World.People)) {
		p := s.World.People[k]
		for _, alias := range p.Contact {
			s.google[alias].contacts.AddContact(gcontacts.Contact{Name: p.Name, Phone: p.Phone, Email: p.Email, Org: p.Org})
		}
	}
	return nil
}

// newGoogleAccount returns the fakes of account alias, which fail as the
// simulation's faults say and record Middlebird's writes as effects, all
// through the same hooks (googlefake.Hooks).
func (s *Sim) newGoogleAccount(alias, addr string) *googleAccount {
	a := &googleAccount{mail: gmail.NewFake(addr), tasks: gtasks.NewFake(addr), cal: gcal.NewFake(addr), contacts: gcontacts.NewFake(addr)}
	for source, h := range map[string]*googlefake.Hooks{Gmail: &a.mail.Hooks, "gtasks": &a.tasks.Hooks, "gcal": &a.cal.Hooks, "gcontacts": &a.contacts.Hooks} {
		on := source + ":" + alias
		h.Fault = func(method string) error { return s.fault(on, googlefake.Op(source, method)) }
		h.OnWrite = func(w googlefake.Write) {
			for _, e := range effectsOf(on, w) {
				s.record(e)
			}
		}
	}
	return a
}

// effectsOf are the effects of write w on account on: a task or event
// written, a mail sent, a thread's conversation changes.
func effectsOf(on string, w googlefake.Write) []Effect {
	switch w.Kind {
	case googlefake.WriteSend:
		conv := on + "/" + w.Thread
		return []Effect{{On: on, Kind: EffectSend, ConversationID: conv, MessageID: conv + "/" + w.ID, To: w.To, Subject: w.Subject, Text: w.Text}}
	case googlefake.WriteLabel:
		var out []Effect
		for _, le := range labelEffects {
			if slices.Contains(map[bool][]string{true: w.Add, false: w.Remove}[le.add], le.label) {
				out = append(out, Effect{On: on, Kind: le.kind, ConversationID: on + "/" + w.Thread})
			}
		}
		return out
	}
	return []Effect{{On: on, Kind: w.Kind, Item: w.ID, Text: w.Title}}
}

// seedSecrets logs every Google account in, in memory: an OAuth client and
// tokens that never reach Google, because the accounts' APIs are fakes.
func (s *Sim) seedSecrets() error {
	if err := s.Secrets.Set(google.SecretClient, `{"client_id":"sim","client_secret":"sim"}`); err != nil {
		return err
	}
	var as []google.Account
	for _, alias := range s.World.gmailAliases() {
		addr := s.World.Me.Gmail[alias]
		as = append(as, google.Account{Alias: alias, Email: addr, LoginAt: s.World.Now, Scopes: google.LoginScopes})
		// A made-up token: the fake APIs never check it.
		tok, _ := json.Marshal(&oauth2.Token{AccessToken: "sim", RefreshToken: "sim", TokenType: "Bearer", Expiry: s.World.Now.AddDate(10, 0, 0)}) // #nosec G117
		if err := s.Secrets.Set(google.SecretTokenPfx+alias, string(tok)); err != nil {
			return err
		}
	}
	return google.SaveAccounts(s.Secrets, as)
}

// seedMail puts the world's email history in the fake mailboxes.
func (s *Sim) seedMail() {
	w := s.World
	for _, c := range w.Conversations {
		if !IsGmail(c.On) {
			continue
		}
		thread := threadOf(c)
		for i, m := range c.Messages {
			at, _ := w.Time(m.At)
			id := m.ID
			if id == "" {
				id = fmt.Sprintf("%s-%d", thread, i+1)
			}
			s.addMail(c, thread, id, m.From, m.Text, at, m.Read)
		}
	}
}

// threadOf is the Gmail thread ID of email conversation c.
func threadOf(c *Conversation) string {
	return fmt.Sprintf("t%x", number(c.On+" "+c.With+" "+c.Subject))
}

// addMail puts a message of email conversation c in its mailbox and
// returns its ID.
func (s *Sim) addMail(c *Conversation, thread, id, from, text string, at time.Time, read bool) string {
	w := s.World
	alias := strings.TrimPrefix(c.On, Gmail+":")
	me := w.Me.Name + " <" + w.Me.Gmail[alias] + ">"
	p := w.People[c.With]
	them := p.Name + " <" + p.Email + ">"
	m := gmail.Mail{ID: id, ThreadID: thread, From: them, To: me, Subject: c.Subject, Body: text, Date: at.UTC()}
	if from == MeKey {
		m.From, m.To, m.Labels = me, them, []string{"SENT"}
	} else {
		m.Labels = []string{}
		if !c.Archived {
			m.Labels = append(m.Labels, "INBOX")
		}
		if !read {
			m.Labels = append(m.Labels, "UNREAD")
		}
	}
	return s.google[alias].mail.AddMail(m)
}
