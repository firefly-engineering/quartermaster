// Package private is a project's private tracker config (`private = { remote }`), shared by the
// worklog's and bosun's (ADR 0017): the remote its beadwork branch is pushed to, the remote's
// checks (it exists and its URL is not origin's) that keep that branch off every other remote,
// and the runners over bw and git.
//
// Like every package but main, it reads neither the environment nor the cwd: git comes in as a
// [Git] and the checkout as a path.
package private

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Origin is the remote a private tracker may never use: the project's public home.
const Origin = "origin"

// Config is `private = { remote = "<name>" }` under a project, in worklog.toml and bosun.toml.
// It has no default: a project with no such key has no private tracker.
type Config struct {
	// Remote is the git remote `bw sync` pushes the beadwork branch to.
	Remote string `toml:"remote"`
}

// Validate reports why c is not a private tracker's config. It is pure: it never reads a
// repo. [Verify] compares the remote's URL with origin's, which needs the checkout.
func (c Config) Validate() error {
	switch {
	case c.Remote == "":
		return errors.New("remote is not set: name the git remote the beadwork branch is pushed to")
	case c.Remote == Origin:
		return fmt.Errorf("remote %q is the project's public remote: name another remote", Origin)
	case strings.HasPrefix(c.Remote, "-") || strings.ContainsFunc(c.Remote, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	}):
		return fmt.Errorf("remote %q is not a remote name", c.Remote)
	}
	return nil
}

// Git runs git with args and returns its standard output. A failing run returns an error.
type Git func(ctx context.Context, args ...string) ([]byte, error)

// MissingRemoteError is a private remote that is not a remote of the checkout. It is not a
// failure to start: the project's private tracker is off, and the caller warns (see [Off]).
type MissingRemoteError struct{ Remote, Dir string }

func (e *MissingRemoteError) Error() string {
	return fmt.Sprintf("private remote %q does not exist in %s, so its private tracker is off", e.Remote, e.Dir)
}

// Off reports whether err is a [MissingRemoteError]: the one Verify failure that turns the
// project's private tracker off instead of refusing to start.
func Off(err error) bool {
	var m *MissingRemoteError
	return errors.As(err, &m)
}

// Verify refuses a private remote that is origin's twin. In the checkout dir it lists the
// remotes with `git remote`: a remote not among them is a [MissingRemoteError]. It then reads
// the URL of remote and of origin with `git remote get-url` and refuses a remote whose URL is
// origin's. Origin missing from dir is fine: nothing to collide with. A remote list it cannot
// read fails closed. It runs once the config is loaded, from main, because loading reads no
// repo (ADR 0017).
func Verify(ctx context.Context, git Git, dir, remote string) error {
	list, err := git(ctx, "-C", dir, "remote")
	if err != nil {
		return fmt.Errorf("private remote %q: cannot list the remotes of %s: %w", remote, dir, err)
	}
	if !slices.Contains(strings.Fields(string(list)), remote) {
		return &MissingRemoteError{Remote: remote, Dir: dir}
	}
	url, err := git(ctx, "-C", dir, "remote", "get-url", remote)
	if err != nil {
		return fmt.Errorf("private remote %q: cannot read its URL in %s: %w", remote, dir, err)
	}
	origin, err := git(ctx, "-C", dir, "remote", "get-url", Origin)
	if err != nil {
		return nil
	}
	if sameURL(string(url), string(origin)) {
		return fmt.Errorf("private remote %q has origin's URL %s: the beadwork branch would be pushed to the public repo",
			remote, strings.TrimSpace(string(origin)))
	}
	return nil
}

// sameURL reports whether a and b name one repo, ignoring surrounding space, a trailing slash
// and a `.git` suffix.
func sameURL(a, b string) bool { return normalize(a) == normalize(b) }

func normalize(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimRight(u, "/")
	return strings.TrimSuffix(u, ".git")
}
