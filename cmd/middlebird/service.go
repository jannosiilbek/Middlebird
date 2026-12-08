package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/service"
	"github.com/spf13/cobra"
)

func newServiceCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run `middlebird serve` in the background as a macOS LaunchAgent",
		Long: "Installs a LaunchAgent (" + service.Label + ") that starts `middlebird serve` at login, restarts it if it\n" +
			"exits and writes its output to serve.log, without a terminal window. Started by launchd, middlebird\n" +
			"itself holds macOS permissions: add the middlebird binary under System Settings → Privacy & Security →\n" +
			"Full Disk Access (for iMessage) once, instead of the terminal that used to launch it.",
	}

	install := &cobra.Command{
		Use:   "install",
		Short: "Install and start the LaunchAgent (stop any other `middlebird serve` first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(f.configPath)
			if err != nil {
				return err
			}
			if c, err := (&net.Dialer{Timeout: time.Second}).DialContext(cmd.Context(), "tcp", cfg.Listen); err == nil {
				_ = c.Close()
				if st, _ := service.Status(cmd.Context()); !st.Running {
					return fmt.Errorf("another `middlebird serve` is listening on %s; stop it first (close its terminal window or press Ctrl-C there)", cfg.Listen)
				}
			}
			bin, err := os.Executable()
			if err != nil {
				return err
			}
			if bin, err = filepath.EvalSymlinks(bin); err != nil {
				return err
			}
			home, err := config.Home()
			if err != nil {
				return err
			}
			a := service.Agent{Binary: bin, LogPath: filepath.Join(home, "serve.log"), Env: map[string]string{}}
			if f.configPath != "" {
				abs, err := filepath.Abs(f.configPath)
				if err != nil {
					return err
				}
				a.Args = []string{"--config", abs}
			}
			for _, key := range []string{config.EnvHome, messaging.EnvPhoneRegion} {
				if value := os.Getenv(key); value != "" {
					a.Env[key] = value
				}
			}
			if err := service.Install(cmd.Context(), a); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Installed and started %s: %s serve, log %s.\n", service.Label, bin, a.LogPath)
			_, _ = fmt.Fprintf(out, "\nGive middlebird Full Disk Access once (needed for iMessage): System Settings → Privacy & Security →\n"+
				"Full Disk Access → + → press Cmd-Shift-G, paste %s, Open, and switch it on.\n"+
				"Middlebird retries reading Messages every 30 seconds, so no restart is needed.\n", bin)
			if adhocSigned(cmd.Context(), bin) {
				_, _ = fmt.Fprintln(out, "\nNote: this binary is only ad-hoc signed, so macOS forgets the permission whenever it is rebuilt.\n"+
					"Run `make sign-setup` once and rebuild with `make build` to sign it with a stable local identity.")
			}
			return nil
		},
	}

	uninstall := serviceAction("uninstall", "Stop the LaunchAgent and remove it", "Stopped and removed", service.Uninstall)
	restart := serviceAction("restart", "Restart the background `middlebird serve`, e.g. after `make build`", "Restarted", service.Restart)

	var setupAccount string
	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the LaunchAgent is installed and running, and each connector's health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := service.Status(cmd.Context())
			if cmd.Flags().Changed("account") {
				if err != nil {
					return errors.New("cannot inspect the user login service; run in the Mac login session")
				}
				return printSetupStatus(cmd, f.configPath, st, setupAccount)
			}
			if err != nil {
				return err
			}
			out := struct {
				service.State
				Health *gateway.HealthReport `json:"health,omitempty"`
			}{State: st}
			if cfg, err := config.Load(f.configPath); err == nil {
				out.Health = serveHealth(cmd.Context(), cfg.Listen)
			}
			return printJSON(cmd, out)
		},
	}

	status.Flags().StringVar(&setupAccount, "account", "", "check first-read setup for a provider or exact account ID; outputs redacted JSON")
	cmd.AddCommand(install, uninstall, restart, status)
	return cmd
}

// serviceAction is a subcommand that runs do and then says done.
func serviceAction(use, short, done string, do func(context.Context) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := do(cmd.Context()); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), done+" "+service.Label+".")
			return nil
		},
	}
}

// adhocSigned reports whether bin carries only an ad-hoc signature (the
// default for Go binaries on Apple silicon).
func adhocSigned(ctx context.Context, bin string) bool {
	out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-dv", bin).CombinedOutput() // #nosec G204 -- fixed tool, our own path
	return err != nil || strings.Contains(string(out), "Signature=adhoc")
}

// serveHealth asks a running `middlebird serve` at listen for its /healthz; nil
// when it does not answer.
func serveHealth(ctx context.Context, listen string) *gateway.HealthReport {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listen+"/healthz", nil)
	if err != nil {
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	var rep gateway.HealthReport
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&rep) != nil {
		return nil
	}
	return &rep
}
