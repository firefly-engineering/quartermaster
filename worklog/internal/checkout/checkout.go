// Package checkout tells the kinds of checkout a dispatch makes on the host apart (ADR 0004, ADR
// 0025): [IsClone] reports whether a checkout has a store of its own, for the two that must agree
// on it—dispatch, which makes them, and sandbox, the environment on the same disk. What else asks
// whose store a run's commits are in asks its environment (environment.Collected.Store).
//
// trunk.go reads a main checkout's trunk and the files there, and computes [LockHash], the hash
// of a `flake.lock` that playpen's devshell cache and a vm's template are kept by. fetch.go brings that
// trunk up to date with origin ([FetchTrunk]). identity.go makes the
// files that a worker's own home gets in both: its git and jj identity, signing off, and claude's settings.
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
