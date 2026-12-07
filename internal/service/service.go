// Package service runs `middlebird serve` as a macOS LaunchAgent.
//
// Started by launchd, the middlebird binary is itself the "responsible process"
// for macOS privacy permissions (TCC), so Full Disk Access (needed to read
// iMessage's chat.db) is granted to middlebird rather than to whichever terminal
// happens to launch it, and serve runs without a terminal window: at login,
// restarted if it exits, with its output in serve.log.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Label is the LaunchAgent label.
const Label = "dev.middlebird.serve"

// Agent describes the LaunchAgent.
type Agent struct {
	// Binary is the absolute path of the middlebird binary to run.
	Binary string
	// Args follow "serve", e.g. --config.
	Args []string
	// LogPath receives stdout and stderr.
	LogPath string
	// Env is passed to serve (e.g. MIDDLEBIRD_HOME); PATH is always set.
	Env map[string]string
}

// PlistPath is where the agent's plist lives.
func PlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Plist renders the agent's property list.
func (a Agent) Plist() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	w(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
`, Label)
	for _, arg := range append([]string{a.Binary, "serve"}, a.Args...) {
		w("\t\t<string>%s</string>\n", xmlEscape(arg))
	}
	w("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	env := map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin"}
	for k, v := range a.Env {
		env[k] = v
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		w("\t\t<key>%s</key>\n\t\t<string>%s</string>\n", xmlEscape(k), xmlEscape(env[k]))
	}
	w(`	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, xmlEscape(a.LogPath), xmlEscape(a.LogPath))
	return b.String()
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func target() string { return domain() + "/" + Label }

func launchctl(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput() // #nosec G204 -- fixed binary, arguments built here
	if err != nil {
		return string(out), fmt.Errorf("launchctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Install writes the plist and (re)loads the agent, which starts serve.
func Install(ctx context.Context, a Agent) error {
	if !filepath.IsAbs(a.Binary) {
		return fmt.Errorf("binary path %q must be absolute", a.Binary)
	}
	path, err := PlistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { // #nosec G301 -- standard LaunchAgents directory
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.LogPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(a.Plist()), 0o644); err != nil { // #nosec G306 -- launchd requires a readable plist; it holds no secrets
		return err
	}
	_, _ = launchctl(ctx, "bootout", target()) // not loaded yet is fine
	_, err = launchctl(ctx, "bootstrap", domain(), path)
	return err
}

// Uninstall stops the agent and removes its plist.
func Uninstall(ctx context.Context) error {
	path, err := PlistPath()
	if err != nil {
		return err
	}
	_, _ = launchctl(ctx, "bootout", target())
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Restart restarts the running agent (e.g. after a rebuild).
func Restart(ctx context.Context) error {
	_, err := launchctl(ctx, "kickstart", "-k", target())
	return err
}

// State is the agent's state as launchd reports it.
type State struct {
	Installed bool   `json:"installed"`
	Loaded    bool   `json:"loaded"`
	Running   bool   `json:"running"`
	PID       int    `json:"pid,omitempty"`
	LastExit  string `json:"last_exit,omitempty"`
	Plist     string `json:"plist"`
}

var (
	pidRE   = regexp.MustCompile(`(?m)^\s*pid = (\d+)`)
	stateRE = regexp.MustCompile(`(?m)^\s*state = (\S+)`)
	exitRE  = regexp.MustCompile(`(?m)^\s*last exit code = (.+)$`)
)

// Status reports whether the agent is installed, loaded and running.
func Status(ctx context.Context) (State, error) {
	var s State
	path, err := PlistPath()
	if err != nil {
		return s, err
	}
	s.Plist = path
	if _, err := os.Stat(path); err == nil {
		s.Installed = true
	}
	out, err := launchctl(ctx, "print", target())
	if err != nil {
		return s, nil //nolint:nilerr // launchctl fails when the agent is not loaded
	}
	return parsePrint(s, out), nil
}

func parsePrint(s State, out string) State {
	s.Loaded = true
	if m := stateRE.FindStringSubmatch(out); m != nil {
		s.Running = m[1] == "running"
	}
	if m := pidRE.FindStringSubmatch(out); m != nil {
		s.PID, _ = strconv.Atoi(m[1])
	}
	if m := exitRE.FindStringSubmatch(out); m != nil {
		s.LastExit = strings.TrimSpace(m[1])
	}
	return s
}
