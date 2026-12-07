package messenger

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

// session is everything needed to reconnect without logging in again: the
// web session cookies, the Messenger Android session they were exchanged
// from, the ID of the encrypted-chat device registered for Middlebird, and (if the
// user entered their secure storage PIN) the device that decrypts encrypted
// chat history. All of it is account-level secret material.
type session struct {
	Platform      types.Platform        `json:"platform"`
	Cookies       *cookies.Cookies      `json:"cookies"`
	NativeSession *types.NativeSession  `json:"native_session,omitempty"`
	WADeviceID    uint16                `json:"wa_device_id,omitempty"`
	HistoryDevice *securehistory.Device `json:"history_device,omitempty"`
	UserID        int64                 `json:"user_id"`
	Name          string                `json:"name,omitempty"`
}

func (s *session) cookies() *cookies.Cookies {
	s.Cookies.Platform = s.Platform
	return s.Cookies
}

func (s *session) historyEnabled() bool { return s.HistoryDevice != nil && s.HistoryDevice.ID != "" }

// sessionStorage keeps the session in its secrets.SessionBlob: the macOS
// Keychain, or a 0600 file when the Keychain rejects it as too large (the
// history device carries per-epoch keys and grows over time).
type sessionStorage struct{ secrets.Blob }

func newSessionStorage(s secrets.Store, dir string) sessionStorage {
	return sessionStorage{secrets.SessionBlob(s, ID, dir)}
}

var errNoSession = errors.New("not logged in")

func (s sessionStorage) load() (*session, error) {
	data, err := s.Get()
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, errNoSession
	}
	if err != nil {
		return nil, err
	}
	var sess session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, fmt.Errorf("stored Messenger session is unreadable: %w", err)
	}
	if sess.Cookies == nil || !sess.Platform.IsMessenger() {
		return nil, errNoSession
	}
	return &sess, nil
}

func (s sessionStorage) store(sess *session) error {
	data, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	return s.Set(data)
}
