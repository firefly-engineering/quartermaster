// Package filelock is an exclusive lock between processes, by a file: what the environments and the
// machines hold while they make something of theirs that two processes must not make at once.
package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrHeld is a lock that another holds.
var ErrHeld = errors.New("another holds the lock")

// Try is Lock, but an ErrHeld when another holds it.
func Try(path string) (release func(), err error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Lock tries before it waits, so this takes a free lock and waits for no other
	if release, err = Lock(ctx, path); errors.Is(err, context.Canceled) {
		err = ErrHeld
	}
	return release, err
}

// Lock waits, until ctx ends, for an exclusive flock on the file at path, making it and its
// directory, and returns its release. The lock is the open descriptor's, so the OS frees it when
// its holder dies.
func Lock(ctx context.Context, path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Unlocked before the close: a child being forked holds a copy of the descriptor until
			// its exec, which would keep a lock that only closing releases.
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
