package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// pollInterval is how often a waiting mutator retries the lock.
const pollInterval = 20 * time.Millisecond

// runLockFile is the lock serialising runs' intake and publish beside vault.lock (spec §7).
const runLockFile = "run.lock"

// prep checks the vault path and jj availability, returning the vault directory, whether Repo
// is a jj repo, and the lock timeout.
func (e *Engine) prep() (vault string, isJJ bool, timeout time.Duration, err error) {
	if !filepath.IsAbs(e.Repo) {
		return "", false, 0, fmt.Errorf("vault repo %q is not an absolute path", e.Repo)
	}
	vault = filepath.Join(e.Repo, e.Dir)
	isJJ = isDir(filepath.Join(e.Repo, ".jj"))
	if isJJ && e.Host.JJ == nil {
		return "", false, 0, fmt.Errorf("%s is a jj repo, but jj was not found", e.Repo)
	}
	timeout = e.LockTimeout
	if timeout == 0 {
		timeout = DefaultLockTimeout
	}
	return vault, isJJ, timeout, nil
}

// LockRun takes an exclusive flock on `<vault>/.quartermaster/worklog/locks/run.lock`
// and waits until it is free or ctx ends, returning the function that releases it. It ensures
// `.quartermaster/` is ignored before creating the lock file. The lock is separate from
// vault.lock, so mutations proceed freely while it is held; its lock order with MutateFiles is
// always run.lock first, then vault.lock. The OS frees the lock when its holder dies
// (spec §7, §11).
func (e *Engine) LockRun(ctx context.Context) (func(), error) { return e.lockBeside(ctx, runLockFile) }

// LockEnvironment is LockRun on `environment-<name>.lock`, the lock of the configured environment
// called name, which a fresh dispatch into it holds while its count of the runs there must stand
// (spec §7). It is apart from the run lock: neither waits for the other. Like it, it comes before
// vault.lock. A caller never holds both.
func (e *Engine) LockEnvironment(ctx context.Context, name string) (func(), error) {
	return e.lockBeside(ctx, "environment-"+name+".lock")
}

// LockMachine is LockEnvironment on `machine-<name>.lock`, the lock of the configured machine called
// name. A fresh dispatch takes those of every machine with a cap on it that it may go to, in the order of
// their names, and keeps the chosen one's. A caller never holds one with any other but vault.lock, which
// they come before.
func (e *Engine) LockMachine(ctx context.Context, name string) (func(), error) {
	return e.lockBeside(ctx, "machine-"+name+".lock")
}

// lockBeside takes the lock file beside vault.lock, as LockRun says.
func (e *Engine) lockBeside(ctx context.Context, file string) (func(), error) {
	vault, isJJ, timeout, err := e.prep()
	if err != nil {
		return nil, err
	}
	added, err := e.ensureIgnored(ctx, timeout)
	if err != nil {
		return nil, err
	}
	if added && isJJ {
		unlockVault, err := lock(ctx, filepath.Join(vault, lockDir, lockFile), timeout)
		if err != nil {
			return nil, err
		}
		err = e.commit(ctx, timeout, "chore(vault): ignore "+ignoreEntry, ".gitignore")
		unlockVault()
		if err != nil {
			return nil, err
		}
	}
	return lockWithWait(ctx, filepath.Join(vault, lockDir, file), 0, e.onLockWait)
}

// lock takes an exclusive flock on the file at path, creating it and its directory, and
// returns the function that releases it. It waits up to timeout (forever when timeout <= 0), or
// until ctx ends. The lock is the open descriptor's, so the OS frees it when its holder dies
// (spec §11).
func lock(ctx context.Context, path string, timeout time.Duration) (func(), error) {
	return lockWithWait(ctx, path, timeout, nil)
}

// lockWithWait is lock, calling onWait once if the lock is already held.
func lockWithWait(ctx context.Context, path string, timeout time.Duration, onWait func()) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flock(ctx, f, timeout, onWait); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Unlocked before the close: a child being forked holds a copy of the descriptor until its
	// exec, which would keep a lock that only closing releases.
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// flock takes an exclusive flock on f, polling until timeout (when > 0) or the end of ctx.
func flock(ctx context.Context, f *os.File, timeout time.Duration, onWait func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var deadline <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	notified := false
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		if errors.Is(err, syscall.EWOULDBLOCK) && !notified && onWait != nil {
			notified = true
			onWait()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return ErrLockTimeout
		case <-tick.C:
		}
	}
}
