package gateway

import (
	"bufio"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors/echo"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// changingEcho is the echo connector with a change counter.
type changingEcho struct {
	*echo.Connector
	n atomic.Int64
}

func (c *changingEcho) Changes(context.Context) (int64, error) { return c.n.Load(), nil }

func TestEvents(t *testing.T) {
	eventsPoll = 20 * time.Millisecond
	reg := connector.NewRegistry()
	c := &changingEcho{Connector: echo.New()}
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := tokens.Create("ui", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	none, _, err := tokens.Create("none", []string{"todo:read"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Registry: reg, Tokens: tokens.Verifier(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// listen reads events until it has n of them.
	listen := func(lastID string, n int, change func()) []string {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content type %q", ct)
		}
		var got []string
		data := 0
		sc := bufio.NewScanner(resp.Body)
		for data < n && sc.Scan() {
			line := sc.Text()
			switch {
			case line == "retry: 3000":
				time.Sleep(3 * eventsPoll) // the baseline is read
				change()
			case strings.HasPrefix(line, "id: "):
				got = append(got, strings.TrimPrefix(line, "id: "))
			case strings.HasPrefix(line, "data: "):
				got[len(got)-1] += " " + strings.TrimPrefix(line, "data: ")
				data++
			}
		}
		return got
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+none)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a token for no connector here: %d", resp.StatusCode)
	}

	got := listen("", 1, func() { c.n.Add(1) })
	if len(got) != 1 || !strings.HasSuffix(got[0], ` {"domain":"echo","kind":"changed"}`) {
		t.Fatalf("events = %q", got)
	}
	first, _, _ := strings.Cut(got[0], " ")

	// Resuming from before the event replays it; an unknown ID resets.
	got = listen(strings.Replace(first, "-1", "-0", 1), 1, func() {})
	if len(got) != 1 || !strings.HasPrefix(got[0], first+" ") {
		t.Fatalf("resume = %q", got)
	}
	got = listen("other-1", 1, func() {})
	if len(got) != 1 || !strings.HasSuffix(got[0], ` {"domain":"*","kind":"reset"}`) {
		t.Fatalf("reset = %q", got)
	}
}
