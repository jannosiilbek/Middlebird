package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Older history. A network that can fetch older messages (Backfill) gets
// all of them in the background, so search, people and the embedding
// spaces cover every conversation's whole history and not only what the
// initial sync took. Once the account is connected and its initial sync is
// done, a pass walks every conversation, most recently active first, and
// calls Backfill until it reports the history complete; a pass then runs
// every hour for new conversations. Backfill keeps its own progress, so a
// pass over complete conversations costs no network calls.
//
// This runner is the only caller of Backfill: reading never waits on a
// network. A read that reaches the oldest indexed message asks for the
// conversation (Want), and the runner fetches it before anything else, in
// a pass or between passes; the messages reach the reader through the
// index and its change events like any other.

// Backfill paces its own requests with the network's Pacer (see
// NetworkConfig.Pace), so passes over complete conversations do not wait.
// When the network asks Middlebird to slow down, Backfill returns
// *connector.Limited: the pass ends without counting it as a failure, and
// the runner sleeps until the pause is over.

const (
	// historyRecheck is the wait between passes that went through.
	historyRecheck = time.Hour
	// historyPoll is how often the runner checks whether the account is
	// connected and its initial sync done.
	historyPoll = 30 * time.Second
	// historyMaxFailures conversations failing in a row end a pass: the
	// problem is the connection, not the conversations.
	historyMaxFailures = 3
	// historyGiveUp passes in a row failing for one conversation stop its
	// fetching until Middlebird restarts: the network will not give that history
	// (a channel without access, a chat the phone does not answer for).
	historyGiveUp = 3
	// wantQueue bounds the conversations reads asked for that wait for the
	// runner; more are dropped (the pass still reaches them).
	wantQueue = 64
)

// cautiousPace stands in for a network that declared none: one request per
// 5 to 10 seconds.
var cautiousPace = connector.Pace{Every: 5 * time.Second, Jitter: 1, Cooldown: 30 * time.Minute, MaxCooldown: 12 * time.Hour}

// Want asks the runner to fetch conversation id's older history next. It
// never blocks, and does nothing for networks without Backfill.
func (c *NetworkConfig) Want(id string) {
	if c.Backfill == nil {
		return
	}
	select {
	case c.wanted() <- id:
	default:
	}
}

func (c *NetworkConfig) wanted() chan string {
	c.wantOnce.Do(func() { c.want = make(chan string, wantQueue) })
	return c.want
}

// Pacer is the network's Pacer, made by StartHistory (nil, which does not
// pace, before).
func (c *NetworkConfig) Pacer() *connector.Pacer { return c.pacer }

// StopHistory waits for backfill to exit before its provider state is closed.
// It is safe to call again when releasing the shared index.
func (c *NetworkConfig) StopHistory() { c.history.Stop() }

// StartHistory makes the network's Pacer and starts fetching its older
// history in the background (see above), until Release. Connectors call it
// when they start, before they connect. It fetches nothing for networks
// without Backfill.
func (c *NetworkConfig) StartHistory(log *slog.Logger) {
	if c.Backfill != nil && c.Pace.Every <= 0 {
		log.Error("a network that fetches history declared no pace; using a cautious one", "network", c.Network)
		c.Pace = cautiousPace
	}
	c.pacer = c.Pace.NewPacer(c.Network, log)
	if c.Backfill == nil {
		return
	}
	c.history.Go(context.Background(), func(ctx context.Context) { c.runHistory(ctx, log) })
}

func (c *NetworkConfig) runHistory(ctx context.Context, log *slog.Logger) {
	retry := connector.Backoff{First: 5 * time.Minute, Max: 6 * time.Hour}
	failed := map[string]int{} // passes in a row each conversation failed
	for c.awaitLive(ctx) {
		err := c.historyPass(ctx, log, failed)
		if ctx.Err() != nil {
			return
		}
		if limited, ok := connector.SleepOut(ctx, err); limited {
			if !ok {
				return
			}
			continue
		}
		if err != nil {
			log.Warn("fetching older history paused", "err", err, "retry_in", retry.Delay())
			if !retry.Wait(ctx) {
				return
			}
			continue
		}
		retry.Reset()
		if !c.idle(ctx, log, historyRecheck) {
			return
		}
	}
}

// idle waits d, fetching the conversations reads ask for meanwhile; false
// when ctx ended.
func (c *NetworkConfig) idle(ctx context.Context, log *slog.Logger, d time.Duration) bool {
	done := clock.After(d)
	for {
		select {
		case <-ctx.Done():
			return false
		case <-done:
			return true
		case id := <-c.wanted():
			c.fetchWanted(ctx, log, id)
		}
	}
}

// serveWanted fetches every conversation reads asked for so far.
func (c *NetworkConfig) serveWanted(ctx context.Context, log *slog.Logger) {
	for {
		select {
		case id := <-c.wanted():
			c.fetchWanted(ctx, log, id)
		default:
			return
		}
	}
}

func (c *NetworkConfig) fetchWanted(ctx context.Context, log *slog.Logger, id string) {
	if !c.live(ctx) {
		return // the pass after reconnecting gets to it
	}
	if _, err := c.backfillAll(ctx, id, nil); err != nil && ctx.Err() == nil && !isLimited(err) {
		log.Warn("fetching older history of a conversation failed", "conversation", id, "err", err)
	}
}

// awaitLive waits until the account is connected and its initial sync is
// done; false when ctx ended first.
func (c *NetworkConfig) awaitLive(ctx context.Context) bool {
	for !c.live(ctx) {
		if !clock.Sleep(ctx, historyPoll) {
			return false
		}
	}
	return true
}

func (c *NetworkConfig) live(ctx context.Context) bool {
	st := c.Status(ctx)
	return st.State == sources.AccountOK && st.SyncComplete
}

// historyPass fetches the whole older history of every conversation. A
// conversation that fails is skipped until the next pass, and given up
// after historyGiveUp passes (failed counts them); a run of failures or a
// lost connection ends the pass with an error.
func (c *NetworkConfig) historyPass(ctx context.Context, log *slog.Logger, failed map[string]int) error {
	ids, err := c.Store.ConversationIDs(ctx, c.Network)
	if err != nil {
		return err
	}
	added, convs, failures := 0, 0, 0
	defer func() {
		if added > 0 {
			log.Info("indexed older history", "messages", added, "conversations", convs)
		}
	}()
	for _, id := range ids {
		if failed[id] >= historyGiveUp {
			continue
		}
		n, err := c.backfillAll(ctx, id, func() { c.serveWanted(ctx, log) })
		if added += n; n > 0 {
			convs++
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case isLimited(err):
			return err // the network asked to pause; not this conversation's fault
		case err == nil:
			failures = 0
			delete(failed, id)
		case !c.live(ctx):
			return err
		default:
			failed[id]++
			if failures++; failures >= historyMaxFailures {
				return fmt.Errorf("%d conversations in a row failed, the last %s: %w", failures, id, err)
			}
			if failed[id] >= historyGiveUp {
				log.Warn("giving up on the older history of a conversation until Middlebird restarts", "conversation", id, "passes", failed[id], "err", err)
			} else {
				log.Warn("fetching older history of a conversation failed; retrying next pass", "conversation", id, "err", err)
			}
		}
	}
	return nil
}

// backfillAll calls Backfill until conversation id's history is complete
// and returns how many messages it added. between, if set, runs between
// batches (the pass serves what reads ask for there).
func (c *NetworkConfig) backfillAll(ctx context.Context, id string, between func()) (int, error) {
	total := 0
	for {
		n, err := c.Backfill(ctx, id)
		total += n
		if err != nil || n == 0 {
			return total, err
		}
		if between != nil {
			between()
		}
	}
}

func isLimited(err error) bool {
	_, ok := connector.AsLimited(err)
	return ok
}
