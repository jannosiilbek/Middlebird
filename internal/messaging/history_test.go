package messaging

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// fakeHistory has older batches per conversation; Backfill hands one out
// per call and fails for the conversations in fail.
type fakeHistory struct {
	left    map[string]int
	fail    map[string]bool
	limited map[string]bool // the network asks to slow down
	calls   []string
}

func (f *fakeHistory) backfill(_ context.Context, id string) (int, error) {
	f.calls = append(f.calls, id)
	if f.fail[id] {
		return 0, errors.New("boom")
	}
	if f.limited[id] {
		return 0, &connector.Limited{Account: "net", Until: time.Now().Add(time.Hour), Err: errors.New("429")}
	}
	if f.left[id] == 0 {
		return 0, nil
	}
	f.left[id]--
	return 10, nil
}

func historyNet(t *testing.T, f *fakeHistory, ids ...string) *NetworkConfig {
	t.Helper()
	s := newStore(t)
	for i, id := range ids {
		mustPut(t, s, msg(id, "m", i, "hi"), Direct) // later ids are more recent
	}
	return &NetworkConfig{Network: "net", Title: "Net", Store: s, Backfill: f.backfill,
		Status: func(context.Context) AccountStatus {
			return AccountStatus{State: sources.AccountOK, SyncComplete: true}
		}}
}

func TestHistoryPassFetchesEverything(t *testing.T) {
	f := &fakeHistory{left: map[string]int{"net:a": 2, "net:b": 0, "net:c": 1}}
	c := historyNet(t, f, "net:a", "net:b", "net:c")
	if err := c.historyPass(context.Background(), slog.Default(), map[string]int{}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(f.calls, " "), "net:c net:c net:b net:a net:a net:a"; got != want {
		t.Errorf("calls = %q, want %q (most recent conversation first, each until complete)", got, want)
	}
}

func TestHistoryPassSkipsAndStopsOnFailures(t *testing.T) {
	f := &fakeHistory{left: map[string]int{}, fail: map[string]bool{"net:b": true}}
	c := historyNet(t, f, "net:a", "net:b", "net:c")
	if err := c.historyPass(context.Background(), slog.Default(), map[string]int{}); err != nil {
		t.Fatalf("one failing conversation ended the pass: %v", err)
	}
	if len(f.calls) != 3 {
		t.Errorf("calls = %v, want every conversation tried", f.calls)
	}

	f = &fakeHistory{left: map[string]int{}, fail: map[string]bool{"net:a": true, "net:b": true, "net:c": true, "net:d": true}}
	c = historyNet(t, f, "net:a", "net:b", "net:c", "net:d")
	if err := c.historyPass(context.Background(), slog.Default(), map[string]int{}); err == nil || len(f.calls) != historyMaxFailures {
		t.Errorf("err = %v after %d calls, want the pass to end after %d failures in a row", err, len(f.calls), historyMaxFailures)
	}
}

func TestHistoryGivesUpOnAConversation(t *testing.T) {
	f := &fakeHistory{left: map[string]int{}, fail: map[string]bool{"net:b": true}}
	c := historyNet(t, f, "net:a", "net:b", "net:c")
	failed := map[string]int{}
	for range historyGiveUp + 2 {
		if err := c.historyPass(context.Background(), slog.Default(), failed); err != nil {
			t.Fatal(err)
		}
	}
	tries := 0
	for _, id := range f.calls {
		if id == "net:b" {
			tries++
		}
	}
	if tries != historyGiveUp {
		t.Errorf("net:b tried %d times, want %d passes and then no more", tries, historyGiveUp)
	}
}

func TestHistoryWaitsForLiveAccount(t *testing.T) {
	f := &fakeHistory{left: map[string]int{"net:a": 1}}
	c := historyNet(t, f, "net:a")
	c.Status = func(context.Context) AccountStatus { return AccountStatus{State: sources.AccountOK} } // initial sync running
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.awaitLive(ctx) {
		t.Error("awaitLive returned true before the initial sync finished")
	}
	if len(f.calls) != 0 {
		t.Errorf("Backfill called before the account was live: %v", f.calls)
	}
}

func TestReadingAsksTheRunnerAndNeverFetches(t *testing.T) {
	f := &fakeHistory{left: map[string]int{"net:a": 1, "net:b": 1, "net:c": 1}}
	c := historyNet(t, f, "net:a", "net:b", "net:c")
	if _, err := c.messages(context.Background(), MessagesRequest{ConversationID: "net:a"}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("reading fetched history itself: %v", f.calls)
	}
	// The pass serves the read's conversation between its own batches.
	if err := c.historyPass(context.Background(), slog.Default(), map[string]int{}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(f.calls, " "), "net:c net:a net:a net:c net:b net:b net:a"; got != want {
		t.Errorf("calls = %q, want %q (net:a right after the first batch)", got, want)
	}
}

func TestHistoryPausesWhenTheNetworkAsks(t *testing.T) {
	f := &fakeHistory{left: map[string]int{}, limited: map[string]bool{"net:c": true}}
	c := historyNet(t, f, "net:a", "net:b", "net:c")
	failed := map[string]int{}
	err := c.historyPass(context.Background(), slog.Default(), failed)
	if !isLimited(err) {
		t.Fatalf("pass = %v, want it to end with the network's pause", err)
	}
	if len(f.calls) != 1 || len(failed) != 0 {
		t.Errorf("calls = %v, failed = %v: want the pass to stop at once without blaming the conversation", f.calls, failed)
	}
}
