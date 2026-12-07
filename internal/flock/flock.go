// Package flock provides an exclusive, non-blocking file lock so that only
// one Middlebird process at a time holds a connector session.
package flock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock is a held lock.
type Lock struct{ f *os.File }

// Acquire takes an exclusive lock on path, creating it with mode 0600.
func Acquire(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- path is under the data dir
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // #nosec G115 -- fds fit int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return &Lock{f: f}, nil
}

// AcquireDir creates the directory dir (0700) if needed and locks it by
// its file "lock", returning errLocked when another process holds it.
func AcquireDir(dir string, errLocked error) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	l, err := Acquire(filepath.Join(dir, "lock"))
	if errors.Is(err, ErrLocked) {
		return nil, errLocked
	}
	return l, err
}

// Release drops the lock. It is safe to call on a nil Lock.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN) // #nosec G115
	_ = l.f.Close()
}
