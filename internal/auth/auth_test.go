package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCreateLookupRevoke(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	secret, tok, err := s.Create("claude-code", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, TokenPrefix) {
		t.Errorf("secret %q lacks prefix", secret)
	}

	got, _, ok := s.Lookup(secret)
	if !ok || got.ID != tok.ID {
		t.Fatalf("Lookup = %+v, %v", got, ok)
	}
	if _, _, ok := s.Lookup(secret + "x"); ok {
		t.Error("Lookup accepted a wrong secret")
	}

	// Only the hash is persisted, with owner-only permissions.
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) {
		t.Error("plaintext token written to disk")
	}
	if fi, _ := os.Stat(filepath.Join(dir, FileName)); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, want 0600", fi.Mode().Perm())
	}

	// A second store (e.g. the CLI) sees the token, and its revocation is
	// visible to the first store (the daemon).
	other, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Revoke("claude-code"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Lookup(secret); ok {
		t.Error("revoked token still accepted")
	}
	if _, err := other.Revoke("claude-code"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Revoke missing = %v, want ErrNotFound", err)
	}
}

func TestCreateValidation(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		scopes []string
	}{
		{"", []string{"echo:read"}},
		{"has space", []string{"echo:read"}},
		{"ok", nil},
		{"ok", []string{"Echo:read"}},
		{"ok", []string{"echo"}},
	} {
		if _, _, err := s.Create(tc.name, tc.scopes); err == nil {
			t.Errorf("Create(%q, %v) succeeded, want error", tc.name, tc.scopes)
		}
	}
	if _, _, err := s.Create("dup", []string{"*"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create("dup", []string{"*"}); err == nil {
		t.Error("duplicate name accepted")
	}
}

func TestVerifier(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := s.Create("cli", []string{"echo:*"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Verifier()(context.Background(), secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.UserID != "cli" || len(info.Scopes) != 1 {
		t.Errorf("TokenInfo = %+v", info)
	}
	if _, err := s.Verifier()(context.Background(), "gat_nope", nil); err == nil {
		t.Error("unknown token verified")
	}
}

func TestAllows(t *testing.T) {
	for _, tc := range []struct {
		granted  []string
		required string
		want     bool
	}{
		{[]string{"echo:read"}, "echo:read", true},
		{[]string{"echo:*"}, "echo:read", true},
		{[]string{"*"}, "whatsapp:send", true},
		{[]string{"echo:read"}, "echo:write", false},
		{[]string{"echo:*"}, "whatsapp:read", false},
		{nil, "echo:read", false},
	} {
		if got := Allows(tc.granted, tc.required); got != tc.want {
			t.Errorf("Allows(%v, %q) = %v, want %v", tc.granted, tc.required, got, tc.want)
		}
	}
}

func TestSetScopes(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := s.Create("client", []string{"echo:read", "whatsapp:read"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.SetScopes("client", []string{"gmail:read", "echo:read"}, []string{"whatsapp:read"})
	if err != nil || strings.Join(tok.Scopes, ",") != "echo:read,gmail:read" {
		t.Fatalf("scopes = %v %v", tok.Scopes, err)
	}
	if got, _, ok := s.Lookup(secret); !ok || !slices.Contains(got.Scopes, "gmail:read") {
		t.Errorf("secret no longer works or scope missing: %+v %t", got, ok)
	}
	if _, err := s.SetScopes("client", nil, []string{"echo:read", "gmail:read"}); err == nil {
		t.Error("removing every scope succeeded")
	}
	if _, err := s.SetScopes("nope", []string{"gmail:read"}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing token err = %v", err)
	}
	if _, err := s.SetScopes("client", []string{"Bad Scope"}, nil); err == nil {
		t.Error("bad scope accepted")
	}
}
