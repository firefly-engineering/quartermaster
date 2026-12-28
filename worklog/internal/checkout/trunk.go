package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// IsJJ reports whether project is a jj repository (it has a .jj directory).
func IsJJ(project string) bool {
	fi, err := os.Stat(filepath.Join(project, ".jj"))
	return err == nil && fi.IsDir()
}

// Trunk is the trunk commit of project, a main checkout, and show, which reads a file of it: never
// the working copy. It is trunk as the checkout last fetched it.
func Trunk(ctx context.Context, host hosttools.Tools, project string) (rev string, show func(file string) (string, error), err error) {
	return TrunkOf(ctx, host, project, IsJJ(project))
}

// TrunkOf is Trunk of a project known to be a jj repository or not, which may be on another machine
// than this one, host's programs running there.
func TrunkOf(ctx context.Context, host hosttools.Tools, project string, isJJ bool) (rev string, show func(file string) (string, error), err error) {
	show = func(file string) (string, error) {
		return hosttools.Run(ctx, "git", host.Git, project, "-C", project, "show", rev+":"+file)
	}
	if isJJ {
		jj := func(args ...string) (string, error) {
			return hosttools.Run(ctx, "jj", host.JJ, project, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		}
		rev, err = jj("log", "-r", "trunk()", "--no-graph", "-T", "commit_id")
		show = func(file string) (string, error) { return jj("file", "show", "-r", rev, file) }
	} else {
		rev, err = hosttools.Run(ctx, "git", host.Git, project, "-C", project, "rev-parse", "--verify", "refs/remotes/origin/HEAD^{commit}")
	}
	if err != nil {
		return "", nil, fmt.Errorf("finding trunk: %w", err)
	}
	rev = strings.TrimSpace(rev)
	return rev, show, nil
}

// GitDir is the git directory of project, a main checkout, which holds a jj repository's objects too.
func GitDir(ctx context.Context, host hosttools.Tools, project string, isJJ bool) (string, error) {
	var out string
	var err error
	if isJJ {
		out, err = hosttools.Run(ctx, "jj", host.JJ, project, "-R", project, "--ignore-working-copy", "git", "root")
	} else {
		out, err = hosttools.Run(ctx, "git", host.Git, project, "-C", project, "rev-parse", "--absolute-git-dir")
	}
	return strings.TrimSpace(out), err
}

// LockHash is the hash of a flake.lock that what is made of a project's devshell is kept by.
func LockHash(lock []byte) string {
	sum := sha256.Sum256(lock)
	return hex.EncodeToString(sum[:])
}
