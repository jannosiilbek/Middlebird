package connector

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"
)

func TestClip(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 5, "hello"},
		{"hello", 4, "hell…"},
		{"äöü", 2, "äö…"},
		{"", 0, ""},
	} {
		if got := Clip(c.in, c.n); got != c.want {
			t.Errorf("Clip(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
	if got := ClipTrim("  ab cd  ", 3); got != "ab…" {
		t.Errorf("ClipTrim = %q", got)
	}
	if got := ClipTrim("  ab  ", 3); got != "ab" {
		t.Errorf("ClipTrim short = %q", got)
	}
}

func TestSummary(t *testing.T) {
	if got := Summary(2, "task", ""); got != "2 task(s).\n" {
		t.Errorf("Summary = %q", got)
	}
	if got := Summary(1, "event", "abc"); got != "1 event(s); more available, pass cursor abc.\n" {
		t.Errorf("Summary next = %q", got)
	}
	if got := UpdatesSummary(3, "c9", true); got != "3 update(s). Next cursor: c9 (more waiting; call again)\n" {
		t.Errorf("UpdatesSummary = %q", got)
	}
}

func TestJSONResource(t *testing.T) {
	r, err := JSONResource("middlebird://x/y", map[string]int{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	c := r.Contents[0]
	var v map[string]int
	if c.URI != "middlebird://x/y" || c.MIMEType != "application/json" || json.Unmarshal([]byte(c.Text), &v) != nil || v["a"] != 1 || c.Text != "{\n  \"a\": 1\n}" {
		t.Errorf("JSONResource = %+v", c)
	}
}

func TestBackoff(t *testing.T) {
	b := Backoff{First: 10 * time.Second, Max: 35 * time.Second, ResetAfter: time.Minute}
	var got []time.Duration
	for range 4 {
		got = append(got, b.Next())
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 35 * time.Second, 35 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delays = %v, want %v", got, want)
		}
	}
	b.Up(time.Now())
	if b.Delay() != 35*time.Second {
		t.Errorf("short uptime reset the delay")
	}
	b.Up(time.Now().Add(-2 * time.Minute))
	if b.Delay() != 10*time.Second {
		t.Errorf("long uptime did not reset the delay: %v", b.Delay())
	}
	b.Next()
	b.Reset()
	if b.Delay() != 10*time.Second {
		t.Errorf("Reset: %v", b.Delay())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if b.Wait(ctx) {
		t.Error("Wait on a cancelled context returned true")
	}
}

func TestBackoffRetry(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	b := Backoff{First: time.Millisecond, Max: time.Second}
	// A rate-limit pause is waited out without growing the backoff.
	limited := &Limited{Account: "x", Until: time.Now().Add(time.Millisecond), Err: errors.New("slow down")}
	if !b.Retry(context.Background(), nil, time.Now(), limited, log, "x") {
		t.Fatal("Retry through a pause returned false")
	}
	if b.Delay() != time.Millisecond {
		t.Errorf("a pause grew the backoff: %v", b.Delay())
	}
	if !b.Retry(context.Background(), nil, time.Now(), errors.New("gone"), log, "x") {
		t.Fatal("Retry returned false")
	}
	if b.Delay() != 2*time.Millisecond {
		t.Errorf("a failure did not grow the backoff: %v", b.Delay())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if b.Retry(ctx, nil, time.Now(), errors.New("gone"), log, "x") {
		t.Error("Retry on a cancelled context returned true")
	}
}
