package auth

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
)

// One-time codes pair API clients.
const (
	// CodeFile holds the pending one-time code.
	CodeFile = "one-time-code.json"
	// CodeTTL is how long a code is valid.
	CodeTTL = 5 * time.Minute
	// maxSessions bounds extra secrets per token.
	maxSessions = 8
	// devicePrefix starts the token name of every paired device.
	devicePrefix = "device-"
)

var (
	// ErrCode is returned for a used, expired or wrong one-time code.
	ErrCode = errors.New("this code is used or expired; request another code with system_create_pairing_code")
	// ErrDevice is returned for a device without a valid name or platform.
	ErrDevice = fmt.Errorf("name the device in 1 to 100 characters, with platform one of %s", strings.Join(Platforms, ", "))
)

// Platforms are the operating systems a paired device can name.
var Platforms = []string{"macos", "windows", "linux", "ios", "android"}

type oneTimeCode struct {
	Hash    string    `json:"sha256"`
	Expires time.Time `json:"expires"`
}

// NewCode creates a one-time code in dataDir, replacing any pending one.
func NewCode(dataDir string) (code string, expires time.Time, err error) {
	code, err = newSecret()
	if err != nil {
		return "", time.Time{}, err
	}
	expires = time.Now().Add(CodeTTL).UTC().Truncate(time.Second)
	b, _ := json.Marshal(oneTimeCode{Hash: hash(code), Expires: expires})
	if err := atomicfile.Write(filepath.Join(dataDir, CodeFile), b); err != nil {
		return "", time.Time{}, fmt.Errorf("write the one-time code: %w", err)
	}
	return code, expires, nil
}

// PairingLink is the link an app pairs with: the server it should use and
// the one-time code. The app reads it from a QR code or a paste.
func PairingLink(server, code string) string {
	return "middlebird://pair?" + url.Values{"server": {server}, "code": {code}}.Encode()
}

// consumeCode checks code against the pending one and removes it, so a
// code works once even when it was wrong.
func (s *Store) consumeCode(code string) error {
	path := filepath.Join(filepath.Dir(s.path), CodeFile)
	b, err := os.ReadFile(path) // #nosec G304 -- a fixed file in the data dir
	if errors.Is(err, os.ErrNotExist) {
		return ErrCode
	}
	if err != nil {
		return err
	}
	var c oneTimeCode
	if json.Unmarshal(b, &c) != nil || subtle.ConstantTimeCompare([]byte(c.Hash), []byte(hash(code))) != 1 {
		return ErrCode
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if time.Now().After(c.Expires) {
		return ErrCode
	}
	return nil
}

// Device describes a paired device: a desktop or mobile app.
type Device struct {
	// Name is what the user calls it, e.g. "Casey's iPhone".
	Name string `json:"name"`
	// Platform is the app's operating system: macos, windows, linux, ios
	// or android.
	Platform string `json:"platform,omitempty"`
}

// PairedDevice is a paired device as the API shows it (POST /v1/pair,
// system_list_devices).
type PairedDevice struct {
	ID       string `json:"device_id" jsonschema:"The device's ID, for system_revoke_device."`
	Name     string `json:"name" jsonschema:"What the user called the device when pairing it."`
	Platform string `json:"platform,omitempty" jsonschema:"The app's operating system: macos, windows, linux, ios or android."`
	PairedAt string `json:"paired_at" jsonschema:"When it was paired, RFC 3339 in UTC."`
}

// PairedDevice describes the device whose token t is; t must be one.
func (t Token) PairedDevice() PairedDevice {
	return PairedDevice{ID: t.ID, Name: t.Device.Name, Platform: t.Device.Platform, PairedAt: t.CreatedAt.UTC().Format(time.RFC3339)}
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

// Pair redeems code for a token of the device's own, with scope *: each
// device can be revoked alone, and the audit log names it.
func (s *Store) Pair(code string, d Device) (string, Token, error) {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || len(d.Name) > 100 || (d.Platform != "" && !slices.Contains(Platforms, d.Platform)) {
		return "", Token{}, ErrDevice
	}
	if err := s.consumeCode(code); err != nil {
		return "", Token{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return "", Token{}, err
	}
	base := devicePrefix + strings.Trim(slugRE.ReplaceAllString(strings.ToLower(d.Name), "-"), "-")
	base = strings.TrimSuffix(base[:min(len(base), 48)], "-")
	name := base
	for n := 2; slices.ContainsFunc(s.tokens, func(t Token) bool { return t.Name == name }); n++ {
		name = base + "-" + strconv.Itoa(n)
	}
	secret, tok, err := s.createLocked(name, []string{"*"}, &d)
	return secret, tok, err
}

// Devices returns the paired devices' tokens, oldest first.
func (s *Store) Devices() ([]Token, error) {
	ts, err := s.List()
	return slices.DeleteFunc(ts, func(t Token) bool { return t.Device == nil }), err
}

// RevokeDevice deletes the token of the paired device with the given ID.
// Other tokens are left alone: they are managed with `middlebird token`.
func (s *Store) RevokeDevice(id string) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return Token{}, err
	}
	return s.removeLocked(func(t Token) bool { return t.ID == id && t.Device != nil })
}

// AddSession returns a new secret of the token named name, creating it with
// scopes if it does not exist. The token's other secrets keep working, up
// to the latest maxSessions.
func (s *Store) AddSession(name string, scopes []string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return "", err
	}
	i := slices.IndexFunc(s.tokens, func(t Token) bool { return t.Name == name })
	if i < 0 {
		secret, _, err := s.createLocked(name, scopes, nil)
		return secret, err
	}
	secret, err := newSecret()
	if err != nil {
		return "", err
	}
	t := &s.tokens[i]
	t.Sessions = append(t.Sessions, hash(secret))
	if n := len(t.Sessions); n > maxSessions {
		t.Sessions = slices.Clone(t.Sessions[n-maxSessions:])
	}
	if err := s.saveLocked(); err != nil {
		return "", err
	}
	return secret, nil
}
