package messaging

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestStateOpenFailureReleasesIndexAndLock(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "connectors", "state-test")
	cfg := &NetworkConfig{Network: "state-test"}
	write := &WriteConfig{}
	failure := errors.New("state unavailable")
	open := func(context.Context, string) (*int, error) { return nil, failure }
	_, _, _, err := OpenConnectorState(ctx, dir, cfg, write, errors.New("locked"), "state.db", open)
	if !errors.Is(err, failure) {
		t.Fatalf("open: %v", err)
	}
	if _, ok := Networks.Lookup(cfg.Network); ok {
		t.Fatal("failed connector remained registered")
	}
	retry := func(_ context.Context, path string) (*int, error) {
		if path != filepath.Join(dir, "state.db") {
			t.Fatalf("unexpected state path %s", path)
		}
		return new(int), nil
	}
	lock, store, state, err := OpenConnectorState(ctx, dir, cfg, write, errors.New("locked"), "state.db", retry)
	if err != nil {
		t.Fatal(err)
	}
	defer Release(cfg, write, lock, store)
	if state == nil {
		t.Fatal("missing provider state")
	}
}

func TestStopHistoryJoinsBeforeProviderClose(t *testing.T) {
	var cfg NetworkConfig
	done := make(chan struct{})
	cfg.history.Go(t.Context(), func(ctx context.Context) {
		<-ctx.Done()
		close(done)
	})
	cfg.StopHistory()
	select {
	case <-done:
	default:
		t.Fatal("backfill still running during provider cleanup")
	}
	cfg.StopHistory()
}
