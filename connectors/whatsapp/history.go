package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

// Older history. WhatsApp keeps a chat's history on the phone, and the
// initial history sync carries only what the phone chooses to send. For
// more, Middlebird asks the phone for the messages before the oldest indexed one
// of a chat (an on-demand history sync request); the phone answers with an
// ON_DEMAND history-sync chunk, which handleEvent indexes like any other.
// The phone has to be online to answer.

const (
	// historyBatch is how many older messages one request asks for; 50 is
	// what whatsmeow recommends.
	historyBatch = 50
	// historyTimeout bounds the wait for the phone's answer.
	historyTimeout = 90 * time.Second
	// metaHistoryDone (+ conversation ID) marks a chat whose history the
	// phone has no more of.
	metaHistoryDone = "whatsapp.history_complete:"
)

// backfill asks the phone for the batch of messages before the oldest
// indexed message of convID and reports how many older messages arrived
// (0 once the phone has no more). One request runs at a time, so the next
// ON_DEMAND chunk is its answer.
func (c *Connector) backfill(ctx context.Context, convID string) (int, error) {
	c.bfMu.Lock()
	defer c.bfMu.Unlock()
	if done, err := c.msgs.Meta(ctx, metaHistoryDone+convID); err != nil || done != "" {
		return 0, err
	}
	cl := c.client
	if st, _ := c.Snapshot(); cl == nil || !st.connected {
		return 0, messaging.ErrHistoryNotConnected(c.net.Title)
	}
	oldest, err := c.msgs.OldestMessage(ctx, convID)
	if errors.Is(err, messaging.ErrNotFound) {
		return 0, c.historyDone(ctx, convID) // nothing to ask before
	}
	if err != nil {
		return 0, err
	}
	chat, err := jidOf(convID)
	if err != nil {
		return 0, err
	}
	ans := answerNone
	for _, jid := range c.historyChats(ctx, chat) {
		if ans, err = c.askPhone(ctx, cl, jid, oldest); err != nil {
			return 0, err
		}
		if ans != answerNone {
			break
		}
	}
	if ans == answerNone {
		return 0, fmt.Errorf("the phone did not send older messages within %s; it has to be online with WhatsApp allowed to run in the background", historyTimeout)
	}
	older, _, err := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: convID, Before: oldest.Timestamp, Limit: historyBatch * 2})
	if err != nil {
		return 0, err
	}
	switch {
	case len(older) > 0:
		return len(older), nil
	case ans == answerNamed:
		return 0, c.historyDone(ctx, convID)
	default:
		return 0, nil // an empty answer names no chat: never mark complete on it
	}
}

// historyChats is the JIDs to ask the phone about a chat by, in order. Middlebird
// files a direct chat under the phone number (canonical), but the phone keys
// a chat migrated to WhatsApp's privacy addresses by its LID and does not
// answer for the number. Which one a chat uses is not known, so the LID goes
// first where there is one: chats keep migrating to it.
func (c *Connector) historyChats(ctx context.Context, chat types.JID) []types.JID {
	if chat.Server == types.DefaultUserServer {
		if lid, err := c.client.Store.LIDs.GetLIDForPN(ctx, chat); err == nil && !lid.IsEmpty() {
			return []types.JID{lid.ToNonAD(), chat}
		}
	}
	return []types.JID{chat}
}

// answer is how the phone answered a history request.
type answer int

const (
	answerNone  answer = iota // no answer in time
	answerEmpty               // an answer naming no chat: nothing older, or a late answer to another request
	answerNamed               // an answer for the requested chat
)

// askPhone asks the phone for the messages before oldest in chat and waits
// for its answer to be indexed.
func (c *Connector) askPhone(ctx context.Context, cl *whatsmeow.Client, chat types.JID, oldest messaging.Message) (answer, error) {
	answered := c.awaitOnDemand(chat)
	defer c.stopAwaiting()
	req := cl.BuildHistorySyncRequest(&types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: oldest.FromMe},
		ID:            messaging.NativeID(oldest.ID),
		Timestamp:     oldest.Timestamp,
	}, historyBatch)
	if _, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (whatsmeow.SendResponse, error) { return cl.SendPeerMessage(ctx, req) }); err != nil {
		return answerNone, fmt.Errorf("asking the phone for older messages failed: %w", err)
	}
	select {
	case a := <-answered:
		return a, nil
	case <-time.After(historyTimeout):
		return answerNone, nil
	case <-ctx.Done():
		return answerNone, ctx.Err()
	}
}

// awaitOnDemand registers the request for chat; the ON_DEMAND chunk that
// answers it sends on the returned channel.
func (c *Connector) awaitOnDemand(chat types.JID) <-chan answer {
	c.odMu.Lock()
	defer c.odMu.Unlock()
	c.onDemand = &onDemandRequest{chat: chat.ToNonAD().String(), answered: make(chan answer, 1)}
	return c.onDemand.answered
}

// stopAwaiting drops the waiting request, answered or not.
func (c *Connector) stopAwaiting() {
	c.odMu.Lock()
	defer c.odMu.Unlock()
	c.onDemand = nil
}

// onDemandAnswered hands an indexed ON_DEMAND chunk to the waiting request.
// A chunk for another chat is a late answer to an earlier request and is
// not this request's answer, so it does not wake it.
func (c *Connector) onDemandAnswered(data *waHistorySync.HistorySync) {
	c.odMu.Lock()
	defer c.odMu.Unlock()
	req := c.onDemand
	if req == nil {
		return
	}
	a := answerEmpty
	for _, conv := range data.GetConversations() {
		if conv.GetID() == req.chat {
			a = answerNamed
			break
		}
	}
	if a == answerEmpty && len(data.GetConversations()) > 0 {
		return
	}
	req.answered <- a
	c.onDemand = nil
}

func (c *Connector) historyDone(ctx context.Context, convID string) error {
	return c.msgs.SetMeta(ctx, metaHistoryDone+convID, time.Now().UTC().Format(time.RFC3339))
}

// onDemandRequest is the one history request waiting for the phone.
type onDemandRequest struct {
	chat     string // the JID asked about, as history chunks name it
	answered chan answer
}
