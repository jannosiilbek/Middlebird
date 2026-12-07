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

// Watch registers a snapshot of the connectors' change sequences.
func (s *Sim) Watch(progress func(context.Context) string) {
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

// fingerprint changes when connectors, effects or pending timers change.
func (s *Sim) fingerprint(ctx context.Context) string {
	s.mu.Lock()
	progress, effects := s.progress, len(s.effects)
	s.mu.Unlock()
	p := ""
	if progress != nil {
		p = progress(ctx)
	}
	return fmt.Sprintf("%s|%d|%d", p, effects, s.Clock.Pending())
}

// quiet waits until the goroutines the last step woke took their time
// (within Wake), then until the fingerprint stood still for Quiet.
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
	last := s.fingerprint(ctx)
	since := time.Now()
	for {
		if err := tick(ctx, t); err != nil {
			return err
		}
		if f := s.fingerprint(ctx); f != last || !s.Clock.Delivered() {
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
