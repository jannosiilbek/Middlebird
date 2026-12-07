package connector

import "context"

// Background runs one goroutine until Stop. The zero value is ready to use.
// It is not safe for concurrent Go and Stop calls; owners call them from
// their own Start and Stop.
type Background struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Go runs run in a new goroutine with a context derived from parent, which
// Stop cancels.
func (b *Background) Go(parent context.Context, run func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(parent) //nolint:gosec // cancelled in Stop
	b.cancel, b.done = cancel, make(chan struct{})
	go func() {
		defer close(b.done)
		run(ctx)
	}()
}

// Stop cancels the goroutine and waits for it to return. It does nothing
// when nothing runs, so it can be called more than once.
func (b *Background) Stop() {
	if b.cancel == nil {
		return
	}
	b.cancel()
	<-b.done
	b.cancel, b.done = nil, nil
}
