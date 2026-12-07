// Package config loads Middlebird's configuration file.
//
// The configuration never holds secrets: credentials live in the secret
// store (see package secrets) and client tokens live hashed in the data dir.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	// EnvHome overrides the Middlebird home directory (default ~/.middlebird).
	EnvHome = "MIDDLEBIRD_HOME"
	// DefaultListen is the default address of the HTTP gateway.
	DefaultListen = "127.0.0.1:7777"
)

// Config is the on-disk configuration (config.yaml in the Middlebird home).
type Config struct {
	// InboxEvents enables authenticated inbound message webhooks on the combined and inbox MCP endpoints.
	InboxEvents bool `yaml:"inbox_events,omitempty"`
	// Listen is the host:port the HTTP gateway binds to.
	Listen string `yaml:"listen"`
	// DataDir holds tokens, audit logs and connector state.
	DataDir string `yaml:"data_dir"`
	// AllowNonLoopback permits binding to a non-loopback address.
	// Off by default: Middlebird is meant to be reached from this machine only.
	AllowNonLoopback bool `yaml:"allow_non_loopback"`
	// CORSOrigins lists additional browser origins allowed to call the REST API.
	CORSOrigins []string `yaml:"cors_origins"`
	// PublicURL is the address other devices reach this Middlebird at, for
	// example https://mac.tailnet.ts.net from `tailscale serve`, while it
	// listens on loopback. Its host is accepted as the Host of requests,
	// and API pairing links point at it. Empty by default:
	// only this machine can reach Middlebird.
	PublicURL string `yaml:"public_url"`
	// Connectors holds per-connector settings, keyed by connector ID.
	Connectors map[string]ConnectorConfig `yaml:"connectors"`

	// Path is the file the configuration was loaded from (not serialized).
	Path string `yaml:"-"`
}

// ConnectorConfig holds settings shared by every connector.
type ConnectorConfig struct {
	// Enabled defaults to true when omitted.
	Enabled *bool `yaml:"enabled"`
}

// ConnectorEnabled reports whether the connector with the given ID is enabled.
func (c *Config) ConnectorEnabled(id string) bool {
	cc, ok := c.Connectors[id]
	if !ok || cc.Enabled == nil {
		return true
	}
	return *cc.Enabled
}

// Home returns the Middlebird home directory: $MIDDLEBIRD_HOME or DefaultHome.
func Home() (string, error) {
	if h := os.Getenv(EnvHome); h != "" {
		return h, nil
	}
	return DefaultHome()
}

// DefaultHome is the Middlebird home without MIDDLEBIRD_HOME: ~/.middlebird.
func DefaultHome() (string, error) {
	u, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(u, ".middlebird"), nil
}

// SameDir reports whether a and b name the same directory, compared as
// files rather than by spelling.
func SameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, errA := os.Stat(a) // #nosec G703 -- only compared, never read
	ib, errB := os.Stat(b) // #nosec G703 -- only compared, never read
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// SimMarker is the file that marks a Middlebird home as the simulator's (see
// `middlebird serve --sim`). Load refuses such a home, so no live command ever
// runs on simulated data, and the simulator refuses any other home.
const SimMarker = "SIMULATION"

// ErrSimHome means the Middlebird home is a simulator's.
var ErrSimHome = errors.New("this Middlebird home belongs to the simulator (`middlebird serve --sim`); set MIDDLEBIRD_HOME to a live home")

// Load reads the configuration from path, or from <home>/config.yaml when path
// is empty. A missing file yields the defaults.
func Load(path string) (*Config, error) {
	home, err := Home()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(home, SimMarker)); err == nil {
		return nil, fmt.Errorf("%s: %w", home, ErrSimHome)
	}
	if path == "" {
		path = filepath.Join(home, "config.yaml")
	}
	cfg := &Config{Path: path}
	b, err := os.ReadFile(path) // #nosec G304 -- path is chosen by the local user (--config / MIDDLEBIRD_HOME)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read config: %w", err)
	default:
		if err := yaml.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(home, "data")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen %q: %w", c.Listen, err)
	}
	if !c.AllowNonLoopback && !IsLoopback(host) {
		return fmt.Errorf("listen %q is not a loopback address; set allow_non_loopback: true to permit it", c.Listen)
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return fmt.Errorf("public_url %q: want an http(s) address without a path, such as https://mac.tailnet.ts.net", c.PublicURL)
		}
	}
	return nil
}

// ServerURL is the address other devices should use: PublicURL, or the
// local listen address when there is none.
func (c *Config) ServerURL() string {
	if c.PublicURL != "" {
		return strings.TrimSuffix(c.PublicURL, "/")
	}
	return "http://" + c.Listen
}

// Hosts are the host names Middlebird answers to besides loopback ones: the
// host of PublicURL.
func (c *Config) Hosts() []string {
	u, err := url.Parse(c.PublicURL)
	if c.PublicURL == "" || err != nil {
		return nil
	}
	return []string{u.Hostname()}
}

// IsLoopback reports whether hostport, a host with or without a port,
// names the loopback interface.
func IsLoopback(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// EnsureDataDir creates the data directory with owner-only permissions.
func (c *Config) EnsureDataDir() error {
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	return nil
}
