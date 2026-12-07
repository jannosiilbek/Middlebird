// Package clock is the time Middlebird's own logic runs on. Live, it is the
// system clock; in sim mode (see package sim) it is a manual clock that only
// moves when a test moves it, so schedules, snoozes and "the last 30 days"
// are deterministic.
//
// The clock is process-wide and set once, before anything starts (Use).
// Vendor glue inside live connectors keeps using package time: sim mode
// never runs it.
package clock

import (
	"context"
	"sync/atomic"
	"time"
)

// Clock tells the time and waits.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives the time once d has passed.
	After(d time.Duration) <-chan time.Time
	// NewTicker returns a ticker that ticks every d.
	NewTicker(d time.Duration) Ticker
}

// Ticker delivers ticks on C until Stop.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// System is the system clock.
type System struct{}

// Now implements Clock.
func (System) Now() time.Time { return time.Now() }

// After implements Clock.
func (System) After(d time.Duration) <-chan time.Time { return time.After(d) }

// NewTicker implements Clock.
func (System) NewTicker(d time.Duration) Ticker { return systemTicker{time.NewTicker(d)} }

type systemTicker struct{ t *time.Ticker }

func (t systemTicker) C() <-chan time.Time { return t.t.C }
func (t systemTicker) Stop()               { t.t.Stop() }

var current atomic.Pointer[holder]

type holder struct{ c Clock }

func init() { current.Store(&holder{System{}}) }

// Use makes c the process's clock. Call it once at start-up, before any
// connector starts.
func Use(c Clock) { current.Store(&holder{c}) }

// Get returns the process's clock.
func Get() Clock { return current.Load().c }

// Now is the current time on the process's clock.
func Now() time.Time { return Get().Now() }

// Since is the time elapsed since t on the process's clock.
func Since(t time.Time) time.Duration { return Now().Sub(t) }

// Until is the duration until t on the process's clock.
func Until(t time.Time) time.Duration { return t.Sub(Now()) }

// After waits for d on the process's clock.
func After(d time.Duration) <-chan time.Time { return Get().After(d) }

// NewTicker ticks every d on the process's clock.
func NewTicker(d time.Duration) Ticker { return Get().NewTicker(d) }

// Sleep waits for d on the process's clock and reports whether it did:
// false when ctx ended first.
func Sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-After(d):
		return true
	}
}
