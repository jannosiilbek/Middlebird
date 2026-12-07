package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// GET /v1/events is a Server-Sent Events stream that tells a client which
// domains changed, so it refetches only those. It is a transport endpoint
// like /v1/openapi.json, not an operation; MCP clients follow changes with
// the *_get_updates tools instead.
//
// Each event is {"domain": "<connector ID>", "kind": "changed"}, sent for
// the domains whose operations the caller may use. Event IDs are
// "<epoch>-<seq>"; a client that reconnects with a Last-Event-ID the hub no
// longer holds (a restart, or a long gap) gets {"domain": "*", "kind":
// "reset"}: refetch everything.

const (
	eventsHeartbeat = 25 * time.Second
	eventsKept      = 512
)

// eventsPoll is how often changes are read (shorter in tests).
var eventsPoll = 2 * time.Second

// Event is one change notification.
type Event struct {
	ID     string `json:"-"`
	Domain string `json:"domain"`
	Kind   string `json:"kind"`

	seq int64 // the number in ID
}

// hub polls the connectors that implement connector.Changer while at least
// one client listens, and fans their changes out.
type hub struct {
	reg   *connector.Registry
	epoch string

	mu     sync.Mutex
	seq    int64
	kept   []Event // the latest events, oldest first
	subs   map[chan Event]struct{}
	cancel context.CancelFunc
}

func newHub(reg *connector.Registry) *hub {
	return &hub{reg: reg, epoch: strconv.FormatInt(time.Now().UnixMilli(), 36), subs: map[chan Event]struct{}{}}
}

// subscribe returns a channel of events after lastID ("" for none) and
// the events since then that are still kept, or a reset when lastID is
// unknown.
func (h *hub) subscribe(lastID string) (chan Event, []Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan Event, 64)
	h.subs[ch] = struct{}{}
	if h.cancel == nil && h.reg != nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		go h.poll(ctx)
	}
	if lastID == "" {
		return ch, nil
	}
	epoch, n, _ := strings.Cut(lastID, "-")
	seq, err := strconv.ParseInt(n, 36, 64)
	oldest := h.seq + 1
	if len(h.kept) > 0 {
		oldest = h.kept[0].seq
	}
	if err != nil || epoch != h.epoch || seq > h.seq || seq < oldest-1 {
		return ch, []Event{h.next("*", "reset")}
	}
	var missed []Event
	for _, e := range h.kept {
		if e.seq > seq {
			missed = append(missed, e)
		}
	}
	return ch, missed
}

func (h *hub) unsubscribe(ch chan Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, ch)
	if len(h.subs) == 0 && h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
}

// next numbers an event; h.mu must be held.
func (h *hub) next(domain, kind string) Event {
	h.seq++
	return Event{ID: h.epoch + "-" + strconv.FormatInt(h.seq, 36), Domain: domain, Kind: kind, seq: h.seq}
}

func (h *hub) publish(domain string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.next(domain, "changed")
	h.kept = append(h.kept, e)
	if len(h.kept) > eventsKept {
		h.kept = h.kept[len(h.kept)-eventsKept:]
	}
	for ch := range h.subs {
		select {
		case ch <- e:
		default: // a stalled client misses it, and gets it from kept on reconnect
		}
	}
}

// poll reads every Changer's value each eventsPoll and publishes the
// domains whose value moved. The first read is the baseline; a connector
// that fails to answer keeps its last value.
func (h *hub) poll(ctx context.Context) {
	last := map[string]int64{}
	t := time.NewTicker(eventsPoll)
	defer t.Stop()
	for first := true; ; first = false {
		for _, c := range h.reg.All() {
			ch, ok := c.(connector.Changer)
			if !ok {
				continue
			}
			v, err := ch.Changes(ctx)
			if err != nil {
				continue
			}
			id := c.Manifest().ID
			if prev, seen := last[id]; seen && prev != v || !seen && !first {
				h.publish(id)
			}
			last[id] = v
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// eventsHandler serves GET /v1/events.
func (g *Gateway) eventsHandler(w http.ResponseWriter, req *http.Request) {
	caller := g.caller(sdkauth.TokenInfoFromContext(req.Context()))
	visible := g.domainsOf(caller)
	if len(visible) == 0 {
		writeError(w, &api.Error{Kind: api.KindDenied, Err: errors.New("this token may not use any operation, so it has no events to follow")})
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch, missed := g.events.subscribe(req.Header.Get("Last-Event-ID"))
	defer g.events.unsubscribe(ch)
	send := func(e Event) bool {
		if e.Domain != "*" && !visible[e.Domain] {
			return true
		}
		b, _ := json.Marshal(e)
		if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", e.ID, e.Kind, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// The retry hint, and an immediate flush so the client knows it is
	// connected.
	if _, err := fmt.Fprint(w, "retry: 3000\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	for _, e := range missed {
		if !send(e) {
			return
		}
	}
	beat := time.NewTicker(eventsHeartbeat)
	defer beat.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case e := <-ch:
			if !send(e) {
				return
			}
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}

// domainsOf is the connectors at least one of whose operations caller may
// use.
func (g *Gateway) domainsOf(caller api.Caller) map[string]bool {
	out := map[string]bool{}
	for _, r := range g.ops {
		if !out[r.owner] && g.allowsKey(caller, r.op.Name) {
			out[r.owner] = true
		}
	}
	return out
}
