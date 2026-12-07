package connector

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errSlowDown = errors.New("429")

func testPace() Pace {
	return Pace{Cooldown: time.Minute, MaxCooldown: 3 * time.Minute, Limited: func(err error) (bool, time.Duration) {
		var d interface{ After() time.Duration }
		if errors.As(err, &d) {
			return true, d.After()
		}
		return errors.Is(err, errSlowDown), 0
	}}
}

type retryAfter time.Duration

func (r retryAfter) Error() string        { return "flood wait" }
func (r retryAfter) After() time.Duration { return time.Duration(r) }

func fakeClock(p *Pacer) *time.Time {
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	p.nowFunc = func() time.Time { return now }
	return &now
}

func TestPacerCooldownDoublesAndResets(t *testing.T) {
	p := testPace().NewPacer("net", nil)
	now := fakeClock(p)
	expect := func(want time.Duration) {
		t.Helper()
		l, ok := AsLimited(p.Observe(errSlowDown))
		if !ok {
			t.Fatal("a rate-limit signal did not come back as *Limited")
		}
		if got := l.Until.Sub(*now); got != want {
			t.Errorf("cooldown = %s, want %s", got, want)
		}
		if !errors.Is(l, errSlowDown) {
			t.Error("*Limited does not wrap the provider's error")
		}
	}
	expect(time.Minute)
	// Concurrent requests of the same burst do not stretch it.
	expect(time.Minute)
	*now = now.Add(time.Minute)
	expect(2 * time.Minute)
	*now = now.Add(2 * time.Minute)
	expect(3 * time.Minute) // MaxCooldown
	if err := p.Wait(context.Background(), 1); err == nil {
		t.Fatal("Wait went ahead during a cooldown longer than a minute")
	} else if _, ok := AsLimited(err); !ok {
		t.Fatalf("Wait = %v, want *Limited", err)
	}
	if p.Note() == "" {
		t.Error("no status note during a cooldown")
	}
	*now = now.Add(3 * time.Minute)
	if err := p.Observe(nil); err != nil {
		t.Fatal(err)
	}
	expect(time.Minute) // a success started it over
}

func TestPacerHonoursProviderWait(t *testing.T) {
	p := testPace().NewPacer("net", nil)
	now := fakeClock(p)
	l, ok := AsLimited(p.Observe(retryAfter(17 * time.Minute)))
	if !ok || l.Until.Sub(*now) != 17*time.Minute {
		t.Fatalf("got %v, want a 17 minute cooldown as the provider asked", l)
	}
}

func TestPacerWaitsOutShortCooldowns(t *testing.T) {
	p := testPace().NewPacer("net", nil)
	_ = p.Observe(retryAfter(50 * time.Millisecond)) // below the one second floor
	start := time.Now()
	if err := p.Wait(context.Background(), 1); err != nil {
		t.Fatalf("Wait = %v, want it to sit out a short cooldown", err)
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Errorf("Wait returned after %s, before the cooldown ended", d)
	}
}

func TestPacerSpacesRequests(t *testing.T) {
	p := Pace{Every: 40 * time.Millisecond, Jitter: 0.5}.NewPacer("net", nil)
	start := time.Now()
	for range 3 {
		if err := p.Do(context.Background(), 1, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 80*time.Millisecond {
		t.Errorf("3 requests took %s, want at least 2 gaps of 40ms", d)
	}
}

func TestPacerPassesOtherErrors(t *testing.T) {
	p := testPace().NewPacer("net", nil)
	boom := errors.New("boom")
	if err := p.Observe(boom); err != boom { //nolint:errorlint // must be the same error
		t.Errorf("Observe(boom) = %v", err)
	}
	var nilPacer *Pacer
	if err := nilPacer.Do(context.Background(), 1, func() error { return boom }); err != boom { //nolint:errorlint // must be the same error
		t.Errorf("nil Pacer changed the error: %v", err)
	}
	if limited, ok := SleepOut(context.Background(), boom); limited || !ok {
		t.Error("SleepOut treated an ordinary error as a rate limit")
	}
}
