// Package pass serializes bosun's passes (ADR 0015): a non-blocking flock on one lock file in
// bosun's state directory, taken without waiting, so passes never overlap and one that finds
// another running does nothing.
package pass

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// ErrBusy means another pass holds the lock.
var ErrBusy = errors.New("another pass is running")

// Lock takes an exclusive flock on the file at path, creating it and its directory, without
// waiting. It returns ErrBusy when another holder has it, else the function that releases it.
// The lock is the open descriptor's, so the OS frees it when its holder dies.
func Lock(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	// Unlocked before the close: a child being forked holds a copy of the descriptor until its
	// exec, which would keep a lock that only closing releases.
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
