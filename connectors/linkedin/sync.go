package linkedin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// ingestVersion is the version of how messages are read from LinkedIn
// (toMessage). Raise it when toMessage learns to read more: the next start
// then reads the newest batch of every conversation again, so messages
// indexed before show what is now understood.
//
//	1: shared feed posts show their author, text and link
const ingestVersion = 1

// initialSync indexes every inbox conversation (newest first, 20 per page),
// then one batch of recent messages for each conversation not yet fetched,
// or for every conversation when they were read with an older
// ingestVersion. It is resumable: progress is persisted, and finished work
// is skipped. It returns LinkedIn's *connector.Limited when it stopped for
// a pause; other errors are logged and returned.
func (c *Connector) initialSync(ctx context.Context, cli api) error {
	_, sy := c.Snapshot()
	if sy.InitialComplete && sy.IngestVersion >= ingestVersion {
		return nil
	}
	reread := sy.IngestVersion < ingestVersion
	// Take a sync token first: changes made while the walk runs are then
	// picked up by the next catch-up.
	if err := c.catchUpChanges(ctx, cli); err != nil {
		return c.syncFailed(ctx, "conversation sync", err)
	}
	convs, err := c.walkConversations(ctx, cli)
	if err != nil {
		return c.syncFailed(ctx, "conversation sync", err)
	}
	c.SetSync(func(y *syncStats) { y.Conversations = len(convs) })
	c.SaveSync(ctx, c.st.StateDB)
	for _, conv := range convs {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := c.st.backfill(ctx, conv)
		if err != nil {
			continue
		}
		switch {
		case b.Fetched == 0 && !b.Complete:
			_, err = c.fetchOlder(ctx, cli, conv)
		case reread:
			err = c.fetchNewest(ctx, cli, conv)
		default:
			continue
		}
		if err != nil {
			if _, limited := connector.AsLimited(err); limited || ctx.Err() != nil || isAuthError(err) {
				return c.syncFailed(ctx, "history fetch", err)
			}
			c.log.Warn("linkedin: history fetch failed", "conversation", conv, "err", err)
		}
	}
	c.SetSync(func(y *syncStats) {
		y.InitialComplete, y.IngestVersion, y.FinishedAt = true, ingestVersion, time.Now().UTC()
	})
	c.SaveSync(ctx, c.st.StateDB)
	c.log.Info("linkedin initial sync complete", "conversations", len(convs))
	return nil
}

// syncFailed logs why the initial sync stopped, unless LinkedIn asked for a
// pause (the Pacer logged that) or Middlebird is stopping, and returns err.
func (c *Connector) syncFailed(ctx context.Context, what string, err error) error {
	if _, limited := connector.AsLimited(err); !limited && ctx.Err() == nil {
		c.log.Error("linkedin: "+what+" failed", "err", err)
	}
	return err
}

// walkConversations pages through the inbox from newest to oldest activity
// and returns the conversation IDs, most recent first.
func (c *Connector) walkConversations(ctx context.Context, cli api) ([]string, error) {
	var convs []string
	seen := map[string]bool{}
	before := time.Now()
	for ctx.Err() == nil {
		page, err := cli.GetConversationsUpdatedBefore(ctx, before)
		if errors.Is(err, errEmpty) {
			break
		}
		if err != nil {
			return convs, err
		}
		oldest := before
		for _, lc := range page.Elements {
			if lc.LastActivityAt.Before(oldest) && !lc.LastActivityAt.IsZero() {
				oldest = lc.LastActivityAt.Time
			}
		}
		ids, err := c.ingestConversations(ctx, page.Elements)
		if err != nil {
			return convs, err
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				convs = append(convs, id)
			}
		}
		if len(page.Elements) == 0 || !oldest.Before(before) {
			break
		}
		before = oldest
	}
	return convs, ctx.Err()
}

// deltaCheckpoint is owned by Middlebird. The library advances its in-memory token
// as soon as the server replies. On failure a fresh session resumes from the
// last token whose messages actually committed.
type deltaCheckpoint struct {
	Token string
	Since time.Time
}

func (c *Connector) checkpoint(ctx context.Context) (deltaCheckpoint, error) {
	var p deltaCheckpoint
	err := c.st.GetJSON(ctx, kvSyncToken+":"+c.selfID(), &p)
	return p, err
}

func (c *Connector) catchUpChanges(ctx context.Context, cli api) error {
	previous, err := c.checkpoint(ctx)
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	res, err := cli.GetConversationsBySyncToken(ctx)
	if errors.Is(err, errEmpty) {
		return nil
	}
	if err != nil {
		return err
	}
	if res.Metadata.NewSyncToken == "" {
		return errors.New("LinkedIn returned no delta checkpoint")
	}
	ids, err := c.ingestConversations(ctx, res.Elements)
	if err != nil {
		return err
	}
	since := previous.Since
	if !since.IsZero() {
		// Provider times can straddle the prior delta request; duplicate observations
		// are harmless. Bound recovery after a long offline period.
		since = since.Add(-time.Minute)
		if limit := started.Add(-7 * 24 * time.Hour); since.Before(limit) {
			since = limit
			c.log.Warn("linkedin: delta exceeds the seven-day recovery window")
		}
	}
	for _, id := range ids {
		if err := c.recent(ctx, cli, id, since); err != nil {
			return err
		}
	}
	return c.st.SetJSON(ctx, kvSyncToken+":"+c.selfID(), deltaCheckpoint{Token: res.Metadata.NewSyncToken, Since: started})
}

// fetchNewest is the one-page historical refresh used during index upgrades.
func (c *Connector) fetchNewest(ctx context.Context, cli api, id string) error {
	return c.recent(ctx, cli, id, time.Time{})
}

func (c *Connector) recent(ctx context.Context, cli api, id string, since time.Time) error {
	urn, err := c.conversationURN(ctx, id)
	if err != nil {
		return err
	}
	page, err := cli.GetMessagesBefore(ctx, urn, time.Now(), historyBatch)
	seen := map[string]bool{}
	typ := c.convType(ctx, id)
	for {
		if errors.Is(err, errEmpty) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err = c.storeMessages(ctx, id, typ, page.Elements, since); err != nil {
			return err
		}
		next := page.Metadata.PrevCursor
		if since.IsZero() || next == "" || len(page.Elements) == 0 {
			return nil
		}
		for _, m := range page.Elements {
			if !m.DeliveredAt.IsZero() && m.DeliveredAt.Before(since) {
				return nil
			}
		}
		if seen[next] {
			return errors.New("LinkedIn returned a repeated recovery cursor")
		}
		seen[next] = true
		page, err = cli.GetMessagesWithPrevCursor(ctx, urn, next, historyBatch)
	}
}

func (c *Connector) convType(ctx context.Context, convID string) messaging.ConversationType {
	if conv, err := c.msgs.GetConversation(ctx, convID); err == nil {
		return conv.Type
	}
	return messaging.Direct
}

func (c *Connector) conversationURN(ctx context.Context, convID string) (linkedingo.URN, error) {
	u, ok, err := c.st.urn(ctx, convID)
	if err != nil {
		return linkedingo.URN{}, err
	}
	if !ok {
		return linkedingo.URN{}, fmt.Errorf("conversation %q is not known to the LinkedIn connector", convID)
	}
	return linkedingo.NewURN(u), nil
}

// backfill is the messaging.NetworkConfig hook: fetch the next older batch.
func (c *Connector) backfill(ctx context.Context, convID string) (int, error) {
	cli := c.client()
	if cli == nil {
		return 0, messaging.ErrHistoryNotConnected(c.net.Title)
	}
	return c.fetchOlder(ctx, cli, convID)
}

// fetchOlder indexes the batch of messages older than the oldest fetched so
// far (the newest batch on the first call) and records progress.
func (c *Connector) fetchOlder(ctx context.Context, cli api, convID string) (int, error) {
	c.bfMu.Lock()
	defer c.bfMu.Unlock()
	b, err := c.st.backfill(ctx, convID)
	if err != nil || b.Complete {
		return 0, err
	}
	urn, err := c.conversationURN(ctx, convID)
	if err != nil {
		return 0, err
	}
	var res *linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message]
	if b.PrevCursor == "" {
		res, err = cli.GetMessagesBefore(ctx, urn, time.Now(), historyBatch)
	} else {
		res, err = cli.GetMessagesWithPrevCursor(ctx, urn, b.PrevCursor, historyBatch)
	}
	if errors.Is(err, errEmpty) {
		res, err = &linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message]{}, nil
	}
	if err != nil {
		return 0, err
	}
	added, err := c.writeMessages(ctx, convID, c.convType(ctx, convID), res.Elements)
	if err != nil {
		return 0, err
	}
	b.Fetched += len(res.Elements)
	b.PrevCursor = res.Metadata.PrevCursor
	b.Complete = len(res.Elements) < historyBatch || b.PrevCursor == ""
	if err := c.st.setBackfill(ctx, convID, b); err != nil {
		return added, err
	}
	if added == 0 && !b.Complete {
		// Only known or system messages in this batch; report progress so
		// callers go on paging.
		added = len(res.Elements)
	}
	return added, nil
}
