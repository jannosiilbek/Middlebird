package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	agentsconn "github.com/jannosiilbek/Middlebird/connectors/agents"
	"github.com/jannosiilbek/Middlebird/connectors/gcal"
	"github.com/jannosiilbek/Middlebird/connectors/gcontacts"
	"github.com/jannosiilbek/Middlebird/connectors/gmail"
	"github.com/jannosiilbek/Middlebird/connectors/gtasks"
	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// Sim is one simulation: the world, the ports Middlebird's connectors are
// wired to (Wire), and what Middlebird did to the outside world (Effects).
type Sim struct {
	World   *World
	Clock   *clock.Manual
	Secrets *secrets.Memory
	Model   *Model

	// settling serializes Settle: one moves the clock at a time.
	settling sync.Mutex

	mu      sync.Mutex
	chats   map[string]*Chat
	google  map[string]*googleAccount // by alias
	effects []Effect
	faults  []*Fault

	progress func(context.Context) (string, bool)
}

// New returns the simulation of world w. Its clock starts at w.Now and
// becomes the process clock (clock.Use) before the world is seeded, so
// everything Middlebird and the fakes stamp is simulated time.
func New(w *World) (*Sim, error) {
	s := &Sim{World: w, Clock: clock.NewManual(w.Now), Secrets: secrets.NewMemory(), chats: map[string]*Chat{}, google: map[string]*googleAccount{}}
	clock.Use(s.Clock)
	s.Model = NewModel(w, s.Clock)
	if err := s.Model.Add(w.LLM...); err != nil {
		return nil, err
	}
	if err := s.seedGoogle(); err != nil {
		return nil, err
	}
	return s, nil
}

// Wire plugs a connector into the simulation (see connectors.Wire): chat
// networks are replaced by Chat, the Google connectors get fake accounts
// (see googleAccount), the inbox the
// hash embedder and the agents the scripted model. Middlebird's own connectors
// run as they are. Any other connector reaches the outside world, so the
// simulation refuses to run it: Wire panics, at startup.
func (s *Sim) Wire(c connector.Connector) connector.Connector {
	id := c.Manifest().ID
	switch c := c.(type) {
	case messaging.ChatConnector:
		ch := NewChat(s, c)
		s.mu.Lock()
		s.chats[id] = ch
		s.mu.Unlock()
		return ch
	case *gmail.Connector:
		return c.UseFakes(func(alias string) *gmail.Fake { return s.google[alias].mail })
	case *gtasks.Connector:
		return c.UseFakes(func(alias string) *gtasks.Fake { return s.google[alias].tasks })
	case *gcal.Connector:
		return c.UseFakes(func(alias string) *gcal.Fake { return s.google[alias].cal })
	case *gcontacts.Connector:
		return c.UseFakes(func(alias string) *gcontacts.Fake { return s.google[alias].contacts })
	case *inbox.Connector:
		return c.UseEmbedder(func(messaging.SpaceConfig) messaging.Embedder { return messaging.HashEmbedder{} })
	case *agentsconn.Connector:
		return c.UseModel(agents.Simulated(s.Model))
	}
	if slices.Contains(Internal, id) {
		return c
	}
	if slices.Contains(Unsimulated, id) {
		return Off(c.Manifest())
	}
	panic(fmt.Sprintf("sim: connector %q reaches the outside world and has no simulation", id))
}

// Internal are the connectors that only work on Middlebird's own data, which
// run in the simulation as they are.
var Internal = []string{"echo", "email", "todo", "calendar", "contacts", "attention"}

// Unsimulated are the connectors the simulation has no fake for: Apple's
// apps, which Middlebird reaches through macOS. It runs them switched off (see
// Off).
var Unsimulated = []string{"reminders", "applecal", "applecontacts", "slack"}

// Effect is something Middlebird did on a network: a message sent, a
// conversation marked read or unread, archived or moved out of it; or on
// a Google account: a task or event created, updated, completed or
// deleted (Item is its ID there, Text its title).
type Effect struct {
	Seq            int       `json:"seq"`
	At             time.Time `json:"at"`
	On             string    `json:"on"`
	Kind           string    `json:"kind"`
	ConversationID string    `json:"conversation_id,omitempty"`
	MessageID      string    `json:"message_id,omitempty"`
	ReplyTo        string    `json:"reply_to,omitempty"`
	To             string    `json:"to,omitempty"`
	Subject        string    `json:"subject,omitempty"`
	Text           string    `json:"text,omitempty"`
	Attachment     string    `json:"attachment,omitempty"`
	Item           string    `json:"item,omitempty"`
}

// The kinds of Effect.
const (
	EffectSend      = "send"
	EffectRead      = "read"
	EffectUnread    = "unread"
	EffectArchive   = "archive"
	EffectUnarchive = "unarchive"
	EffectCreate    = "create"
	EffectUpdate    = "update"
	EffectComplete  = "complete"
	EffectDelete    = "delete"
)

func (s *Sim) record(e Effect) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.Seq, e.At = len(s.effects)+1, s.Clock.Now().UTC()
	s.effects = append(s.effects, e)
}

// Effects lists what Middlebird did on the networks, oldest first.
func (s *Sim) Effects() []Effect {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.effects)
}

// Inbound is a message that arrives from someone (POST /sim/v1/inbound).
type Inbound struct {
	// On is the network (whatsapp, …) or Gmail account (gmail:work).
	On string `json:"on"`
	// From is the sender's key in the world.
	From string `json:"from"`
	// Group is the chat group it arrives in; empty for a direct message.
	Group string `json:"group,omitempty"`
	// Subject is an email's subject; a reply to an email conversation of
	// the world keeps its thread.
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text"`
	// ID is the network's message ID; default a fresh one.
	ID string `json:"id,omitempty"`
}

// Arrived is where an inbound message went.
type Arrived struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
}

// Receive delivers an inbound message to its network. A chat message is
// indexed at once; an email lands in the fake mailbox, which Gmail's
// connector syncs on its next poll (see Settle).
func (s *Sim) Receive(ctx context.Context, in Inbound) (Arrived, error) {
	if _, err := s.World.Person(in.From); err != nil {
		return Arrived{}, err
	}
	if err := s.World.checkOn(in.On); err != nil {
		return Arrived{}, err
	}
	if IsGmail(in.On) {
		c := s.World.conversationWith(in.On, in.From, in.Subject)
		thread := threadOf(c)
		conv := c.On + "/" + thread
		id := s.addMail(c, thread, in.ID, in.From, in.Text, s.Clock.Now(), false)
		return Arrived{ConversationID: conv, MessageID: conv + "/" + id}, nil
	}
	s.mu.Lock()
	ch := s.chats[in.On]
	s.mu.Unlock()
	if ch == nil {
		return Arrived{}, fmt.Errorf("%s is not simulated", in.On)
	}
	conv, msg, err := ch.Receive(ctx, in.From, in.Group, in.Text, in.ID)
	return Arrived{ConversationID: conv, MessageID: msg}, err
}

// conversationWith is the world's email conversation with from on the
// account on about subject, or a new one.
func (w *World) conversationWith(on, from, subject string) *Conversation {
	for _, c := range w.Conversations {
		if c.On == on && c.With == from && (subject == "" || strings.EqualFold(strings.TrimPrefix(strings.TrimPrefix(subject, "Re: "), "RE: "), c.Subject)) {
			return c
		}
	}
	return &Conversation{On: on, With: from, Subject: subject}
}

// Fault makes a network's calls fail (POST /sim/v1/faults): the next Count
// calls of Op on Target, or every one while Count is 0.
//
// Target is a chat network or a Google account: gmail:<alias>,
// gtasks:<alias>, gcal:<alias>, gcontacts:<alias>. Op is send or update,
// or for a Google account also sync (the calls that read); empty is every
// call. Kind is how a Google account fails (googlefake.Kinds: unreachable,
// unavailable, rate_limited, auth_revoked, scope_missing, not_found), so
// Middlebird handles it as it handles Google's own errors; a chat network is
// only ever unreachable.
type Fault struct {
	Target string `json:"target"`
	Op     string `json:"op,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Count  int    `json:"count,omitempty"`
	// Message is the error's text; default "<target> is unreachable".
	Message string `json:"message,omitempty"`
}

// chatOps are the calls of a chat network that fail: its history is the
// world's, so it does not fail to sync.
var chatOps = []string{"send", "update"}

// AddFault adds f.
func (s *Sim) AddFault(f Fault) error {
	if err := s.World.checkTarget(f.Target); err != nil {
		return err
	}
	ops, kinds := chatOps, []string{googlefake.Unreachable}
	if source, _, ok := strings.Cut(f.Target, ":"); ok && slices.Contains(GoogleSources, source) {
		ops, kinds = googlefake.OpsOf(source), googlefake.Kinds
	}
	if f.Op != "" && !slices.Contains(ops, f.Op) {
		return fmt.Errorf("%s: op %q is not one of %s", f.Target, f.Op, strings.Join(ops, ", "))
	}
	if f.Kind != "" && !slices.Contains(kinds, f.Kind) {
		return fmt.Errorf("%s: kind %q is not one of %s", f.Target, f.Kind, strings.Join(kinds, ", "))
	}
	if f.Count < 0 {
		return fmt.Errorf("%s: count %d: want 0 (every call) or more", f.Target, f.Count)
	}
	if f.Message == "" {
		f.Message = f.Target + " is unreachable"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &f)
	return nil
}

// ClearFaults removes the faults of target, or every fault when target is
// empty.
func (s *Sim) ClearFaults(target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = slices.DeleteFunc(s.faults, func(f *Fault) bool { return target == "" || f.Target == target })
}

// Faults lists the faults in force.
func (s *Sim) Faults() []Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Fault, len(s.faults))
	for i, f := range s.faults {
		out[i] = *f
	}
	return out
}

// fault is the error a call of op on target fails with, if any: for a
// Google account the error Google's client returns (googlefake.Error).
func (s *Sim) fault(target, op string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if f.Target != target || (f.Op != "" && f.Op != op) {
			continue
		}
		if f.Count > 0 {
			if f.Count--; f.Count == 0 {
				s.faults = slices.Delete(s.faults, i, i+1)
			}
		}
		if slices.Contains(ChatNetworks, target) {
			return errors.New(f.Message)
		}
		return googlefake.Error(f.Kind, f.Message)
	}
	return nil
}
