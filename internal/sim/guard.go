package sim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/config"
)

// PrepareHome makes home the simulation's Middlebird home: it must be empty (or
// not exist yet) and must not be the default home (~/.middlebird), so a
// simulation never runs on live data. It is marked with config.SimMarker,
// which every live command refuses.
func PrepareHome(home string) error {
	if home == "" {
		return errors.New("the simulator needs its own Middlebird home: set MIDDLEBIRD_HOME to an empty directory")
	}
	if def, err := config.DefaultHome(); err == nil && config.SameDir(home, def) {
		return fmt.Errorf("%s is the default Middlebird home; the simulator needs its own, empty one", home)
	}
	ents, err := os.ReadDir(home)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
	case err != nil:
		return err
	case len(ents) > 0:
		return fmt.Errorf("%s is not empty; the simulator starts from an empty Middlebird home", home)
	}
	return os.WriteFile(filepath.Join(home, config.SimMarker), []byte("This Middlebird home belongs to `middlebird serve --sim`. Live commands refuse it.\n"), 0o600)
}

// ErrEgress refuses a request that would leave the machine.
var ErrEgress = errors.New("the simulation makes no network requests beyond this machine")

// GuardEgress makes the process's default HTTP transport refuse every
// request to a host other than loopback, a second line behind Wire: code
// that still reached for the network fails loudly instead of reaching a
// real service.
func GuardEgress() {
	base := http.DefaultTransport
	guarded := roundTripper(func(r *http.Request) (*http.Response, error) {
		if !config.IsLoopback(r.URL.Host) {
			return nil, fmt.Errorf("%s %s: %w", r.Method, r.URL.Host, ErrEgress)
		}
		return base.RoundTrip(r)
	})
	http.DefaultTransport = guarded
	http.DefaultClient = &http.Client{Transport: guarded, Timeout: time.Minute}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, ErrEgress
	}}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
