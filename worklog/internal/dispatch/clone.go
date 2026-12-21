package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// excluded is what a clone keeps out of version control (ADR 0025): the worker's report file
// lives there, and a commit that took it would carry it to the remote.
const excluded = ".quartermaster/"

// IsClone reports whether the checkout at ws is a clone of its project (a sandboxed run's), as
// opposed to a workspace or worktree of it (ADR 0004). It is told by the checkout itself: a clone
// owns its store, a `.jj/repo` directory (a workspace's is a file pointing into the project's),
// or, with no .jj, a `.git` directory (a worktree's is a file). A path with neither is no clone.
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

// IsJJ reports whether dir is a jj repository (it has a .jj directory).
func IsJJ(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".jj"))
	return err == nil && fi.IsDir()
}

// cloneWorkspace makes ws a clone of project's remote over HTTPS, for a sandboxed run: colocated
// with `jj git clone` when the project has .jj, else with `git clone` on a new branch name (a jj
// clone makes no bookmark: the worker does). ws must be free: a checkout already there is
// workspace's to reuse.
func (d Dispatcher) cloneWorkspace(ctx context.Context, project, ws, name string) (reused bool, err error) {
	if err := free(ws); err != nil {
		return false, err
	}
	isJJ := IsJJ(project)
	remote, err := d.origin(ctx, project, isJJ)
	if err != nil {
		return false, err
	}
	remote = HTTPSURL(remote)
	if isJJ {
		_, err = d.run(ctx, "jj", d.JJ, project, "git", "clone", "--colocate", remote, ws)
	} else {
		_, err = d.run(ctx, "git", d.Git, project, "clone", remote, ws)
	}
	if err == nil {
		err = exclude(ws)
	}
	if err == nil && !isJJ {
		_, err = d.run(ctx, "git", d.Git, ws, "-C", ws, "switch", "-c", name)
	}
	if err != nil {
		return false, errors.Join(err, os.RemoveAll(ws))
	}
	return false, nil
}

// origin is the URL of project's origin remote.
func (d Dispatcher) origin(ctx context.Context, project string, isJJ bool) (string, error) {
	if !isJJ {
		out, err := d.run(ctx, "git", d.Git, project, "-C", project, "remote", "get-url", "origin")
		return strings.TrimSpace(out), err
	}
	out, err := d.run(ctx, "jj", d.JJ, project, "-R", project, "--ignore-working-copy", "git", "remote", "list")
	if err != nil {
		return "", err
	}
	if u, ok := RemoteURL(out, "origin"); ok {
		return u, nil
	}
	return "", fmt.Errorf("%s has no origin remote to clone: a sandboxed run works in a clone of it", project)
}

// RemoteURL finds the remote name in the output of `jj git remote list`, `<name> <url>` lines,
// and returns its URL.
func RemoteURL(list, name string) (string, bool) {
	for _, line := range strings.Split(list, "\n") {
		if n, u, ok := strings.Cut(strings.TrimSpace(line), " "); ok && n == name {
			return strings.TrimSpace(u), true
		}
	}
	return "", false
}

// exclude adds excluded to the clone's .git/info/exclude, which jj honours in a colocated clone.
func exclude(ws string) error {
	path := filepath.Join(ws, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		old = append(old, '\n')
	}
	return os.WriteFile(path, append(old, excluded+"\n"...), 0o644)
}

// HTTPSURL is raw with an SSH GitHub remote, `git@github.com:o/r.git` or
// `ssh://git@github.com/o/r.git`, rewritten to its HTTPS form; any other URL is returned as it
// is, as a sandboxed run holds no SSH key, but what is not GitHub's is not guessed.
func HTTPSURL(raw string) string {
	const host = "github.com"
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() != host || u.Path == "" {
			return raw
		}
		return "https://" + host + u.Path
	}
	if strings.Contains(raw, "://") {
		return raw
	}
	// The scp-like form: [user@]host:path, with no scheme and no slash before the colon.
	hostPart, path, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(hostPart, "/") {
		return raw
	}
	if _, h, found := strings.Cut(hostPart, "@"); found {
		hostPart = h
	}
	if hostPart != host || path == "" {
		return raw
	}
	return "https://" + host + "/" + strings.TrimPrefix(path, "/")
}
