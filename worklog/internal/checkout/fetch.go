package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// FetchWait is how long FetchTrunk may take when nothing else says.
const FetchWait = time.Minute

// FetchTrunk brings the default branch of project, a main checkout, up to date with origin, so that Trunk is
// origin's, and no other branch. The working copy stays as it is, in jj its commit too. It asks nobody
// anything and gives up after wait; an error leaves trunk as last fetched. A jj project whose trunk() is not
// where that branch of origin was last fetched, as with unpushed commits on it or another remote's, is one.
func FetchTrunk(ctx context.Context, host hosttools.Tools, project string, wait time.Duration) error {
	fetching, cancel := context.WithTimeout(hosttools.Unasking(ctx), wait)
	defer cancel()
	err := fetchTrunk(fetching, host, project)
	if err != nil && ctx.Err() == nil && errors.Is(fetching.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("fetching origin took longer than %s", wait)
	}
	return err
}

func fetchTrunk(ctx context.Context, host hosttools.Tools, project string) error {
	isJJ := IsJJ(project)
	trunk, _, err := TrunkOf(ctx, host, project, isJJ)
	if err != nil {
		if !isJJ {
			err = fmt.Errorf("%w: git finds it by refs/remotes/origin/HEAD, which `git fetch origin` and then `git remote set-head origin --auto` in %s set", err, project)
		}
		return err
	}
	store, err := GitDir(ctx, host, project, isJJ)
	if err != nil {
		return err
	}
	git := func(args ...string) (string, error) {
		return hosttools.Run(ctx, "git", host.Git, project, append([]string{"--git-dir", store}, args...)...)
	}
	branch := DefaultBranch(ctx, host, project, store, trunk, isJJ, git)
	if branch == "" {
		return errors.New("its default branch on origin is not known")
	}
	ref := "refs/heads/" + branch
	if !isJJ {
		_, err := git("fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "origin", "+"+ref+":refs/remotes/origin/"+branch)
		return err
	}
	// jj takes a branch that origin does not have for one deleted there, and would delete trunk here.
	out, err := git("ls-remote", "origin", ref)
	if err != nil {
		return err
	}
	head := ""
	for line := range strings.Lines(out) {
		if id, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && name == ref {
			head = id
		}
	}
	if head == "" {
		return fmt.Errorf("origin has no branch %s", branch)
	}
	jj := func(args ...string) (string, error) {
		return hosttools.Run(ctx, "jj", host.JJ, project, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
	}
	exactly := "exact:" + strconv.Quote(branch)
	// jj's own view is asked, not git's refs, which it may not have imported.
	fetched := func() (string, error) {
		return jj("log", "--no-graph", "-r", "remote_bookmarks("+exactly+`, remote=exact:"origin")`, "-T", "commit_id")
	}
	have, err := fetched()
	if err != nil {
		return err
	}
	// Fetching would leave a trunk() that is a local bookmark with commits of its own conflicted, and so no
	// trunk at all, and would not move one that is another remote's.
	if have != trunk {
		return fmt.Errorf("jj's trunk() is not where %s of origin was last fetched", branch)
	}
	if have == head {
		return nil
	}
	if _, err = jj("git", "fetch",
		// With what a rewritten branch leaves behind abandoned, the developer's work on it would be rebased.
		"--config", "git.abandon-unreachable-commits=false",
		// A working-copy commit that was merged would be immutable, and get a new one on top.
		"--config", `revset-aliases."immutable_heads()"="none()"`,
		// Nothing jj may write here is worth a question of the signing agent's.
		"--config", "signing.behavior=drop",
		"--remote", "origin", "--branch", exactly); err != nil {
		return err
	}
	// Not head: the branch may have moved since origin was asked.
	if have, err = fetched(); err != nil {
		return err
	}
	now, _, err := TrunkOf(ctx, host, project, true)
	if err == nil && now != have {
		err = fmt.Errorf("%s of origin was fetched, and jj's trunk() did not follow it: does the bookmark track it?", branch)
	}
	return err
}

// DefaultBranch identifies the default branch on origin of project, whose git directory is store, verified to
// exist under refs/remotes/origin/ by refs, which runs git where these are read; "" is none. For a jj project,
// its trunk() alias takes precedence over git's origin/HEAD (which may be stale); candidates matching
// trunk are preferred, then any origin branch at trunk (preferring main, master, trunk).
func DefaultBranch(ctx context.Context, host hosttools.Tools, project, store, trunk string, isJJ bool, refs func(args ...string) (string, error)) string {
	originCommit := func(b string) (string, bool) {
		if b == "" || strings.HasPrefix(b, "qm/") {
			return "", false
		}
		out, err := refs("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b+"^{commit}")
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(out), true
	}
	var candidates []string
	if isJJ {
		if out, err := hosttools.Run(ctx, "jj", host.JJ, project, "-R", project, "--ignore-working-copy", "config", "get", `revset-aliases."trunk()"`); err == nil {
			if b := trunkAliasBranch(out); b != "" {
				candidates = append(candidates, b)
			}
		}
	}
	if out, err := hosttools.Run(ctx, "git", host.Git, project, "--git-dir", store, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if b, ok := strings.CutPrefix(strings.TrimSpace(out), "refs/remotes/origin/"); ok && b != "" {
			candidates = append(candidates, b)
		}
	}
	var fallback string
	for _, b := range candidates {
		commit, ok := originCommit(b)
		if !ok {
			continue
		}
		if commit == trunk {
			return b
		}
		if fallback == "" {
			fallback = b
		}
	}
	out, err := refs("for-each-ref", "--points-at", trunk, "--format=%(refname:lstrip=3)", "refs/remotes/origin/")
	if err == nil {
		var branches []string
		for _, line := range strings.Split(out, "\n") {
			if b := strings.TrimSpace(line); b != "" && b != "HEAD" && !strings.HasPrefix(b, "qm/") {
				branches = append(branches, b)
			}
		}
		for _, pref := range []string{"main", "master", "trunk"} {
			if slices.Contains(branches, pref) {
				return pref
			}
		}
		if len(branches) > 0 {
			return branches[0]
		}
	}
	return fallback
}

// trunkAliasBranch extracts a branch name from a jj revset-aliases."trunk()" value such as
// "main@origin", "\"release/1\"@origin", or "main". Complex revsets and other remotes return "".
func trunkAliasBranch(s string) string {
	s = strings.TrimSpace(s)
	if before, remote, ok := strings.Cut(s, "@"); ok {
		if remote != "origin" {
			return ""
		}
		s = before
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" || strings.ContainsAny(s, " \t\n()|&~") {
		return ""
	}
	return s
}
