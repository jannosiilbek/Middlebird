package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
)

// File grants let a page load files without a header: an <img src>, a
// link that opens an attachment in another app. A client that signs in
// with a bearer token (the desktop and mobile apps) asks for a grant and
// puts it in the access parameter of file downloads. A grant acts as its
// token, only for file downloads (the gateway enforces that) and only
// until it expires; revoking the token ends it too. It is an HMAC, so the
// server stores nothing per grant.

const (
	// GrantPrefix marks file grants.
	GrantPrefix = "gaf_"
	// GrantParam is the query parameter that carries a grant.
	GrantParam = "access"
	// grantWindow is how long a grant is valid at least. Grants are cut
	// on window boundaries, so a client gets the same grant (and the same
	// file URLs, which browsers cache) for a whole window.
	grantWindow = time.Hour
	// grantKeyFile holds the key grants are signed with.
	grantKeyFile = "grant.key"
)

// Grant returns a file grant for the token named name and when it
// expires: at the end of the window after the current one.
func (s *Store) Grant(name string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(); err != nil {
		return "", time.Time{}, err
	}
	i := slices.IndexFunc(s.tokens, func(t Token) bool { return t.Name == name })
	if i < 0 {
		return "", time.Time{}, ErrNotFound
	}
	key, err := s.grantKeyLocked()
	if err != nil {
		return "", time.Time{}, err
	}
	exp := time.Now().UTC().Truncate(grantWindow).Add(2 * grantWindow)
	body := s.tokens[i].ID + "." + strconv.FormatInt(exp.Unix(), 10)
	return GrantPrefix + body + "." + sign(key, body), exp, nil
}

// lookupGrantLocked returns the token a valid, unexpired grant acts as.
func (s *Store) lookupGrantLocked(grant string) (Token, time.Time, bool) {
	body, sig, ok := cutLast(strings.TrimPrefix(grant, GrantPrefix), ".")
	if !ok {
		return Token{}, time.Time{}, false
	}
	id, unix, ok := strings.Cut(body, ".")
	n, err := strconv.ParseInt(unix, 10, 64)
	if !ok || err != nil || time.Now().Unix() >= n {
		return Token{}, time.Time{}, false
	}
	key, err := s.grantKeyLocked()
	if err != nil || !hmac.Equal([]byte(sig), []byte(sign(key, body))) {
		return Token{}, time.Time{}, false
	}
	i := slices.IndexFunc(s.tokens, func(t Token) bool { return t.ID == id })
	if i < 0 {
		return Token{}, time.Time{}, false
	}
	return s.tokens[i], time.Unix(n, 0), true
}

// grantKeyLocked loads the signing key, creating it on first use.
func (s *Store) grantKeyLocked() ([]byte, error) {
	if s.grantKey != nil {
		return s.grantKey, nil
	}
	path := filepath.Join(filepath.Dir(s.path), grantKeyFile)
	b, err := os.ReadFile(path) // #nosec G304 -- a fixed file in the data dir
	switch {
	case err == nil && len(b) == 32:
	case err == nil || errors.Is(err, os.ErrNotExist):
		b = make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		if err := atomicfile.Write(path, b); err != nil {
			return nil, fmt.Errorf("write the grant key: %w", err)
		}
	default:
		return nil, fmt.Errorf("read the grant key: %w", err)
	}
	s.grantKey = b
	return b, nil
}

func sign(key []byte, body string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

type grantKey struct{}

// WithGrant marks ctx as that of a request whose access parameter carries
// grant. The token verifier accepts a grant only there, so a grant cannot
// stand in for a token as a bearer header.
func WithGrant(ctx context.Context, grant string) context.Context {
	return context.WithValue(ctx, grantKey{}, grant)
}

func grantOf(ctx context.Context) string {
	g, _ := ctx.Value(grantKey{}).(string)
	return g
}
