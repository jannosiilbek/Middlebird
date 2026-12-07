package connector

import (
	"context"
	"log/slog"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
)

// Backoff is a retry delay that doubles from First up to Max. A connection
// that stayed up for longer than ResetAfter (see Up) starts over at First.
// The zero Backoff is not usable; set First and Max.
type Backoff struct {
	First, Max time.Duration
	// ResetAfter is the uptime after which Up resets the delay; zero
	// never resets.
	ResetAfter time.Duration

	next time.Duration
}

// Delay is the wait the next Wait or Next takes, for log messages.
func (b *Backoff) Delay() time.Duration {
	if b.next == 0 {
		return b.First
	}
	return b.next
}

// Next returns the delay to wait now and doubles the following one, for
// callers that wait themselves.
func (b *Backoff) Next() time.Duration {
	d := b.Delay()
	b.next = min(d*2, b.Max)
	return d
}

// Wait waits for the current delay (see Next); false when ctx ended first.
func (b *Backoff) Wait(ctx context.Context) bool { return clock.Sleep(ctx, b.Next()) }

// Reset makes the next delay First again, e.g. after a success.
func (b *Backoff) Reset() { b.next = 0 }

// Up resets the delay when the attempt that started at start ran for
// longer than ResetAfter.
func (b *Backoff) Up(start time.Time) {
	if b.ResetAfter > 0 && clock.Since(start) > b.ResetAfter {
		b.Reset()
	}
}

// SessionBackoff is the reconnect backoff of a chat connector's session
// loop.
func SessionBackoff() Backoff {
	return Backoff{First: 10 * time.Second, Max: 5 * time.Minute, ResetAfter: 5 * time.Minute}
}

// Retry waits before the next session attempt, the one that started at
// start having failed with err: through a rate-limit pause seen by p
// without backoff, otherwise for the backoff delay, logged as name
// disconnecting. False when ctx ended first.
func (b *Backoff) Retry(ctx context.Context, p *Pacer, start time.Time, err error, log *slog.Logger, name string) bool {
	if limited, ok := SleepOut(ctx, p.Observe(err)); limited {
		return ok
	}
	b.Up(start)
	log.Warn(name+" disconnected; reconnecting", "err", err, "in", b.Delay())
	return b.Wait(ctx)
}
