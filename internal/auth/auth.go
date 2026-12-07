// Package auth manages per-client bearer tokens and their scopes.
//
// Tokens are random 256-bit values shown to the user once at creation. Only
// their SHA-256 hash is stored, in tokens.json inside the data directory.
//
// Scopes have the form "<connector>:<access>", e.g. "echo:read". A token
// grants a scope if it holds that exact scope, "<connector>:*", or "*".
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
)

// TokenPrefix marks Middlebird tokens so they are easy to recognise and scan for.
const TokenPrefix = "gat_"

// TokenIDContextKey identifies the issuing credential across token renames.
const TokenIDContextKey = "middlebird_token_id" //nolint:gosec // Context map key, never a credential.

// FileName is the token database file inside the data directory.
const FileName = "tokens.json"

var (
	// ErrNotFound is returned when no token matches a name or ID.
	ErrNotFound = errors.New("token not found")

	nameRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	scopeRE = regexp.MustCompile(`^(\*|[a-z][a-z0-9_]*:(\*|[a-z][a-z0-9_]*))$`)
)

// Token is a stored client token. The secret itself is never stored.
type Token struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Hash      string    `json:"sha256"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
	// Sessions are the hashes of further secrets of the token: the browser
	// sign-ins of the ui token (see Store.AddSession).
	Sessions []string `json:"sessions,omitempty"`
	// Device is set on the token of a paired device (see Store.Pair).
	Device *Device `json:"device,omitempty"`
}

// Store is a file-backed token database. It reloads the file when it changes
// on disk, so `middlebird token revoke` takes effect on a running daemon.
type Store struct {
	path string

	mu       sync.Mutex
	tokens   []Token
	mtime    time.Time
	grantKey []byte // see grants.go
}

// Open opens (or lazily creates) the token store in dataDir.
func Open(dataDir string) (*Store, error) {
	s := &Store{path: filepath.Join(dataDir, FileName)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) reloadLocked() error {
	fi, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.tokens, s.mtime = nil, time.Time{}
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat tokens: %w", err)
	}
	if fi.ModTime().Equal(s.mtime) {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("read tokens: %w", err)
	}
	var tokens []Token
	if err := json.Unmarshal(b, &tokens); err != nil {
		return fmt.Errorf("parse %s: %w", s.path, err)
	}
	s.tokens, s.mtime = tokens, fi.ModTime()
	return nil
}

func (s *Store) saveLocked() (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("save tokens: %w", err)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s.tokens, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.Write(s.path, append(b, '\n')); err != nil {
		return err
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.mtime = fi.ModTime()
	}
	return nil
}

// Create issues a new token and returns the plaintext secret, which cannot be
// recovered later.
func (s *Store) Create(name string, scopes []string) (secret string, tok Token, err error) {
	if !nameRE.MatchString(name) {
		return "", Token{}, fmt.Errorf("invalid token name %q: use letters, digits, '.', '_' or '-'", name)
	}
	if len(scopes) == 0 {
		return "", Token{}, errors.New("at least one scope is required")
	}
	if err := checkScopes(scopes); err != nil {
		return "", Token{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return "", Token{}, err
	}
	return s.createLocked(name, scopes, nil)
}

func (s *Store) createLocked(name string, scopes []string, device *Device) (secret string, tok Token, err error) {
	for _, t := range s.tokens {
		if t.Name == name {
			return "", Token{}, fmt.Errorf("a token named %q already exists", name)
		}
	}

	secret, err = newSecret()
	if err != nil {
		return "", Token{}, err
	}
	id := make([]byte, 6)
	if _, err := rand.Read(id); err != nil {
		return "", Token{}, err
	}
	tok = Token{
		ID:        hex.EncodeToString(id),
		Name:      name,
		Hash:      hash(secret),
		Scopes:    slices.Clone(scopes),
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		Device:    device,
	}
	s.tokens = append(s.tokens, tok)
	if err := s.saveLocked(); err != nil {
		return "", Token{}, err
	}
	return secret, tok, nil
}

// List returns all tokens (without secrets).
func (s *Store) List() ([]Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return nil, err
	}
	return slices.Clone(s.tokens), nil
}

// Revoke deletes the token with the given name or ID.
func (s *Store) Revoke(nameOrID string) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return Token{}, err
	}
	return s.removeLocked(func(t Token) bool { return t.Name == nameOrID || t.ID == nameOrID })
}

// removeLocked deletes the first token match accepts.
func (s *Store) removeLocked(match func(Token) bool) (Token, error) {
	i := slices.IndexFunc(s.tokens, match)
	if i < 0 {
		return Token{}, ErrNotFound
	}
	tok := s.tokens[i]
	s.tokens = slices.Delete(s.tokens, i, i+1)
	if err := s.saveLocked(); err != nil {
		return Token{}, err
	}
	return tok, nil
}

// checkScopes rejects malformed scopes.
func checkScopes(scopes []string) error {
	for _, sc := range scopes {
		if !scopeRE.MatchString(sc) {
			return fmt.Errorf("invalid scope %q: want <connector>:<access>, <connector>:* or *", sc)
		}
	}
	return nil
}

// SetScopes adds and removes scopes of the token with the given name or ID.
// The secret is unchanged, so clients keep working; a running daemon picks
// the change up on the next request.
func (s *Store) SetScopes(nameOrID string, add, remove []string) (Token, error) {
	if err := checkScopes(append(slices.Clone(add), remove...)); err != nil {
		return Token{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return Token{}, err
	}
	i := slices.IndexFunc(s.tokens, func(t Token) bool { return t.Name == nameOrID || t.ID == nameOrID })
	if i < 0 {
		return Token{}, ErrNotFound
	}
	scopes := slices.DeleteFunc(slices.Clone(s.tokens[i].Scopes), func(sc string) bool { return slices.Contains(remove, sc) })
	for _, sc := range add {
		if !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return Token{}, errors.New("a token needs at least one scope; revoke it instead")
	}
	s.tokens[i].Scopes = scopes
	if err := s.saveLocked(); err != nil {
		return Token{}, err
	}
	return s.tokens[i], nil
}

// Lookup returns the token matching secret: one of its secrets, or a file
// grant of it (see Store.Grant), and when the secret expires (zero for
// never).
func (s *Store) Lookup(secret string) (Token, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return Token{}, time.Time{}, false
	}
	if strings.HasPrefix(secret, GrantPrefix) {
		return s.lookupGrantLocked(secret)
	}
	if !strings.HasPrefix(secret, TokenPrefix) {
		return Token{}, time.Time{}, false
	}
	h := hash(secret)
	for _, t := range s.tokens {
		if t.Hash == h || slices.Contains(t.Sessions, h) {
			return t, time.Time{}, true
		}
	}
	return Token{}, time.Time{}, false
}

// Verifier adapts the store to the SDK's bearer-token middleware. The token
// name becomes TokenInfo.UserID, which the gateway records in the audit log.
// A file grant is accepted only from the access parameter (see WithGrant).
func (s *Store) Verifier() sdkauth.TokenVerifier {
	return func(ctx context.Context, secret string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		if strings.HasPrefix(secret, GrantPrefix) && grantOf(ctx) != secret {
			return nil, fmt.Errorf("%w: a file grant works only in the %s parameter of a file download", sdkauth.ErrInvalidToken, GrantParam)
		}
		t, exp, ok := s.Lookup(secret)
		if !ok {
			return nil, fmt.Errorf("%w: unknown, expired or revoked token", sdkauth.ErrInvalidToken)
		}
		return &sdkauth.TokenInfo{UserID: t.Name, Extra: map[string]any{TokenIDContextKey: t.ID}, Scopes: slices.Clone(t.Scopes), Expiration: exp}, nil
	}
}

// Allows reports whether the granted scopes include the required scope.
func Allows(granted []string, required string) bool {
	connector, _, _ := strings.Cut(required, ":")
	for _, g := range granted {
		if g == "*" || g == required || g == connector+":*" {
			return true
		}
	}
	return false
}

func newSecret() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
