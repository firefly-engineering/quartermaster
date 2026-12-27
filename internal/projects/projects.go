// Package projects is how the worklog and bosun locate a GitHub project's checkout: by
// convention, at <root>/<owner>/<repo>, under a root that defaults to [DefaultRoot], with `~`
// expansion. Both tools read `projects.root` from their config and resolve it the same way.
//
// The package reads neither the environment nor the cwd: main passes the home directory in.
package projects

import (
	"fmt"
	"path/filepath"
	"strings"
)

// DefaultRoot is the root of the checkouts when the config sets none.
const DefaultRoot = "~/src/github.com"

// Expand replaces a leading `~` or `~/` with home, then requires an absolute path: a relative
// one would resolve against the cwd. An empty path stays empty, for "unset".
func Expand(p, home string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home == "" {
			return "", fmt.Errorf("%q needs a home directory, and none is known", p)
		}
		p = filepath.Join(home, p[1:])
	}
	if p != "" && !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not an absolute path", p)
	}
	return p, nil
}

// Checkout is the checkout of repo, an owner/repo, under root: <root>/<owner>/<repo>. It is ""
// when root is unset or repo is not owner/repo.
func Checkout(root, repo string) string {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || root == "" {
		return ""
	}
	return filepath.Join(root, owner, name)
}
