package wakit

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogger(t *testing.T) {
	var buf bytes.Buffer
	w := Logger(slog.New(slog.NewJSONHandler(&buf, nil)))
	w.Infof("hello %s", "x")
	w.Debugf("debug %s", "x")
	w.Sub("socket").Warnf("lost %d", 3)
	out := buf.String()
	if strings.Contains(out, "hello") || strings.Contains(out, "debug") || !strings.Contains(out, "lost 3") || !strings.Contains(out, `"module":"socket"`) {
		t.Errorf("whatsmeow output = %s", out)
	}
}

func TestOpenStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "session.db")
	s, err := OpenStore(ctx, path, "test store")
	if err != nil {
		t.Fatal(err)
	}
	dev, err := s.GetFirstDevice(ctx)
	if err != nil || dev.ID != nil {
		t.Fatalf("GetFirstDevice = %v, %v; want a new device", dev, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = OpenStore(ctx, path, "test store"); err != nil { // reopen an existing store
		t.Fatal(err)
	}
	_ = s.Close()
}
