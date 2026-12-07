package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/mcpevents"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sim"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"github.com/jannosiilbek/Middlebird/internal/version"
	"github.com/spf13/cobra"
)

func newServeCmd(f *rootFlags) *cobra.Command {
	var world string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the gateway daemon (MCP on /mcp and /mcp/{connector}, REST API on /v1)",
		Long: "Run the gateway daemon (MCP on /mcp and /mcp/{connector}, REST API on /v1).\n\n" +
			"With --sim, Middlebird runs against a simulated world instead (end-to-end tests): every network, the model and the clock are " +
			"simulated, MIDDLEBIRD_HOME must be an empty directory, no config file is read, and it listens on a free loopback port, " +
			"printed on stdout as `middlebird ready mode=sim addr=<host:port>`. The simulation's control API is at /sim/v1/.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if world != "" {
				if f.configPath != "" {
					return errors.New("--sim reads no config file; drop --config")
				}
				return serveSim(ctx, cmd.OutOrStdout(), world)
			}
			cfg, err := loadConfig(f)
			if err != nil {
				return err
			}
			return serve(ctx, cmd.OutOrStdout(), daemon{cfg: cfg, secrets: secrets.NewKeychainAt(cfg.DataDir), mode: "live"})
		},
	}
	cmd.Flags().StringVar(&world, "sim", "", "run against the simulated world in this YAML file (see internal/sim)")
	return cmd
}

// daemon is what `middlebird serve` runs: live, or a simulation.
type daemon struct {
	cfg     *config.Config
	secrets secrets.Store
	mode    string // live or sim
	// sim, when set, wires the connectors to the simulation and serves
	// its control API.
	sim *sim.Sim
}

// serveSim runs the simulation of the world in file world.
func serveSim(ctx context.Context, out io.Writer, world string) error {
	w, err := sim.LoadWorld(world)
	if err != nil {
		return err
	}
	home := os.Getenv(config.EnvHome)
	if err := sim.PrepareHome(home); err != nil {
		return err
	}
	// The simulated world's time and time zone, before anything reads them.
	_ = os.Setenv("TZ", w.Timezone)
	time.Local = w.Location()
	s, err := sim.New(w)
	if err != nil {
		return err
	}
	sim.GuardEgress()
	cfg := &config.Config{Listen: "127.0.0.1:0", DataDir: filepath.Join(home, "data")}
	if err := cfg.EnsureDataDir(); err != nil {
		return err
	}
	// The shared index, empty: the networks index the world's history.
	if _, err := messaging.MergeIntoIndex(ctx, cfg.DataDir, nil, false); err != nil {
		return err
	}
	return serve(ctx, out, daemon{cfg: cfg, secrets: s.Secrets, mode: "sim", sim: s})
}

func serve(ctx context.Context, out io.Writer, d daemon) error {
	log := stderrLogger()
	cfg := d.cfg
	tokens, err := auth.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	if ts, _ := tokens.List(); len(ts) == 0 {
		log.Warn("no client tokens exist yet; create one with `middlebird token create --name <client> --scopes echo:read`")
	}
	al, err := audit.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = al.Close() }()

	var wire connectors.Wire
	if d.sim != nil {
		wire = d.sim.Wire
	}
	reg, err := registry(cfg, wire)
	if err != nil {
		return err
	}
	ops := &api.Ops{}
	if err := reg.StartAll(ctx, cfg.DataDir, connector.Env{Secrets: d.secrets, Logger: log, Ops: ops, ServerURL: cfg.ServerURL()}); err != nil {
		// A failed connector is reported as down; the others keep serving.
		log.Error("some connectors failed to start", "err", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := reg.StopAll(sctx); err != nil {
			log.Error("stopping connectors", "err", err)
		}
	}()

	var events *mcpevents.Service
	if cfg.InboxEvents && cfg.ConnectorEnabled("inbox") {
		lock, err := flock.Acquire(filepath.Join(cfg.DataDir, "inbox-events.lock"))
		if err != nil {
			return fmt.Errorf("acquire inbox events dispatcher lock: %w", err)
		}
		defer lock.Release()
		index, err := messaging.OpenIndex(ctx, cfg.DataDir)
		if err != nil {
			return fmt.Errorf("open inbox events index: %w", err)
		}
		defer index.Close()
		events, err = mcpevents.New(ctx, index, tokens, d.secrets, log)
		if err != nil {
			return err
		}
		var worker connector.Background
		worker.Go(ctx, events.Run)
		defer worker.Stop()
	}
	g, err := gateway.New(gateway.Options{InboxEvents: events, Registry: reg, Tokens: tokens.Verifier(), Audit: al, Logger: log, Version: version.String(), CORSOrigins: cfg.CORSOrigins,
		Hosts: cfg.Hosts(), Credentials: tokens})
	if err != nil {
		return err
	}
	ops.Bind(g.Call, g.Operations())
	h, err := g.Handler()
	if err != nil {
		return err
	}

	if d.sim != nil {
		h = simHandler(d.sim, reg, tokens, h)
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	log.Info("middlebird listening", "mode", d.mode, "url", "http://"+ln.Addr().String()+"/mcp", "connectors", g.ConnectorIDs(), "data_dir", cfg.DataDir, "version", version.String())
	// The ready line, for whatever started Middlebird (the e2e harness waits for it).
	_, _ = fmt.Fprintf(out, "middlebird ready mode=%s addr=%s\n", d.mode, ln.Addr())

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// simHandler serves the simulation's control API beside the gateway h,
// and lets the simulation watch the connectors' data for Settle.
func simHandler(s *sim.Sim, reg *connector.Registry, tokens *auth.Store, h http.Handler) http.Handler {
	s.Watch(func(ctx context.Context) (string, bool) {
		var b strings.Builder
		busy := false
		for _, c := range reg.All() {
			if ch, ok := c.(connector.Changer); ok {
				n, _ := ch.Changes(ctx)
				fmt.Fprintf(&b, "%d,", n)
			}
			if w, ok := c.(connector.Worker); ok && w.Busy() {
				busy = true
			}
		}
		return b.String(), busy
	})
	mux := http.NewServeMux()
	mux.Handle(sim.ControlPrefix, s.Handler(sim.Access{
		Token: func(name string) (string, error) {
			return tokens.AddSession(cmp.Or(name, "e2e"), []string{"*"})
		},
	}))
	mux.Handle("/", h)
	return mux
}

// keychainOf is the Keychain store of the Middlebird data dir holding the
// connector data dir connectorDir; its writes reach the cache of a running
// `middlebird serve` (see secrets.Keychain).
func keychainOf(connectorDir string) *secrets.Keychain {
	return secrets.NewKeychainAt(sqlindex.DataDirOf(connectorDir))
}
