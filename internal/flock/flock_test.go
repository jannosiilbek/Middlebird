package flock

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	a, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire = %v, want ErrLocked", err)
	}
	a.Release()
	b, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	b.Release()
	var nilLock *Lock
	nilLock.Release()
}

func TestAcquireDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	errBusy := errors.New("busy")
	l, err := AcquireDir(dir, errBusy)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := AcquireDir(dir, errBusy); err != errBusy { //nolint:errorlint // the very error passed in
		t.Fatalf("second AcquireDir = %v, want errBusy", err)
	}
}
