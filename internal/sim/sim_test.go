package sim

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors/echo"
	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

func newSim(t *testing.T, world string) *Sim {
	t.Helper()
	w, err := ParseWorld([]byte(world))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(w)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFaults(t *testing.T) {
	s := newSim(t, "me: {gmail: {work: me@w.example}, networks: [whatsapp]}")
	if err := s.AddFault(Fault{Target: "whatsapp", Op: "send", Count: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFault(Fault{Target: "gtasks:work", Message: "down"}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, true, false} {
		if err := s.fault("whatsapp", "send"); (err != nil) != want {
			t.Errorf("send %d: %v", i+1, err)
		}
	}
	if err := s.fault("whatsapp", "update"); err != nil {
		t.Errorf("update failed by a send fault: %v", err)
	}
	for range 3 {
		if err := s.fault("gtasks:work", "sync"); err == nil || !strings.HasPrefix(err.Error(), "down") {
			t.Errorf("a fault without count stopped: %v", err)
		}
	}
	s.ClearFaults("whatsapp")
	if err := s.fault("gtasks:work", "sync"); err == nil {
		t.Error("clearing whatsapp's faults cleared gtasks:work's")
	}
	s.ClearFaults("")
	if err := s.fault("gtasks:work", "sync"); err != nil {
		t.Errorf("after ClearFaults: %v", err)
	}
	// A Google fault fails as Google does, so Middlebird's own error handling runs.
	kinds := map[string]func(error) bool{
		googlefake.AuthRevoked:  google.IsAuthError,
		googlefake.ScopeMissing: google.IsScopeError,
		googlefake.NotFound:     google.IsNotFound,
		googlefake.Unavailable:  google.Retryable,
		googlefake.RateLimited: func(err error) bool {
			ok, after := google.RateLimited(err)
			return ok && after == googlefake.RetryAfter*time.Second
		},
	}
	for kind, is := range kinds {
		if err := s.AddFault(Fault{Target: "gmail:work", Op: "sync", Kind: kind, Count: 1}); err != nil {
			t.Fatal(err)
		}
		if err := s.fault("gmail:work", "sync"); !is(err) {
			t.Errorf("%s fault: %v is not one", kind, err)
		}
	}
	for _, f := range []Fault{{Target: "telegram"}, {Target: "gcal:home"}, {Target: "whatsapp", Op: "sync"}, {Target: "gmail:work", Op: "delete"},
		{Target: "gcontacts:work", Op: "update"}, {Target: "whatsapp", Kind: googlefake.AuthRevoked}, {Target: "gtasks:work", Kind: "boom"}, {Target: "whatsapp", Count: -1}} {
		if err := s.AddFault(f); err == nil {
			t.Errorf("AddFault(%+v) worked", f)
		}
	}
}

func TestGoogleAccounts(t *testing.T) {
	s := newSim(t, `
me: {gmail: {work: me@w.example}}
people: {ann: {name: Ann Example, email: ann@x.example, contact: [work]}}
tasks: [{title: Pay, list: Home}]
events: [{title: Lunch, start: +3h, with: [ann]}]
`)
	ctx := context.Background()
	a := s.google["work"]
	lists, err := a.tasks.Lists(ctx)
	if err != nil || len(lists) != 2 || lists[1].Title != "Home" {
		t.Fatalf("lists = %v, %v", lists, err)
	}
	tasks, _ := a.tasks.Tasks(ctx, lists[1].Id, "")
	if len(tasks) != 1 || tasks[0].Title != "Pay" {
		t.Errorf("tasks = %v", tasks)
	}
	events, _ := a.cal.Events(ctx, "me@w.example", "", "", "")
	if len(events) != 1 || events[0].Attendees[0].Email != "ann@x.example" {
		t.Errorf("events = %v", events)
	}
	if cs, _ := a.contacts.Contacts(ctx); len(cs) != 1 || cs[0].Names[0].DisplayName != "Ann Example" {
		t.Errorf("contacts = %v", cs)
	}

	// Middlebird's writes are effects; faults fail them first.
	_ = s.AddFault(Fault{Target: "gtasks:work", Op: "update", Count: 1})
	if _, err := a.tasks.Insert(ctx, lists[0].Id, "", tasks[0]); err == nil {
		t.Error("a write past a fault worked")
	}
	if _, err := a.tasks.Insert(ctx, lists[0].Id, "", tasks[0]); err != nil {
		t.Fatal(err)
	}
	_ = a.cal.Delete(ctx, "me@w.example", events[0].Id, "all")
	es := s.Effects()
	if len(es) != 2 || es[0].On != "gtasks:work" || es[0].Kind != EffectCreate || es[0].Text != "Pay" || es[1].On != "gcal:work" || es[1].Kind != EffectDelete || es[1].Text != "Lunch" {
		t.Errorf("effects = %+v", es)
	}
}

func TestSettle(t *testing.T) {
	s := newSim(t, "{}")
	var n atomic.Int64
	var busy atomic.Bool
	s.Watch(func(context.Context) (string, bool) { return strconv.FormatInt(n.Load(), 10), busy.Load() })
	// A background loop that works on every tick, as Middlebird's pollers do.
	tick := s.Clock.NewTicker(time.Minute)
	defer tick.Stop()
	done := make(chan struct{})
	defer close(done)
	worked := make(chan struct{}, 10)
	go func() {
		for {
			select {
			case <-tick.C():
				n.Add(1)
				worked <- struct{}{}
			case <-done:
				return
			}
		}
	}()
	until := s.World.Now.Add(3*time.Minute + 30*time.Second)
	if err := s.Settle(context.Background(), until); err != nil {
		t.Fatal(err)
	}
	if !s.Clock.Now().Equal(until) || len(worked) != 3 {
		t.Errorf("settled at %s after %d ticks", s.Clock.Now(), len(worked))
	}

	// Work that changes nothing for longer than Quiet still holds Settle
	// while Middlebird says it is busy.
	busy.Store(true)
	go func() {
		time.Sleep(4 * Quiet)
		n.Add(1)
		busy.Store(false)
	}()
	if err := s.Settle(context.Background(), until); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 4 {
		t.Error("settled while Middlebird was busy")
	}
}

func TestWire(t *testing.T) {
	s := newSim(t, "{}")
	if got := s.Wire(echo.New()); got.Manifest().ID != "echo" {
		t.Errorf("an internal connector was replaced: %v", got.Manifest())
	}
	defer func() {
		if recover() == nil {
			t.Error("an unsimulated connector that reaches out was wired")
		}
	}()
	s.Wire(outside{})
}

// outside is a connector that reaches the outside world.
type outside struct{ connector.SourceOnly }

func (outside) Manifest() connector.Manifest               { return connector.Manifest{ID: "outside"} }
func (outside) Start(context.Context, connector.Env) error { return nil }
func (outside) Stop(context.Context) error                 { return nil }
func (outside) Health(context.Context) connector.Health    { return connector.Health{} }

func TestPrepareHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "sim")
	if err := PrepareHome(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, config.SimMarker)); err != nil {
		t.Errorf("no marker: %v", err)
	}
	if err := PrepareHome(home); err == nil {
		t.Error("a home that is not empty was taken")
	}
	if err := PrepareHome(""); err == nil {
		t.Error("an empty home path was taken")
	}
	if def, err := config.DefaultHome(); err == nil {
		if err := PrepareHome(def); err == nil || !strings.Contains(err.Error(), "default") {
			t.Errorf("the default home was taken: %v", err)
		}
	}
}
