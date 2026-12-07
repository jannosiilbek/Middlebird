package secrets

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
)

// Blob is one secret that may outgrow the Keychain, such as a connector's
// session: it lives under Key in Store, and in a 0600 file at Path when
// the Keychain rejects it as too large. Only one copy exists at a time, so
// reads, which prefer the Keychain, always see the latest one.
type Blob struct {
	Store Store
	Key   string
	Path  string
}

// SessionBlob is the login session of connector id whose data dir is dir:
// Keychain item "<id>/session", falling back to dir/session.json.
func SessionBlob(store Store, id, dir string) Blob {
	return Blob{Store: store, Key: id + "/session", Path: filepath.Join(dir, "session.json")}
}

// Get returns the secret, or ErrNotFound when there is none.
func (b Blob) Get() ([]byte, error) {
	v, err := b.Store.Get(b.Key)
	if err == nil {
		return []byte(v), nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	data, err := os.ReadFile(b.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

// Set stores the secret in the Keychain and removes the file; if it is too
// large for the Keychain, it removes the older Keychain copy (which Get
// would prefer) and writes the file atomically instead, so a reader never
// sees a half-written secret.
func (b Blob) Set(data []byte) error {
	err := b.Store.Set(b.Key, string(data))
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		if derr := b.Store.Delete(b.Key); derr != nil && !errors.Is(derr, ErrNotFound) {
			return derr
		}
		return atomicfile.Write(b.Path, data)
	}
	if err == nil {
		_ = os.Remove(b.Path)
	}
	return err
}

// Has reports whether the secret exists, without reading the file.
func (b Blob) Has() bool {
	if _, err := b.Store.Get(b.Key); err == nil {
		return true
	}
	_, err := os.Stat(b.Path)
	return err == nil
}

// Delete removes the secret from both places; deleting a missing secret is
// not an error.
func (b Blob) Delete() error {
	if err := b.Store.Delete(b.Key); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := os.Remove(b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
