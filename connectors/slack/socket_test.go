package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	sdk "github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

// Exercise the SDK's real Socket Mode handshake and reconnect. Both connections
// deliver the same event, just as when Slack loses an acknowledgement.
func TestSocketReconnectCommitsBeforeAck(t *testing.T) {
	c, _, ws := fixture(t)
	c.log = slog.Default()
	w := ws[0]
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var sessions atomic.Int32
	results := make(chan error, 2)
	handler := func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps.connections.open":
			if r.Header.Get("Authorization") != "Bearer xapp-test" {
				t.Error("socket handshake used incorrect token")
			}
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "url": "ws://" + r.Host + "/stream"})
		case "/stream":
			conn, err := websocket.Accept(rw, r, &websocket.AcceptOptions{OriginPatterns: []string{"api.slack.com"}})
			if err != nil {
				results <- err
				return
			}
			defer func() { _ = conn.CloseNow() }()
			n := sessions.Add(1)
			if n > 2 {
				return
			}
			if err := wsjson.Write(ctx, conn, map[string]any{"type": "hello", "num_connections": 1}); err != nil {
				results <- err
				return
			}
			const event = `{"type":"event_callback","team_id":"T1","api_app_id":"A1","event_id":"Ev1","event_time":1760000000,"authorizations":[{"team_id":"T1","user_id":"U1","is_bot":false}],"event":{"type":"message","channel":"C1","user":"U2","text":"fixture","ts":"1760000000.000123"}}`
			id := fmt.Sprintf("envelope-%d", n)
			err = wsjson.Write(ctx, conn, map[string]any{"type": "events_api", "envelope_id": id, "payload": json.RawMessage(event)})
			if err != nil {
				results <- err
				return
			}
			var ack struct {
				ID string `json:"envelope_id"`
			}
			if err = wsjson.Read(ctx, conn, &ack); err == nil && ack.ID != id {
				err = fmt.Errorf("wrong acknowledgement %s", ack.ID)
			}
			if err == nil {
				_, err = c.net.Store.NextLiveArrival(ctx, 0, 100, messaging.ArrivalFilter{Account: w.account(), Owner: w.handle()})
			}
			results <- err
			if n == 2 {
				<-ctx.Done()
			}
		default:
			http.NotFound(rw, r)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()
	cl := socketmode.New(sdk.New("", sdk.OptionAppLevelToken("xapp-test"), sdk.OptionAPIURL(srv.URL+"/"), sdk.OptionHTTPClient(srv.Client())))
	done := make(chan struct{})
	go func() { defer close(done); c.listen(ctx, cl) }()
	defer func() { cancel(); <-done }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			check(t, err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for a committed Slack acknowledgement")
		}
	}
	f := messaging.ArrivalFilter{Account: w.account(), Owner: w.handle()}
	first, err := c.net.Store.NextLiveArrival(ctx, 0, 100, f)
	check(t, err)
	if _, err = c.net.Store.NextLiveArrival(ctx, first.Sequence, 100, f); err == nil {
		t.Fatal("duplicate arrival after reconnect")
	}
}
