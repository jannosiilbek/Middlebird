package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

var idRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// ValidID reports whether id can name a connector and its MCP endpoint.
func ValidID(id string) bool { return idRE.MatchString(id) }

// Registry holds connectors and supervises their lifecycle.
type Registry struct {
	mu         sync.Mutex
	connectors []Connector
	started    map[string]bool
	startErr   map[string]error
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{started: map[string]bool{}, startErr: map[string]error{}}
}

// Register adds c. IDs must be unique, lowercase and alphanumeric.
func (r *Registry) Register(c Connector) error {
	id := c.Manifest().ID
	if !ValidID(id) {
		return fmt.Errorf("invalid connector id %q", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.connectors {
		if existing.Manifest().ID == id {
			return fmt.Errorf("connector %q already registered", id)
		}
	}
	r.connectors = append(r.connectors, c)
	return nil
}

// All returns the registered connectors in registration order.
func (r *Registry) All() []Connector {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Connector(nil), r.connectors...)
}

// StartAll starts every connector, concurrently: they are independent,
// and a slow one (a Keychain prompt, a network handshake) does not hold up
// the others. A connector that fails to start is reported as down but does
// not prevent the others from starting; the errors are joined in
// registration order. Each connector gets the data directory
// <dataDir>/connectors/<id>, base's Logger (slog.Default when nil) scoped
// to it, and base's Secrets (the Keychain when nil).
func (r *Registry) StartAll(ctx context.Context, dataDir string, base Env) error {
	if base.Logger == nil {
		base.Logger = slog.Default()
	}
	if base.Secrets == nil {
		base.Secrets = secrets.NewKeychainAt(dataDir)
	}
	cs := r.All()
	errs := make([]error, len(cs))
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Go(func() {
			id := c.Manifest().ID
			env := base
			env.DataDir = DataDir(dataDir, id)
			env.Logger = base.Logger.With("connector", id)
			err := os.MkdirAll(env.DataDir, 0o700)
			if err == nil {
				err = c.Start(ctx, env)
			}
			r.mu.Lock()
			r.started[id] = err == nil
			r.startErr[id] = err
			r.mu.Unlock()
			if err != nil {
				errs[i] = fmt.Errorf("start %s: %w", id, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// DataDir is the private data directory of connector id under the Middlebird
// data dir.
func DataDir(dataDir, id string) string { return filepath.Join(dataDir, "connectors", id) }

// StopAll stops started connectors in reverse order.
func (r *Registry) StopAll(ctx context.Context) error {
	cs := r.All()
	var errs []error
	for i := len(cs) - 1; i >= 0; i-- {
		id := cs[i].Manifest().ID
		r.mu.Lock()
		started := r.started[id]
		r.started[id] = false
		r.mu.Unlock()
		if !started {
			continue
		}
		if err := cs[i].Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// HealthTimeout bounds one Registry.Health call.
const HealthTimeout = 5 * time.Second

// Health reports every connector's health, keyed by ID, within
// HealthTimeout.
func (r *Registry) Health(ctx context.Context) map[string]Health {
	ctx, cancel := context.WithTimeout(ctx, HealthTimeout)
	defer cancel()
	out := map[string]Health{}
	for _, c := range r.All() {
		id := c.Manifest().ID
		r.mu.Lock()
		started, err := r.started[id], r.startErr[id]
		r.mu.Unlock()
		switch {
		case err != nil:
			out[id] = Health{Status: StatusDown, Detail: err.Error()}
		case !started:
			out[id] = Health{Status: StatusDown, Detail: "not started"}
		default:
			out[id] = c.Health(ctx)
		}
	}
	return out
}

// Overall is StatusOK when every connector in hs is ok, else
// StatusDegraded.
func Overall(hs map[string]Health) HealthStatus {
	for _, h := range hs {
		if h.Status != StatusOK {
			return StatusDegraded
		}
	}
	return StatusOK
}
