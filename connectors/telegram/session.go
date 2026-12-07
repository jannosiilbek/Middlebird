package telegram

import (
	"context"
	"errors"

	"github.com/gotd/td/session"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// Secret store keys of the API credentials.
const (
	secretAPIID   = "telegram/api_id"
	secretAPIHash = "telegram/api_hash"
)

// sessionStorage keeps the MTProto session (which contains the account's
// auth key) in its secrets.SessionBlob: the macOS Keychain, or a 0600 file
// if the Keychain rejects the item as too large.
type sessionStorage struct{ secrets.Blob }

var _ session.Storage = sessionStorage{}

func newSessionStorage(s secrets.Store, dir string) sessionStorage {
	return sessionStorage{secrets.SessionBlob(s, ID, dir)}
}

func (s sessionStorage) LoadSession(context.Context) ([]byte, error) {
	b, err := s.Get()
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, session.ErrNotFound
	}
	return b, err
}

func (s sessionStorage) StoreSession(_ context.Context, data []byte) error { return s.Set(data) }
