// Package checkout tells the kinds of checkout a dispatch makes on the host apart (ADR 0004, ADR
// 0025), for the two that must agree on it: dispatch, which makes them, and the environment they are
// on the same disk as. What becomes of a run's work is asked of its environment instead
// (environment.Collected.Store).
package checkout

import (
	"os"
	"path/filepath"
)

// IsClone reports whether the checkout at ws, on the host, is a clone of its project (a sandboxed
// run's), as opposed to a workspace or worktree of it (ADR 0004). It is told by the checkout itself:
// a clone owns its store, a `.jj/repo` directory (a workspace's is a file pointing into the
// project's), or, with no .jj, a `.git` directory (a worktree's is a file). A path with neither is no
// clone.
func IsClone(ws string) bool {
	if fi, err := os.Stat(filepath.Join(ws, ".jj", "repo")); err == nil {
		return fi.IsDir()
	}
	if _, err := os.Stat(filepath.Join(ws, ".jj")); err == nil {
		return false
	}
	fi, err := os.Lstat(filepath.Join(ws, ".git"))
	return err == nil && fi.IsDir()
}
