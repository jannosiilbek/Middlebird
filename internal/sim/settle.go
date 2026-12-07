package sim

import (
	"context"
	"fmt"
	"time"
)

// Quiet is how long Middlebird must show no progress, once every goroutine a
// step woke has taken its time, to count as settled.
const Quiet = 60 * time.Millisecond

// Wake bounds how long a step waits for the goroutines it woke to take
// their time (see clock.Manual.Delivered): a wait whose waiter gave up on
// it is never taken.
const Wake = 250 * time.Millisecond

// SettleTimeout bounds one call of Settle, however much simulated time it
// moves.
const SettleTimeout = 2 * time.Minute

// Watch tells the simulation how to see Middlebird's progress: progress returns
// a value that changes whenever Middlebird's data changes (the connectors'
// change sequences), and whether Middlebird is busy with work of its own (an
// agent's run). Settle waits for the value to stand still while Middlebird is
// not busy.
func (s *Sim) Watch(progress func(context.Context) (state string, busy bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = progress
}

// Settle moves the simulated time on to until, step by step: at each
// pending wait it fires the waits due, then waits until Middlebird is quiet
// (see quiet) before the next. It returns once time is at until and Middlebird
// is quiet, so a test reads a state that no longer changes by itself. An
// until before now settles without moving time. One Settle runs at a
// time, and each within SettleTimeout.
func (s *Sim) Settle(ctx context.Context, until time.Time) error {
	s.settling.Lock()
	defer s.settling.Unlock()
	ctx, cancel := context.WithTimeout(ctx, SettleTimeout)
	defer cancel()
	if err := s.quiet(ctx); err != nil {
		return err
	}
	for s.Clock.Step(until) {
		if err := s.quiet(ctx); err != nil {
			return err
		}
	}
	s.Clock.AdvanceTo(until)
	return s.quiet(ctx)
}

// fingerprint is everything whose change shows Middlebird at work, and
// whether Middlebird says it is busy.
func (s *Sim) fingerprint(ctx context.Context) (string, bool) {
	s.mu.Lock()
	progress, effects := s.progress, len(s.effects)
	s.mu.Unlock()
	p, busy := "", false
	if progress != nil {
		p, busy = progress(ctx)
	}
	return fmt.Sprintf("%s|%d|%d|%d", p, effects, len(s.Model.Calls()), s.Clock.Pending()), busy
}

// quiet waits until the goroutines the last step woke took their time
// (within Wake), then until the fingerprint stood still for Quiet while
// Middlebird was not busy.
func (s *Sim) quiet(ctx context.Context) error {
	t := time.NewTicker(Quiet / 6)
	defer t.Stop()
	wake := time.Now().Add(Wake)
	for !s.Clock.Delivered() {
		if time.Now().After(wake) {
			s.Clock.Forget()
			break
		}
		if err := tick(ctx, t); err != nil {
			return err
		}
	}
	last, _ := s.fingerprint(ctx)
	since := time.Now()
	for {
		if err := tick(ctx, t); err != nil {
			return err
		}
		if f, busy := s.fingerprint(ctx); f != last || busy || !s.Clock.Delivered() {
			last, since = f, time.Now()
		} else if time.Since(since) >= Quiet {
			return nil
		}
	}
}

func tick(ctx context.Context, t *time.Ticker) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("middlebird did not settle within %s: %w", SettleTimeout, ctx.Err())
	case <-t.C:
		return nil
	}
}
