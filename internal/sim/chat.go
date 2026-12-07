package sim

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Chat is a simulated chat network: a connector under the live one's ID
// and manifest that plugs into the inbox as the live one does
// (messaging.OpenConnector), with what the live one can do: it sends,
// marks read and unread, archives and fetches media exactly when the live
// connector's configs say the network can (copied by NewChat). The
// history comes from the world; Receive adds what arrives later. What
// Middlebird does on the network is recorded as Effects.
type Chat struct {
	connector.SourceOnly
	messaging.Core[chatRun, struct{}]

	sim      *Sim
	manifest connector.Manifest
	network  string
	loggedIn bool
	net      *messaging.NetworkConfig
	write    *messaging.WriteConfig

	mu    sync.Mutex
	lock  *flock.Lock
	store *messaging.Store
	seq   int
}

type chatRun struct{ started, loggedIn bool }

// Conn implements messaging.RunStatus.
func (r chatRun) Conn() messaging.ConnState {
	switch {
	case !r.started:
		return messaging.ConnError("not started")
	case !r.loggedIn:
		return messaging.ConnNeedsUser("The simulated user is not on this network (the world's me.networks).", "not logged in")
	}
	return messaging.ConnConnected
}

// NewChat returns the simulated network of the live connector live.
func NewChat(s *Sim, live messaging.ChatConnector) *Chat {
	m := live.Manifest()
	ln, lw := live.ChatConfig()
	c := &Chat{sim: s, manifest: m, network: m.ID}
	c.loggedIn = slices.Contains(s.World.Me.Networks, c.network)
	c.net = &messaging.NetworkConfig{Network: ln.Network, Title: ln.Title, Status: c.status, Pace: ln.Pace}
	if ln.Backfill != nil {
		// The world's history is indexed whole at start, so there is never
		// anything older to fetch.
		c.net.Backfill = func(context.Context, string) (int, error) { return 0, nil }
	}
	if ln.Download != nil {
		c.net.Download = c.download
	}
	c.write = &messaging.WriteConfig{MaxAttachmentBytes: lw.MaxAttachmentBytes, Send: c.send, NoMarkUnread: lw.NoMarkUnread}
	if lw.SelfConversationID != nil {
		c.write.SelfConversationID = func() string { return s.World.handle(c.network, MeKey) }
	}
	if lw.MarkRead != nil {
		c.write.MarkRead = c.markRead
	}
	if lw.Archive != nil {
		c.write.Archive = c.archive
	}
	return c
}

// ChatConfig implements messaging.ChatConnector.
func (c *Chat) ChatConfig() (*messaging.NetworkConfig, *messaging.WriteConfig) { return c.net, c.write }

// Manifest implements connector.Connector: the live connector's.
func (c *Chat) Manifest() connector.Manifest { return c.manifest }

var errLocked = errors.New("the simulated network is in use by another middlebird process")

// Start implements connector.Connector: it opens the network's index and
// indexes the world's history on the network, once.
func (c *Chat) Start(ctx context.Context, env connector.Env) error {
	lock, s, err := messaging.OpenConnector(ctx, env.DataDir, c.net, c.write, errLocked)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.lock, c.store = lock, s
	c.mu.Unlock()
	if c.loggedIn {
		if err := c.seed(ctx); err != nil {
			messaging.Release(c.net, c.write, lock, s)
			return fmt.Errorf("index the world's %s history: %w", c.network, err)
		}
	}
	c.net.StartHistory(env.Logger)
	c.SetStatus(func(r *chatRun) { r.started, r.loggedIn = true, c.loggedIn })
	return nil
}

// Stop implements connector.Connector.
func (c *Chat) Stop(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	messaging.Release(c.net, c.write, c.lock, c.store)
	c.lock, c.store = nil, nil
	c.SetStatus(func(r *chatRun) { r.started = false })
	return nil
}

const metaSeeded = "sim.seeded"

// seed indexes the world's conversations on this network.
func (c *Chat) seed(ctx context.Context) error {
	if v, _ := c.store.Meta(ctx, metaSeeded); v != "" {
		return nil
	}
	w := c.sim.World
	return c.store.Batch(ctx, func(b *messaging.Batch) error {
		if err := b.SetPersonName(ctx, w.handle(c.network, MeKey), w.Me.Name, messaging.RankContact); err != nil {
			return err
		}
		for _, conv := range w.Conversations {
			if conv.On != c.network {
				continue
			}
			id, err := c.ensure(ctx, b, conv)
			if err != nil {
				return err
			}
			unread := 0
			for i, m := range conv.Messages {
				at, _ := w.Time(m.At)
				native := m.ID
				if native == "" {
					native = fmt.Sprintf("h%d", i+1)
				}
				if err := c.put(ctx, b, conv, id, native, m.From, m.Text, at); err != nil {
					return err
				}
				switch {
				case m.From == MeKey:
					unread = 0
				case !m.Read:
					unread++
				}
			}
			if err := b.SetUnread(ctx, id, unread); err != nil {
				return err
			}
			if err := b.SetArchived(ctx, id, conv.Archived); err != nil {
				return err
			}
		}
		return b.SetMeta(ctx, metaSeeded, clock.Now().UTC().Format(time.RFC3339))
	})
}

// ensure creates a conversation with its name and members.
func (c *Chat) ensure(ctx context.Context, b *messaging.Batch, conv *Conversation) (string, error) {
	w := c.sim.World
	id := w.ConversationID(c.network, conv)
	if conv.Group == "" {
		p := w.People[conv.With]
		h := w.handle(c.network, conv.With)
		if err := b.SetPersonName(ctx, h, p.Name, messaging.RankContact); err != nil {
			return "", err
		}
		if err := b.EnsureConversation(ctx, messaging.Conversation{ID: id, Type: messaging.Direct, Name: p.Name}, messaging.RankContact); err != nil {
			return "", err
		}
		if id == h {
			return id, nil
		}
		// A direct conversation whose ID is not the partner's handle
		// (LinkedIn's threads) names them as a participant, as the live
		// connector does.
		return id, b.SetParticipants(ctx, id, []messaging.Participant{{PersonID: w.handle(c.network, MeKey), Name: w.Me.Name}, {PersonID: h, Name: p.Name}})
	}
	if err := b.EnsureConversation(ctx, messaging.Conversation{ID: id, Type: messaging.Group, Name: conv.Group}, messaging.RankChat); err != nil {
		return "", err
	}
	ps := []messaging.Participant{{PersonID: w.handle(c.network, MeKey), Name: w.Me.Name}}
	for _, k := range conv.Members {
		h := w.handle(c.network, k)
		if err := b.SetPersonName(ctx, h, w.People[k].Name, messaging.RankContact); err != nil {
			return "", err
		}
		ps = append(ps, messaging.Participant{PersonID: h, Name: w.People[k].Name})
	}
	return id, b.SetParticipants(ctx, id, ps)
}

func (c *Chat) put(ctx context.Context, b *messaging.Batch, conv *Conversation, id, native, from, text string, at time.Time) error {
	typ := messaging.Direct
	if conv.Group != "" {
		typ = messaging.Group
	}
	w := c.sim.World
	m := messaging.Message{ID: messaging.MessageID(id, native), ConversationID: id, SenderID: w.handle(c.network, from), FromMe: from == MeKey,
		Timestamp: at.UTC(), Kind: messaging.KindText, Text: text}
	if from == MeKey {
		m.SenderName = w.Me.Name
	} else {
		m.SenderName = w.People[from].Name
	}
	_, err := b.PutMessage(ctx, m, typ)
	return err
}

// Receive indexes a message that arrives now from person from (in group
// when set, which is created with them in it if new), as the live
// connector indexes live traffic, and returns its conversation and
// message IDs.
func (c *Chat) Receive(ctx context.Context, from, group, text, native string) (string, string, error) {
	c.mu.Lock()
	s := c.store
	c.seq++
	if native == "" {
		native = fmt.Sprintf("in%d", c.seq)
	}
	c.mu.Unlock()
	if s == nil || !c.loggedIn {
		return "", "", fmt.Errorf("%s is not running in the simulation", c.network)
	}
	conv := c.sim.World.conversation(c.network, from, group)
	var id string
	err := s.Batch(ctx, func(b *messaging.Batch) error {
		var err error
		if id, err = c.ensure(ctx, b, conv); err != nil {
			return err
		}
		if err := c.put(ctx, b, conv, id, native, from, text, clock.Now()); err != nil {
			return err
		}
		return b.Arrived(ctx, id, from == MeKey)
	})
	return id, messaging.MessageID(id, native), err
}

// status implements NetworkConfig.Status.
func (c *Chat) status(context.Context) messaging.AccountStatus {
	st, _ := c.Snapshot()
	cs := st.Conn()
	out := messaging.AccountStatus{State: cs.State, Detail: cs.Detail, Sync: "Simulated: the world's history is indexed whole.", SyncComplete: true}
	if c.loggedIn {
		out.Name, out.Handle = c.sim.World.Me.Name, c.sim.World.handle(c.network, MeKey)
	}
	return out
}

func (c *Chat) send(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	if err := c.sim.fault(c.network, "send"); err != nil {
		return messaging.Message{}, err
	}
	c.mu.Lock()
	c.seq++
	native := fmt.Sprintf("s%d", c.seq)
	c.mu.Unlock()
	if req.IdempotencyKey != "" {
		sum := messaging.IdempotencyDigest(req.IdempotencyKey)
		native = "s" + hex.EncodeToString(sum[:8])
	}
	text := req.Text
	e := Effect{On: c.network, Kind: EffectSend, ConversationID: req.Conversation.ID, Text: text}
	if req.ReplyTo != nil {
		e.ReplyTo = req.ReplyTo.ID
	}
	if req.Attachment != nil {
		e.Attachment = req.Attachment.FileName
		if text == "" {
			text = req.Attachment.Caption
		}
	}
	m := messaging.Message{ID: messaging.MessageID(req.Conversation.ID, native), ConversationID: req.Conversation.ID,
		SenderID: c.sim.World.handle(c.network, MeKey), SenderName: c.sim.World.Me.Name, FromMe: true, Timestamp: clock.Now().UTC(),
		Kind: messaging.KindText, Text: text}
	if req.ReplyTo != nil {
		m.ReplyToID = req.ReplyTo.ID
	}
	e.MessageID = m.ID
	c.sim.record(e)
	return m, nil
}

func (c *Chat) markRead(_ context.Context, conv messaging.Conversation, read bool, _ messaging.Message) error {
	if err := c.sim.fault(c.network, "update"); err != nil {
		return err
	}
	c.sim.record(Effect{On: c.network, Kind: map[bool]string{true: EffectRead, false: EffectUnread}[read], ConversationID: conv.ID})
	return nil
}

func (c *Chat) archive(_ context.Context, conv messaging.Conversation, archived bool, _ messaging.Message) error {
	if err := c.sim.fault(c.network, "update"); err != nil {
		return err
	}
	c.sim.record(Effect{On: c.network, Kind: map[bool]string{true: EffectArchive, false: EffectUnarchive}[archived], ConversationID: conv.ID})
	return nil
}

// download is every attachment's content: a line naming the message.
func (c *Chat) download(_ context.Context, m messaging.Message) ([]byte, error) {
	return []byte("simulated attachment of " + m.ID + "\n"), nil
}

// conversation is the world's conversation on network with person from
// (or the group), or a new one.
func (w *World) conversation(network, from, group string) *Conversation {
	for _, c := range w.Conversations {
		if c.On != network {
			continue
		}
		if (group != "" && c.Group == group) || (group == "" && c.Group == "" && c.With == from) {
			return c
		}
	}
	c := &Conversation{On: network, With: from}
	if group != "" {
		c = &Conversation{On: network, Group: group, Members: []string{from}}
	}
	return c
}
