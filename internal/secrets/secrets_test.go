package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

var _ Store = (*Keychain)(nil)

func TestMemory(t *testing.T) {
	s := NewMemory()
	if _, err := s.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	if err := s.Set("a", "1"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get("a"); err != nil || v != "1" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing = %v, want ErrNotFound", err)
	}
}

// fakeKeyring replaces the keychain with a map and counts reads.
func fakeKeyring(t *testing.T) *int {
	m := map[string]string{}
	reads := 0
	og, oset, od := keyringGet, keyringSet, keyringDelete
	t.Cleanup(func() { keyringGet, keyringSet, keyringDelete = og, oset, od })
	keyringGet = func(_, k string) (string, error) {
		reads++
		v, ok := m[k]
		if !ok {
			return "", keyring.ErrNotFound
		}
		return v, nil
	}
	keyringSet = func(_, k, v string) error { m[k] = v; return nil }
	keyringDelete = func(_, k string) error {
		if _, ok := m[k]; !ok {
			return keyring.ErrNotFound
		}
		delete(m, k)
		return nil
	}
	return &reads
}

func TestKeychainCache(t *testing.T) {
	reads := fakeKeyring(t)
	dir := t.TempDir()
	serve, cli := NewKeychainAt(dir), NewKeychainAt(dir)
	if _, err := serve.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v", err)
	}
	if _, err := serve.Get("a"); !errors.Is(err, ErrNotFound) || *reads != 1 {
		t.Fatalf("cached miss: err %v, reads %d", err, *reads)
	}
	// Another process (simulated by a separate cache on the same dir)
	// writes; this process sees it through the generation file.
	other := &Keychain{c: &keychainCache{marker: serve.c.marker}}
	if err := other.Set("a", "1"); err != nil {
		t.Fatal(err)
	}
	if v, err := serve.Get("a"); err != nil || v != "1" {
		t.Fatalf("Get after other process's Set = %q, %v", v, err)
	}
	n := *reads
	if v, _ := cli.Get("a"); v != "1" || *reads != n {
		t.Fatalf("same-process cache not shared: %q, reads %d -> %d", v, n, *reads)
	}
	if err := cli.Set("a", "2"); err != nil {
		t.Fatal(err)
	}
	if v, _ := serve.Get("a"); v != "2" {
		t.Fatalf("Get after Set = %q", v)
	}
	if err := other.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := serve.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete = %v", err)
	}
	if err := serve.Delete("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing = %v", err)
	}
	// The safety refresh rereads after cacheTTL.
	serve.c.mu.Lock()
	serve.c.since = time.Now().Add(-2 * cacheTTL)
	serve.c.mu.Unlock()
	n = *reads
	_, _ = serve.Get("a")
	if *reads != n+1 {
		t.Errorf("no reread after cacheTTL")
	}
	// Uncached keychain always reads.
	n = *reads
	_, _ = (&Keychain{}).Get("a")
	_, _ = (&Keychain{}).Get("a")
	if *reads != n+2 {
		t.Errorf("uncached keychain cached")
	}
}

func TestServiceFor(t *testing.T) {
	def := t.TempDir()
	if got := ServiceFor("", def); got != Service {
		t.Errorf("unset home: %q", got)
	}
	if got := ServiceFor(def+"/", def); got != Service {
		t.Errorf("default home spelled differently: %q", got)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(def, link); err != nil {
		t.Fatal(err)
	}
	if got := ServiceFor(link, def); got != Service {
		t.Errorf("default home through a symlink: %q", got)
	}
	other := t.TempDir()
	a, b := ServiceFor(other, def), ServiceFor(other, def)
	if a == Service || a != b || !strings.HasPrefix(a, Service+".") {
		t.Errorf("other home: %q, %q", a, b)
	}
	if ServiceFor(t.TempDir(), def) == a {
		t.Error("two homes share a service")
	}
}
