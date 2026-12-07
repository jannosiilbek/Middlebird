package attention

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// The intake is the connector's background work. Every Pass it admits
// what the index received as pending reviews, has the filter judge the
// conversations whose burst settled, queues claims whose lease ran out
// again and opens the snoozed attentions that are due; every SweepEvery
// it clears stale and old reviews.

// Timings and bounds of the intake.
const (
	// Pass is how often the intake runs.
	Pass = 5 * time.Second
	// SeedWindow and SeedPer bound the first pass: what waits for the
	// user's answer from the last SeedWindow, at most SeedPer messages per
	// conversation.
	SeedWindow = 14 * 24 * time.Hour
	SeedPer    = 5
	// Outage is how long the intake may go without a pass (Middlebird stopped,
	// the Mac asleep) before that time counts as an outage: messages sent
	// during it are admitted however late they arrive.
	Outage = time.Minute
	// SweepEvery is how often stale and old reviews are cleared.
	SweepEvery = time.Hour
	// maxGaps bounds the outages remembered.
	maxGaps = 20
	// pageSize and pagesPerPass bound what one pass reads of the index.
	pageSize     = 500
	pagesPerPass = 20
)

// intake runs the connector's background work.
type intake struct {
	store *Store
	ix    *messaging.Store
	mails *email.Store
	log   *slog.Logger

	busy atomic.Bool

	mu    sync.Mutex
	fault error // the last pass's
	swept time.Time
}

// run passes every Pass until ctx ends. It first queues every claim
// again: no agent run outlives a start.
func (in *intake) run(ctx context.Context) {
	if err := in.store.expire(ctx, clock.Now()); err != nil {
		in.note(ctx, err)
	}
	t := clock.NewTicker(Pass)
	defer t.Stop()
	for {
		in.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C():
		}
	}
}

// pass does one round of the intake's work.
func (in *intake) pass(ctx context.Context) {
	in.busy.Store(true)
	defer in.busy.Store(false)
	at := clock.Now()
	_, err := in.store.Wake(ctx)
	err = errors.Join(err, in.admit(ctx, at), in.ripen(ctx, at), in.store.expire(ctx, at.Add(-Lease)))
	if at.Sub(in.swept) >= SweepEvery {
		if serr := in.store.sweep(ctx, at); serr != nil {
			err = errors.Join(err, serr)
		} else {
			in.swept = at
		}
	}
	in.note(ctx, err)
}

// note records how a pass went, logging a failure once until it changes
// or clears.
func (in *intake) note(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return // stopping
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	switch {
	case err == nil && in.fault != nil:
		in.log.Info("attention intake works again")
	case err != nil && (in.fault == nil || in.fault.Error() != err.Error()):
		in.log.Warn("attention intake failed", "err", err)
	}
	in.fault = err
}

// Fault is why the last pass failed, nil when it worked.
func (in *intake) Fault() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.fault
}

// admit turns what the index received since the last pass into pending
// reviews. The first pass, and one that finds the index went back
// (restored, rebuilt), seeds from what waits for the user instead.
func (in *intake) admit(ctx context.Context, at time.Time) error {
	st, err := in.store.intakeState(ctx)
	if err != nil {
		return err
	}
	last, err := in.ix.LastSeq(ctx)
	if err != nil {
		return err
	}
	now := sqlindex.MS(at)
	if !st.Seeded || last < st.Seq {
		as, seq, err := in.ix.Unanswered(ctx, at.Add(-SeedWindow), SeedPer)
		if err != nil {
			return err
		}
		st.Seq, st.Pass = seq, now
		return in.store.admit(ctx, as, st)
	}
	if st.Pass > 0 && now-st.Pass > Outage.Milliseconds() {
		st.Gaps = append(st.Gaps, [2]int64{st.Pass, now})
	}
	st.Gaps = slices.DeleteFunc(st.Gaps, func(g [2]int64) bool { return g[1] < sqlindex.MS(at.Add(-Window)) })
	st.Gaps = st.Gaps[max(0, len(st.Gaps)-maxGaps):]
	st.Pass = now
	for i := 1; ; i++ {
		as, next, err := in.ix.Arrivals(ctx, st.Seq, pageSize)
		if err != nil {
			return err
		}
		keep, err := in.admissible(ctx, as, at, st.Gaps)
		if err != nil {
			return err
		}
		done := next == st.Seq || i == pagesPerPass
		st.Seq = next
		if len(keep) > 0 || done {
			if err := in.store.admit(ctx, keep, st); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
	}
}

// admissible are the arrivals the intake admits: those sent within
// Window of at or during an outage, the user's own only in a watched
// conversation (see Store.watched).
func (in *intake) admissible(ctx context.Context, as []messaging.Arrival, at time.Time, gaps [][2]int64) ([]messaging.Arrival, error) {
	from := at.Add(-Window)
	var keep []messaging.Arrival
	var mine []string
	for _, a := range as {
		ms := sqlindex.MS(a.Time)
		if a.Time.Before(from) && !slices.ContainsFunc(gaps, func(g [2]int64) bool { return ms >= g[0] && ms <= g[1] }) {
			continue
		}
		keep = append(keep, a)
		if a.FromMe {
			mine = append(mine, a.ConversationID)
		}
	}
	if len(mine) == 0 {
		return keep, nil
	}
	watched, err := in.store.watched(ctx, mine)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(keep, func(a messaging.Arrival) bool { return a.FromMe && !watched[a.ConversationID] }), nil
}

// ripen has the filter judge the pending reviews of the conversations
// whose burst settled.
func (in *intake) ripen(ctx context.Context, at time.Time) error {
	rs, err := in.store.ripe(ctx, at)
	if err != nil || len(rs) == 0 {
		return err
	}
	j, err := newJudge(ctx, in.store, in.ix, in.mails)
	if err != nil {
		return err
	}
	vs, err := j.verdicts(ctx, rs)
	if err != nil {
		return err
	}
	return in.store.decide(ctx, vs)
}

// --- the judge ---

// judge decides reviews by the filter's rules, compiled once, and by what
// the index still holds of each message.
type judge struct {
	store *Store
	ix    *messaging.Store
	mails *email.Store
	rules []rule
	// names are label names by email account, read once each.
	names map[string]map[string]string
}

func newJudge(ctx context.Context, s *Store, ix *messaging.Store, mails *email.Store) (*judge, error) {
	fs, err := s.Filters(ctx, false)
	if err != nil {
		return nil, err
	}
	j := &judge{store: s, ix: ix, mails: mails, names: map[string]map[string]string{}}
	for _, f := range fs {
		j.rules = append(j.rules, compile(ctx, ix, f))
	}
	return j, nil
}

// subjects reads what the filter tests of the reviews' messages, by
// message ID; a message the index no longer holds is left out.
func (j *judge) subjects(ctx context.Context, rs []Review) (map[string]*subject, error) {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.MessageID
	}
	facts, err := j.ix.MessageFacts(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*subject, len(facts))
	for id, f := range facts {
		m := &subject{MessageFacts: f}
		if f.Type == messaging.Email && len(f.Labels) > 0 {
			names, ok := j.names[f.Account]
			if !ok {
				if names, err = j.mails.LabelNames(ctx, f.Account); err != nil {
					return nil, err
				}
				j.names[f.Account] = names
			}
			for _, l := range f.Labels {
				if n := names[l]; n != "" && n != l {
					m.labelNames = append(m.labelNames, n)
				}
			}
		}
		out[id] = m
	}
	return out, nil
}

// verdicts judges the reviews rs.
func (j *judge) verdicts(ctx context.Context, rs []Review) ([]verdict, error) {
	subs, err := j.subjects(ctx, rs)
	if err != nil {
		return nil, err
	}
	var mine []string
	for _, r := range rs {
		if m := subs[r.MessageID]; r.FromMe || m != nil && m.FromMe {
			mine = append(mine, r.ConversationID)
		}
	}
	watched, err := j.store.watched(ctx, mine)
	if err != nil {
		return nil, err
	}
	out := make([]verdict, len(rs))
	for i, r := range rs {
		out[i] = j.decide(r, subs[r.MessageID], watched[r.ConversationID])
	}
	return out, nil
}

// decide is the verdict on review r of message m (nil when the index no
// longer holds it). A deleted message is skipped; one the user asked to
// review again goes to the agent; the user's own goes to it only where
// it is watched; any other meets the first enabled rule that matches.
func (j *judge) decide(r Review, m *subject, watched bool) verdict {
	v := verdict{MessageID: r.MessageID, Status: ReviewQueued}
	switch {
	case m == nil || m.Deleted:
		v.Status, v.Reason = ReviewSkipped, ReasonDeleted
	case r.Forced:
	case r.FromMe || m.FromMe:
		if !watched {
			v.Status, v.Reason = ReviewSkipped, ReasonMine
		}
	default:
		for _, x := range j.rules {
			if !x.Enabled || !x.matches(m) {
				continue
			}
			v.Reason, v.FilterID = x.Title, x.ID
			if x.Action == ActionSkip {
				v.Status = ReviewSkipped
			}
			break
		}
	}
	return v
}

// Preview bounds.
const (
	// PreviewSize is how many of the latest messages from others a rule's
	// preview tries.
	PreviewSize = 200
	// PreviewSamples is how many of those it would decide a preview shows.
	PreviewSamples = 5
)

// Preview is what a rule would decide in its place over the latest
// messages: those no enabled rule before it decides.
type Preview struct {
	// Messages is how many messages it tried, Decides how many of them it
	// would decide; Samples are the newest of those.
	Messages, Decides int
	Samples           []messaging.MessageFacts
}

// previews tries every rule on the newest PreviewSize messages from
// others on nets (see onNetworks) that the intake took, by rule ID.
func (j *judge) previews(ctx context.Context, nets []string) (map[string]Preview, error) {
	others := false
	rs, _, err := j.store.Reviews(ctx, ReviewQuery{FromMe: &others, Networks: nets, Limit: PreviewSize})
	if err != nil {
		return nil, err
	}
	subs, err := j.subjects(ctx, rs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Preview, len(j.rules))
	n := 0
	for _, r := range rs {
		m := subs[r.MessageID]
		if m == nil || m.Deleted || m.FromMe {
			continue
		}
		n++
		for _, x := range j.rules {
			if !x.matches(m) {
				continue
			}
			p := out[x.ID]
			p.Decides++
			if len(p.Samples) < PreviewSamples {
				p.Samples = append(p.Samples, m.MessageFacts)
			}
			out[x.ID] = p
			if x.Enabled {
				break
			}
		}
	}
	for _, x := range j.rules {
		p := out[x.ID]
		p.Messages = n
		out[x.ID] = p
	}
	return out, nil
}
