package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"
)

// smallStore rejects large items like the macOS Keychain does.
type smallStore struct{ *Memory }

func (s smallStore) Set(k, v string) error {
	if len(v) > 8 {
		return keyring.ErrSetDataTooBig
	}
	return s.Memory.Set(k, v)
}

func TestBlob(t *testing.T) {
	b := SessionBlob(smallStore{NewMemory()}, "x", t.TempDir())
	if b.Key != "x/session" || filepath.Base(b.Path) != "session.json" {
		t.Fatalf("SessionBlob = %+v", b)
	}
	if _, err := b.Get(); !errors.Is(err, ErrNotFound) || b.Has() {
		t.Fatalf("empty Get = %v, has=%v", err, b.Has())
	}
	if err := b.Set([]byte("small")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Path); !os.IsNotExist(err) {
		t.Error("small secret went to the file")
	}
	// Outgrowing the Keychain removes the stale Keychain copy, which Get
	// would otherwise prefer.
	if err := b.Set([]byte("much larger")); err != nil {
		t.Fatal(err)
	}
	if v, err := b.Get(); err != nil || string(v) != "much larger" || !b.Has() {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if fi, err := os.Stat(b.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file = %v %v", fi, err)
	}
	// Fitting again moves it back and removes the file.
	if err := b.Set([]byte("tiny")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Path); !os.IsNotExist(err) {
		t.Error("file kept after the secret fits the Keychain again")
	}
	if err := b.Delete(); err != nil || b.Has() {
		t.Fatalf("Delete: %v, has=%v", err, b.Has())
	}
	if err := b.Delete(); err != nil {
		t.Errorf("Delete missing = %v", err)
	}
}
