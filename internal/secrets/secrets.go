// Package secrets stores connector credentials outside the config file.
package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
	"github.com/jannosiilbek/Middlebird/internal/config"
)

// Service is the macOS Keychain service name of the default Middlebird home
// (~/.middlebird). Every other home gets its own service, ServiceFor(home), so a
// second Middlebird on the same Mac (another MIDDLEBIRD_HOME) never reads or changes
// the default home's accounts.
const Service = "middlebird"

// ServiceFor is the Keychain service of the Middlebird home home: Service for
// the default home, compared as the same directory rather than by spelling,
// else "middlebird." and a hash of the home's absolute path.
func ServiceFor(home, defaultHome string) string {
	if home == "" || config.SameDir(home, defaultHome) {
		return Service
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = home
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	sum := sha256.Sum256([]byte(abs))
	return Service + "." + hex.EncodeToString(sum[:6])
}

// service is this process's Keychain service: ServiceFor its Middlebird home.
var service = sync.OnceValue(func() string {
	home, err := config.Home()
	def, derr := config.DefaultHome()
	if err != nil || derr != nil {
		return Service
	}
	return ServiceFor(home, def)
})

// ErrNotFound is returned by Get when no secret exists for a key.
var ErrNotFound = errors.New("secret not found")

// Store reads and writes secrets by key, e.g. "whatsapp/session".
type Store interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
}

// Keychain stores secrets in the OS keychain (macOS Keychain on darwin).
//
// Every keychain read runs /usr/bin/security, so a Keychain made with
// NewKeychainAt caches what it read, process-wide, and keeps the cache in
// step with writes from other Middlebird processes (such as a CLI login while
// `middlebird serve` runs) through a generation file in the data dir: each Set
// and Delete rewrites it after changing the keychain, and reads drop the
// cache when it changed. Changes made outside Middlebird (Keychain Access) are
// picked up within cacheTTL.
type Keychain struct{ c *keychainCache }

// NewKeychainAt returns a cached Store backed by the OS keychain for the
// Middlebird data dir dataDir (see Keychain).
func NewKeychainAt(dataDir string) *Keychain {
	marker := filepath.Join(dataDir, GenerationFile)
	cachesMu.Lock()
	defer cachesMu.Unlock()
	c := caches[marker]
	if c == nil {
		c = &keychainCache{marker: marker}
		caches[marker] = c
	}
	return &Keychain{c: c}
}

// GenerationFile is the file in the data dir that changes with every
// keychain write by Middlebird.
const GenerationFile = "secrets.gen"

// cacheTTL bounds how long a cached read is trusted without a write
// announced by Middlebird.
const cacheTTL = 5 * time.Minute

// The keychain itself; tests replace it.
var (
	keyringGet    = keyring.Get
	keyringSet    = keyring.Set
	keyringDelete = keyring.Delete
)

// Get implements Store.
func (k Keychain) Get(key string) (string, error) {
	if k.c == nil {
		return keychainGet(key)
	}
	return k.c.get(key)
}

func keychainGet(key string) (string, error) {
	v, err := keyringGet(service(), key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	return v, err
}

// Set implements Store.
func (k Keychain) Set(key, value string) error {
	err := keyringSet(service(), key, value)
	k.c.changed()
	return err
}

// Delete implements Store. Deleting a missing key returns ErrNotFound.
func (k Keychain) Delete(key string) error {
	err := keyringDelete(service(), key)
	k.c.changed()
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

var (
	cachesMu sync.Mutex
	caches   = map[string]*keychainCache{}
)

// keychainCache holds keychain reads (values and misses) of one data dir.
type keychainCache struct {
	marker string

	mu    sync.Mutex
	gen   string    // the generation file's content when vals was started
	since time.Time // when vals was started
	epoch int       // bumped whenever vals is dropped
	vals  map[string]cached
}

type cached struct {
	v     string
	found bool
}

func (c *keychainCache) get(key string) (string, error) {
	c.mu.Lock()
	if gen := c.generation(); gen != c.gen || c.vals == nil || time.Since(c.since) > cacheTTL {
		c.reset(gen)
	}
	e, ok := c.vals[key]
	epoch := c.epoch
	c.mu.Unlock()
	if ok {
		if !e.found {
			return "", ErrNotFound
		}
		return e.v, nil
	}
	v, err := keychainGet(key)
	if err == nil || errors.Is(err, ErrNotFound) {
		c.mu.Lock()
		if c.epoch == epoch { // no write or newer generation since the read began
			c.vals[key] = cached{v: v, found: err == nil}
		}
		c.mu.Unlock()
	}
	return v, err
}

func (c *keychainCache) reset(gen string) {
	c.gen, c.since, c.vals = gen, time.Now(), map[string]cached{}
	c.epoch++
}

// generation is the generation file's content, "" when there is none.
func (c *keychainCache) generation() string {
	b, _ := os.ReadFile(c.marker)
	return string(b)
}

// changed announces a keychain write: it rewrites the generation file, so
// other processes drop their caches, and drops this process's cache. The
// cache is dropped whole, not refreshed with the written value, because
// another process's write may have landed just before and its announcement
// is now overwritten. A generation file that cannot be written leaves
// other processes' caches stale for up to cacheTTL.
func (c *keychainCache) changed() {
	if c == nil {
		return
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	if err := os.MkdirAll(filepath.Dir(c.marker), 0o700); err == nil {
		_ = atomicfile.Write(c.marker, []byte(hex.EncodeToString(nonce[:])))
	}
	c.mu.Lock()
	c.vals = nil
	c.epoch++
	c.mu.Unlock()
}

// Memory is an in-memory Store for tests.
type Memory struct {
	mu sync.Mutex
	m  map[string]string
}

// NewMemory returns an empty in-memory Store.
func NewMemory() *Memory { return &Memory{m: map[string]string{}} }

// Get implements Store.
func (s *Memory) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

// Set implements Store.
func (s *Memory) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = value
	return nil
}

// Delete implements Store.
func (s *Memory) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; !ok {
		return ErrNotFound
	}
	delete(s.m, key)
	return nil
}
