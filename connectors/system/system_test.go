package system

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

func TestDevices(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := New(connector.NewRegistry())
	if err := c.Start(ctx, connector.Env{DataDir: connector.DataDir(dir, ID), ServerURL: "https://mac.tailnet.ts.net"}); err != nil {
		t.Fatal(err)
	}
	code, _, err := c.createPairingCode(ctx, CreatePairingCodeInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code.Link, "middlebird://pair?") || !strings.Contains(code.Link, "server=https%3A%2F%2Fmac.tailnet.ts.net") || code.ServerURL != "https://mac.tailnet.ts.net" {
		t.Errorf("pairing code = %+v", code)
	}

	// The app redeems the code (POST /v1/pair) with the same token store.
	tokens, err := auth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tokens.Pair(code.Code, auth.Device{Name: "Laptop", Platform: "macos"}); err != nil {
		t.Fatal(err)
	}
	list, _, err := c.listDevices(ctx, ListDevicesInput{})
	if err != nil || len(list.Devices) != 1 || list.Devices[0].Name != "Laptop" || list.Devices[0].Platform != "macos" {
		t.Fatalf("devices = %+v, %v", list, err)
	}
	if _, _, err := c.revokeDevice(ctx, RevokeDeviceInput{DeviceID: "nope"}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("revoke unknown = %v", err)
	}
	out, _, err := c.revokeDevice(ctx, RevokeDeviceInput{DeviceID: list.Devices[0].ID})
	if err != nil || out.Device.Name != "Laptop" {
		t.Fatalf("revoke = %+v, %v", out, err)
	}
	if ds, err := tokens.Devices(); err != nil || len(ds) != 0 {
		t.Errorf("devices after revoke = %v, %v", ds, err)
	}
	if _, _, err := tokens.Pair(code.Code, auth.Device{Name: "again"}); !errors.Is(err, auth.ErrCode) {
		t.Errorf("code reused: %v", err)
	}
}
