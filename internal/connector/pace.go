package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/jannosiilbek/Middlebird/internal/clock"
)

// Outbound pacing. Middlebird talks to the user's own accounts (Gmail,
// Messenger, LinkedIn, WhatsApp, Telegram, Google Contacts), and a provider
// that sees one account make requests too fast or too regularly may
// throttle it, ask for a security check, or lock it. So every connector
// declares one Pace for its provider, the way it declares its
// messaging.NetworkRules, and every request it makes in the background
// (initial syncs, history backfills, polls, catch-ups) goes through a Pacer
// made from it:
//
//   - requests are spaced at least Every apart (Burst may go back to back),
//     each gap stretched at random by up to Jitter, so a crawl looks like a
//     person scrolling and not like a machine;
//   - when the provider signals a rate limit or a bot check (Limited), all
//     requests of that account pause: for as long as the provider asked
//     (Retry-After, FLOOD_WAIT) or else Cooldown, doubling up to MaxCooldown
//     while the signals repeat.
//
// This protects the user's accounts; it is not a limit on Middlebird's own API,
// which has none. Sends the user asks for are never delayed by pacing, but
// their errors are observed, so a rate limit hit by a send pauses the
// background work too.

// Pace is how gently a connector talks to one account of its provider.
type Pace struct {
	// Every is the shortest average gap between requests (or between
	// units, see Pacer.Wait).
	Every time.Duration
	// Burst is how many requests (units) may go back to back after a
	// quiet time; 0 means 1.
	Burst int
	// Jitter stretches each wait by a random 0..Jitter × Every, so requests
	// do not come at machine-regular intervals.
	Jitter float64
	// Cooldown is the first pause after a rate-limit signal that does not
	// say how long to wait; it doubles while signals repeat, up to
	// MaxCooldown, and starts over after a request goes through.
	Cooldown, MaxCooldown time.Duration
	// Limited tells whether err is the provider's rate limit or bot check,
	// and the wait it asked for (0: unknown, use the cooldown). Nil: no
	// error is.
	Limited func(err error) (limited bool, retryAfter time.Duration)
}

// BlockLimit is the longest cooldown Wait sits out itself; a longer one
// is returned as *Limited, so a request the user waits on fails fast and
// background loops sleep it out (Limited.Wait) instead of holding a slot.
const BlockLimit = time.Minute

// Pacer paces the requests to one account (see Pace). It is safe for
// concurrent use; a nil Pacer does not pace.
type Pacer struct {
	name string // provider account, for logs and errors: "linkedin", "gmail:work"
	pace Pace
	log  *slog.Logger
	lim  *rate.Limiter

	mu      sync.Mutex
	until   time.Time     // end of the current cooldown
	last    time.Duration // the cooldown last applied, for doubling
	reason  error         // the signal that started the cooldown
	nowFunc func() time.Time
}

// NewPacer makes a Pacer for account name (e.g. "linkedin", "gmail:work").
func (p Pace) NewPacer(name string, log *slog.Logger) *Pacer {
	if log == nil {
		log = slog.Default()
	}
	burst := max(p.Burst, 1)
	lim := rate.NewLimiter(rate.Inf, burst)
	if p.Every > 0 {
		lim = rate.NewLimiter(rate.Every(p.Every), burst)
	}
	return &Pacer{name: name, pace: p, log: log, lim: lim, nowFunc: clock.Now}
}

// Limited is the error of a request not made, or refused, because the
// provider asked Middlebird to slow down.
type Limited struct {
	// Account is the provider account, e.g. "linkedin".
	Account string
	// Until is when requests resume.
	Until time.Time
	// Err is the provider's signal.
	Err error
}

func (l *Limited) Error() string {
	return fmt.Sprintf("%s asked Middlebird to slow down, so it pauses requests to protect the account until %s (%v)", l.Account, l.Until.Local().Format("15:04:05"), l.Err)
}

func (l *Limited) Unwrap() error { return l.Err }

// Wait sleeps until the cooldown is over; false when ctx ended first.
func (l *Limited) Wait(ctx context.Context) bool { return clock.Sleep(ctx, clock.Until(l.Until)) }

// AsLimited returns the *Limited in err's chain, if any.
func AsLimited(err error) (*Limited, bool) {
	var l *Limited
	ok := errors.As(err, &l)
	return l, ok
}

// SleepOut sleeps out err's cooldown if err is *Limited. It reports whether
// err was one, and ok false when ctx ended during the sleep. Background
// loops call it after a failed request, before their own retry logic.
func SleepOut(ctx context.Context, err error) (limited, ok bool) {
	l, is := AsLimited(err)
	if !is {
		return false, true
	}
	return true, l.Wait(ctx)
}

// ForEachPaced runs fn for each item in order, for a background pass over
// many items: a rate-limit error is slept out and the pass moves on to the
// next item, any other error goes to warn. False when ctx ended.
func ForEachPaced[T any](ctx context.Context, items []T, fn func(T) error, warn func(T, error)) bool {
	for _, it := range items {
		if ctx.Err() != nil {
			return false
		}
		err := fn(it)
		if err == nil {
			continue
		}
		if limited, ok := SleepOut(ctx, err); limited {
			if !ok {
				return false
			}
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		warn(it, err)
	}
	return true
}

func (p *Pacer) now() time.Time { return p.nowFunc() }

// Wait waits for the next request's turn (units of it, for providers that
// count quota units; most pass 1). During a cooldown it waits it out when
// that ends within a minute, and otherwise returns *Limited at once.
func (p *Pacer) Wait(ctx context.Context, units int) error {
	if p == nil {
		return ctx.Err()
	}
	for {
		p.mu.Lock()
		left, reason := p.until.Sub(p.now()), p.reason
		until := p.until
		p.mu.Unlock()
		if left <= 0 {
			break
		}
		if left > BlockLimit {
			return &Limited{Account: p.name, Until: until, Err: reason}
		}
		if !clock.Sleep(ctx, left) {
			return ctx.Err()
		}
	}
	// The limiter runs on the process clock, as the cooldown does, so
	// sim mode paces in simulated time.
	r := p.lim.ReserveN(p.now(), min(max(units, 1), p.lim.Burst()))
	if !r.OK() {
		return fmt.Errorf("%s: a request of %d units exceeds the limiter's burst", p.name, units)
	}
	if d := r.DelayFrom(p.now()); d > 0 && !clock.Sleep(ctx, d) {
		r.CancelAt(p.now())
		return ctx.Err()
	}
	if p.pace.Jitter > 0 && p.pace.Every > 0 {
		extra := time.Duration(rand.Float64() * p.pace.Jitter * float64(p.pace.Every) * float64(max(units, 1))) //nolint:gosec // timing jitter, not security
		if !clock.Sleep(ctx, extra) {
			return ctx.Err()
		}
	}
	return nil
}

// Observe looks at a request's outcome. A rate-limit signal (see
// Pace.Limited) starts or extends the account's cooldown and comes back as
// *Limited wrapping err; anything else comes back unchanged, and a success
// makes the next cooldown start from Cooldown again.
func (p *Pacer) Observe(err error) error {
	if p == nil {
		return err
	}
	if err == nil {
		p.mu.Lock()
		if !p.now().Before(p.until) {
			p.last = 0
		}
		p.mu.Unlock()
		return nil
	}
	if _, already := AsLimited(err); already || p.pace.Limited == nil {
		return err
	}
	limited, after := p.pace.Limited(err)
	if !limited {
		return err
	}
	p.mu.Lock()
	now := p.now()
	fresh := !now.Before(p.until)
	wait := after
	if wait <= 0 && !fresh {
		// Another request of the same burst; the cooldown already covers it.
		until := p.until
		p.mu.Unlock()
		return &Limited{Account: p.name, Until: until, Err: err}
	}
	if wait <= 0 {
		wait = p.pace.Cooldown
		if p.last > 0 {
			wait = p.last * 2
		}
		if p.pace.MaxCooldown > 0 {
			wait = min(wait, p.pace.MaxCooldown)
		}
	}
	wait = max(wait, time.Second)
	if until := now.Add(wait); until.After(p.until) {
		p.until, p.reason, p.last = until, err, wait
	}
	until := p.until
	p.mu.Unlock()
	if fresh {
		p.log.Warn(p.name+": the provider asked to slow down; pausing requests to protect the account", "for", wait.Round(time.Second), "until", until.Local().Format(time.TimeOnly), "err", err)
	}
	return &Limited{Account: p.name, Until: until, Err: err}
}

// Do waits for the request's turn, runs f and observes its error.
func (p *Pacer) Do(ctx context.Context, units int, f func() error) error {
	if err := p.Wait(ctx, units); err != nil {
		return err
	}
	return p.Observe(f())
}

// Paced is Do for a request with a result.
func Paced[T any](ctx context.Context, p *Pacer, units int, f func() (T, error)) (T, error) {
	var v T
	err := p.Do(ctx, units, func() error {
		var err error
		v, err = f()
		return err
	})
	return v, err
}

// Note describes a running cooldown for status lines, or "".
func (p *Pacer) Note() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.now().Before(p.until) {
		return ""
	}
	return fmt.Sprintf("Paused until %s because the provider asked Middlebird to slow down; this protects the account.", p.until.Local().Format("15:04"))
}
