package refresh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// beadworkBranch is the branch beadwork keeps its tasks on, and beadworkAuthor the name on every
// commit it writes (`beadwork <beadwork@localhost>`).
const (
	beadworkBranch = "beadwork"
	beadworkAuthor = "beadwork"
)

// jjFix is what a warning about jj suggests adding to `git.private-commits`.
const jjFix = ` | author(exact:"` + beadworkAuthor + `")`

// PrivateWarnings checks, read-only, that each project with a private tracker (ADR 0017) keeps
// its beadwork branch off every remote but the private one, and returns one line per finding;
// none when all is well. It never writes git or jj config and never touches a remote but to list
// its heads. Per project:
//
//   - `git config beadwork.remote` must name the private remote;
//   - no other remote may carry a beadwork branch (`git ls-remote --heads <remote> beadwork`);
//   - in a jj repo with a beadwork bookmark, `git.private-commits` must cover every commit of
//     the branch, or `jj git push --all` would push it. jj judges that, with its own revset
//     engine: the commits of the branch that the setting does not cover are listed by
//     `jj log`, and any is a warning.
func (r Reconciler) PrivateWarnings(ctx context.Context) []string {
	var warns []string
	for _, repo := range slices.Sorted(maps.Keys(r.Projects.PrivateOff)) {
		warns = append(warns, repo+": "+r.Projects.PrivateOff[repo])
	}
	for _, repo := range slices.Sorted(maps.Keys(r.Projects.Repos)) {
		p := r.Projects.Repos[repo].Private
		if p == nil {
			continue
		}
		dir := r.Projects.Project(repo).Path
		if dir == "" {
			warns = append(warns, fmt.Sprintf("%s: no checkout path, so its private tracker's guards were not checked", repo))
			continue
		}
		for _, w := range r.checkPrivate(ctx, dir, p.Remote) {
			warns = append(warns, repo+": "+w)
		}
	}
	return warns
}

// checkPrivate is the findings for the checkout dir whose private remote is remote.
func (r Reconciler) checkPrivate(ctx context.Context, dir, remote string) []string {
	var warns []string
	if r.Git == nil {
		return []string{"git is not available, so its private tracker's guards were not checked"}
	}
	warns = append(warns, r.checkGit(ctx, dir, remote)...)
	if r.JJ != nil {
		warns = append(warns, r.checkJJ(ctx, dir)...)
	}
	return warns
}

// message is what err says, for an *ExitError its stderr: "" is a command that failed silently.
func message(err error) string {
	if exit := (*ExitError)(nil); errors.As(err, &exit) {
		return exit.Message()
	}
	return err.Error()
}

func (r Reconciler) checkGit(ctx context.Context, dir, remote string) []string {
	var warns []string
	out, err := r.Git(ctx, "-C", dir, "config", "beadwork.remote")
	switch got := strings.TrimSpace(string(out)); {
	case err != nil && message(err) != "":
		warns = append(warns, fmt.Sprintf("could not read git config beadwork.remote: %v", err))
	case err != nil || got == "":
		warns = append(warns, fmt.Sprintf("git config beadwork.remote is not set: set it to %q, or bw sync pushes to origin", remote))
	case got != remote:
		warns = append(warns, fmt.Sprintf("git config beadwork.remote is %q, not the private remote %q: bw sync would push the beadwork branch there", got, remote))
	}

	out, err = r.Git(ctx, "-C", dir, "remote")
	if err != nil {
		return append(warns, fmt.Sprintf("could not list the remotes, so no other remote was checked for a beadwork branch: %v", err))
	}
	for _, name := range strings.Fields(string(out)) {
		if name == remote {
			continue
		}
		heads, err := r.Git(ctx, "-C", dir, "ls-remote", "--heads", name, beadworkBranch)
		switch {
		case err != nil:
			warns = append(warns, fmt.Sprintf("could not check remote %q for a beadwork branch: %v", name, err))
		case strings.TrimSpace(string(heads)) != "":
			warns = append(warns, fmt.Sprintf("remote %q carries a beadwork branch, but only %q is the private remote: delete it there", name, remote))
		}
	}
	return warns
}

func (r Reconciler) checkJJ(ctx context.Context, dir string) []string {
	const id = `commit_id ++ "\n"`
	// A project that is no jj repo, or a repo with no beadwork bookmark, has nothing to check:
	// a failing probe skips it, since jj says it is no repo by failing.
	out, err := r.JJ(ctx, "-R", dir, "--ignore-working-copy", "log", "--no-graph", "-T", id,
		"-r", `bookmarks(exact:"`+beadworkBranch+`")`)
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil
	}
	cfg, err := r.JJ(ctx, "-R", dir, "config", "get", "git.private-commits")
	if err != nil {
		return []string{`jj git.private-commits is not set: jj git push --all would push the beadwork branch; set it to 'author(exact:"` + beadworkAuthor + `")'`}
	}
	value := strings.TrimSpace(string(cfg))
	// Whatever the setting is, jj's revset engine says which commits of the branch it leaves out.
	uncovered, err := r.JJ(ctx, "-R", dir, "--ignore-working-copy", "log", "--no-graph", "-T", id,
		"-r", `(::bookmarks(exact:"`+beadworkBranch+`") ~ root()) ~ (`+value+`)`)
	if err != nil {
		return []string{fmt.Sprintf("could not check jj git.private-commits (%s): %v", value, err)}
	}
	if n := len(strings.Fields(string(uncovered))); n > 0 {
		return []string{fmt.Sprintf("jj git.private-commits (%s) leaves %d commit(s) of the beadwork branch pushable by jj git push --all: add `%s` to it", value, n, strings.TrimSpace(jjFix))}
	}
	return nil
}
