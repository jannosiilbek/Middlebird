package clock

import (
	"slices"
	"sync"
	"time"
)

// Manual is a clock that moves only when told to (sim mode and tests).
// Waits due at or before the current time fire at once; later ones fire as
// Step or AdvanceTo pass them, in time order.
type Manual struct {
	mu     sync.Mutex
	now    time.Time
	timers []*manualTimer
	// fired are the waits fired whose waiter may not have taken the
	// time yet (see Delivered).
	fired []*manualTimer
}

type manualTimer struct {
	at      time.Time
	period  time.Duration // > 0 for tickers
	ch      chan time.Time
	stopped bool
}

// NewManual returns a manual clock showing start.
func NewManual(start time.Time) *Manual { return &Manual{now: start} }

// Now implements Clock.
func (m *Manual) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

// After implements Clock.
func (m *Manual) After(d time.Duration) <-chan time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &manualTimer{at: m.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		t.ch <- m.now
		return t.ch
	}
	m.timers = append(m.timers, t)
	return t.ch
}

// NewTicker implements Clock.
func (m *Manual) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive ticker interval")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &manualTimer{at: m.now.Add(d), period: d, ch: make(chan time.Time, 1)}
	m.timers = append(m.timers, t)
	return manualTicker{m, t}
}

type manualTicker struct {
	m *Manual
	t *manualTimer
}

func (t manualTicker) C() <-chan time.Time { return t.t.ch }

func (t manualTicker) Stop() {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	t.t.stopped = true
	t.m.timers = slices.DeleteFunc(t.m.timers, func(x *manualTimer) bool { return x == t.t })
}

// Next returns when the earliest pending wait fires; false when none is
// pending.
func (m *Manual) Next() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.timers) == 0 {
		return time.Time{}, false
	}
	next := m.timers[0].at
	for _, t := range m.timers[1:] {
		if t.at.Before(next) {
			next = t.at
		}
	}
	return next, true
}

// Step moves the clock to the earliest pending wait, if it is not after
// limit, and fires every wait due then. It reports whether it moved.
func (m *Manual) Step(limit time.Time) bool {
	next, ok := m.Next()
	if !ok || next.After(limit) {
		return false
	}
	m.fire(next)
	return true
}

// AdvanceTo moves the clock to t, firing every wait due on the way in
// time order. A t in the past does nothing.
func (m *Manual) AdvanceTo(t time.Time) {
	for m.Step(t) {
	}
	m.mu.Lock()
	if t.After(m.now) {
		m.now = t
	}
	m.mu.Unlock()
}

// Advance moves the clock forward by d (see AdvanceTo).
func (m *Manual) Advance(d time.Duration) { m.AdvanceTo(m.Now().Add(d)) }

// fire sets the clock to at and fires the waits due then.
func (m *Manual) fire(at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if at.After(m.now) {
		m.now = at
	}
	kept := m.timers[:0]
	for _, t := range m.timers {
		if t.at.After(m.now) {
			kept = append(kept, t)
			continue
		}
		select {
		case t.ch <- m.now:
			m.fired = append(m.fired, t)
		default: // a ticker whose last tick was not taken yet drops this one
		}
		if t.period > 0 && !t.stopped {
			t.at = m.now.Add(t.period)
			kept = append(kept, t)
		}
	}
	clear(m.timers[len(kept):])
	m.timers = kept
}

// Delivered reports whether every wait fired so far was taken by its
// waiter (a stopped ticker's is not waited for): the goroutines it woke
// run. A wait its waiter gave up on (a select that took another case)
// is never taken, so callers bound how long they wait for this.
func (m *Manual) Delivered() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fired = slices.DeleteFunc(m.fired, func(t *manualTimer) bool { return t.stopped || len(t.ch) == 0 })
	return len(m.fired) == 0
}

// Forget drops the fired waits not taken yet from Delivered's count: the
// waiters that gave up on them.
func (m *Manual) Forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.fired)
	m.fired = m.fired[:0]
}

// Pending is how many waits are pending.
func (m *Manual) Pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.timers)
}
