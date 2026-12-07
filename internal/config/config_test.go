package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != DefaultListen {
		t.Errorf("Listen = %q, want %q", cfg.Listen, DefaultListen)
	}
	if want := filepath.Join(home, "data"); cfg.DataDir != want {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, want)
	}
	if !cfg.ConnectorEnabled("echo") {
		t.Error("connectors should be enabled by default")
	}
}

func TestLoadFile(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := "listen: 127.0.0.1:9000\ndata_dir: /tmp/middlebird-data\nconnectors:\n  echo:\n    enabled: false\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9000" || cfg.DataDir != "/tmp/middlebird-data" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.ConnectorEnabled("echo") {
		t.Error("echo should be disabled")
	}
}

func TestRejectsNonLoopback(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("listen: 0.0.0.0:7777\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for non-loopback listen address")
	}

	if err := os.WriteFile(path, []byte("listen: 0.0.0.0:7777\nallow_non_loopback: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("allow_non_loopback should permit it: %v", err)
	}
}

func TestRejectsUnknownFieldsGracefully(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("listen: [not, a, string]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestPublicURL(t *testing.T) {
	c := &Config{Listen: DefaultListen}
	if c.ServerURL() != "http://127.0.0.1:7777" || c.Hosts() != nil {
		t.Errorf("without public_url: %q, %v", c.ServerURL(), c.Hosts())
	}
	c.PublicURL = "https://mac.tailnet.ts.net/"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.ServerURL() != "https://mac.tailnet.ts.net" || len(c.Hosts()) != 1 || c.Hosts()[0] != "mac.tailnet.ts.net" {
		t.Errorf("with public_url: %q, %v", c.ServerURL(), c.Hosts())
	}
	for _, bad := range []string{"mac.tailnet.ts.net", "ftp://mac", "https://mac/middlebird", "https://mac?x=1"} {
		c.PublicURL = bad
		if c.Validate() == nil {
			t.Errorf("public_url %q accepted", bad)
		}
	}
}

func TestLoadRefusesSimHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	if err := os.WriteFile(filepath.Join(home, SimMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(""); !errors.Is(err, ErrSimHome) {
		t.Errorf("Load on a simulator's home = %v, want ErrSimHome", err)
	}
}
