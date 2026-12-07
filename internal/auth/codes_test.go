package auth

import (
	"context"
	"errors"
	"testing"
)

func TestPairAndRevokeDevice(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := NewCode(dir)
	if err != nil {
		t.Fatal(err)
	}
	secret, tok, err := s.Pair(code, Device{Name: "Casey's iPhone", Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Name != "device-casey-s-iphone" || tok.Device == nil || tok.Device.Platform != "ios" || tok.Scopes[0] != "*" {
		t.Errorf("token = %+v", tok)
	}
	if got, _, ok := s.Lookup(secret); !ok || got.ID != tok.ID {
		t.Errorf("Lookup = %+v, %v", got, ok)
	}
	// A code works once.
	if _, _, err := s.Pair(code, Device{Name: "again"}); !errors.Is(err, ErrCode) {
		t.Errorf("reused code: %v, want ErrCode", err)
	}
	// The same name again gets a numbered token name.
	code, _, _ = NewCode(dir)
	if _, tok2, err := s.Pair(code, Device{Name: "Casey's iPhone"}); err != nil || tok2.Name != "device-casey-s-iphone-2" {
		t.Errorf("second pairing = %+v, %v", tok2, err)
	}
	_, normal, err := s.Create("api-client", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := s.Devices()
	if err != nil || len(ds) != 2 {
		t.Fatalf("Devices = %d, %v", len(ds), err)
	}
	if _, err := s.RevokeDevice(normal.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoking a normal API client as a device: %v", err)
	}
	if _, err := s.RevokeDevice(tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Lookup(secret); ok {
		t.Error("revoked device still accepted")
	}
}

func TestGrant(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := s.Create("app", []string{"inbox:read"})
	if err != nil {
		t.Fatal(err)
	}
	g, exp, err := s.Grant("app")
	if err != nil {
		t.Fatal(err)
	}
	if g2, _, _ := s.Grant("app"); g2 != g {
		t.Error("grants within one window differ, so file URLs would not cache")
	}
	got, gotExp, ok := s.Lookup(g)
	if !ok || got.ID != tok.ID || !gotExp.Equal(exp) {
		t.Fatalf("Lookup(grant) = %+v, %v, %v", got, gotExp, ok)
	}
	if _, _, ok := s.Lookup(g[:len(g)-2] + "xx"); ok {
		t.Error("tampered grant accepted")
	}

	// The verifier takes a grant only from the access parameter.
	v := s.Verifier()
	if _, err := v(context.Background(), g, nil); err == nil {
		t.Error("grant accepted as a bearer token")
	}
	info, err := v(WithGrant(context.Background(), g), g, nil)
	if err != nil || info.UserID != "app" || info.Expiration.IsZero() {
		t.Errorf("verify grant = %+v, %v", info, err)
	}

	// A new store reads the same key; revoking the token ends its grants.
	other, _ := Open(dir)
	if _, _, ok := other.Lookup(g); !ok {
		t.Error("grant rejected by a second store")
	}
	if _, err := other.Revoke("app"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Lookup(g); ok {
		t.Error("grant of a revoked token accepted")
	}
}
