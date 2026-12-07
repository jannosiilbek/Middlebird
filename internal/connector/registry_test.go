package connector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

type fake struct {
	id       string
	startErr error
	stopped  bool
}

func (f *fake) Manifest() Manifest                    { return Manifest{ID: f.id} }
func (f *fake) Start(context.Context, Env) error      { return f.startErr }
func (f *fake) Stop(context.Context) error            { f.stopped = true; return nil }
func (f *fake) Health(context.Context) Health         { return Health{Status: StatusOK} }
func (f *fake) Operations() []api.Operation           { return nil }
func (f *fake) Resources() []Resource                 { return nil }
func (f *fake) ResourceTemplates() []ResourceTemplate { return nil }

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	ok, bad := &fake{id: "ok"}, &fake{id: "bad", startErr: errors.New("boom")}
	for _, c := range []Connector{ok, bad} {
		if err := r.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Register(&fake{id: "ok"}); err == nil {
		t.Error("duplicate id accepted")
	}
	if err := r.Register(&fake{id: "Bad-ID"}); err == nil {
		t.Error("invalid id accepted")
	}

	ctx := context.Background()
	if err := r.StartAll(ctx, t.TempDir(), Env{}); err == nil {
		t.Error("StartAll should report the failing connector")
	}
	h := r.Health(ctx)
	if h["ok"].Status != StatusOK || h["bad"].Status != StatusDown {
		t.Errorf("health = %+v", h)
	}
	if err := r.StopAll(ctx); err != nil {
		t.Fatal(err)
	}
	if !ok.stopped || bad.stopped {
		t.Errorf("stopped: ok=%v bad=%v; only started connectors should be stopped", ok.stopped, bad.stopped)
	}
	if h := r.Health(ctx); h["ok"].Status != StatusDown {
		t.Errorf("health after stop = %+v", h["ok"])
	}
}

// waiter starts only once its peer has started, so StartAll must start
// connectors concurrently.
type waiter struct {
	fake
	peer chan struct{}
	mine chan struct{}
}

func (w *waiter) Start(ctx context.Context, _ Env) error {
	close(w.mine)
	select {
	case <-w.peer:
		return w.startErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestStartAllConcurrentOrderedErrors(t *testing.T) {
	a, b := make(chan struct{}), make(chan struct{})
	r := NewRegistry()
	first := &waiter{fake: fake{id: "first", startErr: errors.New("one")}, peer: b, mine: a}
	second := &waiter{fake: fake{id: "second", startErr: errors.New("two")}, peer: a, mine: b}
	for _, c := range []Connector{first, second} {
		if err := r.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := r.StartAll(ctx, t.TempDir(), Env{})
	if err == nil || err.Error() != "start first: one\nstart second: two" {
		t.Errorf("StartAll = %v", err)
	}
}
