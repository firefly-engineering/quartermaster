package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// ghFake answers gh's REST read of each issue or PR, keyed `owner/repo#N`, with its JSON. A
// question it has no answer for fails the test.
func ghFake(t *testing.T, answers map[string]string) refresh.Runner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		// api repos/<owner>/<name>/issues/<n>
		var parts []string
		if len(args) == 2 && args[0] == "api" {
			parts = strings.Split(args[1], "/")
		}
		if len(parts) != 5 || parts[0] != "repos" || parts[3] != "issues" {
			t.Errorf("gh %v: want gh api repos/<repo>/issues/<n>", args)
			return nil, errors.New("unexpected")
		}
		ref := parts[1] + "/" + parts[2] + "#" + parts[4]
		out, ok := answers[ref]
		if !ok {
			t.Errorf("gh asked about %s", ref)
			return nil, errors.New("unexpected")
		}
		return []byte(out), nil
	}
}

// noRun fails the test if the command it stands in for is run.
func noRun(t *testing.T) func(context.Context, ...string) ([]byte, error) {
	return func(_ context.Context, args ...string) ([]byte, error) {
		t.Errorf("ran %v", args)
		return nil, errors.New("unexpected")
	}
}

const (
	openIssue = `{"state":"open","html_url":"https://github.com/acme/web/issues/14"}`
	mergedPR  = `{"state":"closed","html_url":"https://github.com/acme/web/pull/12","pull_request":{"merged_at":"2026-01-01T00:00:00Z"}}`
	openPR    = `{"state":"open","html_url":"https://github.com/acme/web/pull/12","pull_request":{"merged_at":null}}`
)

// runOf is the ▶ URL a record of the fixture vault has, as setRun makes it.
func runOf(id string) string {
	return note.RunURL("worklog", "abc", fixtureDate, id)
}

// refreshRecords are two records GitHub proves nothing about while their refs are open: web-14,
// an issue being worked on, and login-stack, whose PR is in review.
func refreshRecords(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"web-14":      recordSrc(t, "web-14", "state: IN_PROGRESS\nkind: issue\ntitle: which session store?\nrepo: acme/web\nref: acme/web#14\nrun: "+runOf("web-14")+"\n", "", ""),
		"login-stack": recordSrc(t, "login-stack", "state: IN_REVIEW\nkind: issue\ntitle: login stack\nrepo: acme/web\nref: acme/web#12\nsummary: in review\nrun: "+runOf("login-stack")+"\n", "", ""),
	}
}

// TestRefreshNothingProven refreshes records that GitHub proves nothing about: nothing is
// applied, nothing is written, nothing is committed.
func TestRefreshNothingProven(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, refreshRecords(t))
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if out.Changed || out.Committed || len(out.Applied) != 0 || len(out.SkippedItems) != 2 ||
		out.SkippedItems[0] != (refresh.Skipped{Item: "login-stack", Ref: "acme/web#12", Reason: "acme/web#12 is open"}) ||
		out.SkippedItems[1] != (refresh.Skipped{Item: "web-14", Ref: "acme/web#14", Reason: "acme/web#14 is open"}) {
		t.Errorf("out %+v", out)
	}
}

// TestRefreshMoves applies what GitHub proves, as one write.
func TestRefreshMoves(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, refreshRecords(t))
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || !out.Committed || len(out.Applied) != 1 || out.Applied[0].Item != "login-stack" ||
		out.Applied[0].Summary != "merged https://github.com/acme/web/pull/12" || out.Applied[0].To != "DONE" || len(out.SkippedItems) != 1 {
		t.Errorf("out %+v", out)
	}
	r := d.rec(t, "login-stack")
	if r.State != note.Done || r.Closed != fixtureDate || r.Summary != "merged web#12" || !slices.Equal(r.Links, []string{"https://github.com/acme/web/pull/12"}) {
		t.Errorf("record %+v", r)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
		"worklog(2026-10-16): refresh: login-stack IN_REVIEW to DONE\n") {
		t.Errorf("commit %q", log)
	}
}

// TestRefreshWarnsOfAnUnreadableRecord applies what the readable records prove, and warns of
// the one that does not parse, leaving it as it is.
func TestRefreshWarnsOfAnUnreadableRecord(t *testing.T) {
	t.Parallel()
	recs := refreshRecords(t)
	recs["broken"] = "---\nstate: [unclosed\n---\n"
	d := vaultDeps(t, recs)
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 1 || !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "broken") }) {
		t.Errorf("applied %+v, warnings %q", out.Applied, out.Warnings)
	}
	if got := d.recordFile(t, "broken"); got != recs["broken"] {
		t.Errorf("the unreadable record was rewritten:\n%s", got)
	}
}

// TestRefreshWritesRituals checks refresh's one mutation holds what it proved and the rituals' records.
// (TestRefreshUpdatesRituals covers the rituals; this is the plan and them together.)
func TestRefreshWritesRituals(t *testing.T) {
	t.Parallel()
	fails := true
	d := ritualDeps(t, &fails)
	for id, src := range refreshRecords(t) {
		if err := os.MkdirAll(d.Config.Vault.Repo+"/worklog/items", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.Config.Vault.Repo+"/worklog/items/"+id+".md", []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})), Rex: rex.Client{Run: noRun(t)}}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 1 || !d.hasRecord("ritual-gcloud") {
		t.Errorf("out %+v", out)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
		"worklog(2026-10-16): refresh: login-stack IN_REVIEW to DONE; ritual-gcloud due, ritual-claude due\n") {
		t.Errorf("commit %q", log)
	}
}

// finished is a fresh dispatch's record as it is left: DROPPED, its agent web-13 in pane w1/p1
// of tab w1/t1 (rexAgent's tab 1), its checkout at ws.
func finished(t *testing.T, state, pane, ws string) string {
	t.Helper()
	fm := "state: " + state + "\nkind: issue\ntitle: old form\nrepo: acme/web\nref: acme/web#13\nsummary: superseded by #12\nclosed: 2026-10-15\n"
	if pane != "" {
		fm += "pane: " + pane + "\n"
	}
	if ws != "" {
		fm += "ws: " + ws + "\n"
	}
	return recordSrc(t, "old-form", fm, "", "")
}

// TestRefreshClosesFinishedDispatch closes a DONE or DROPPED record's fresh dispatch tab once its
// agent is idle or done, or gone, and drops its pane; it leaves a running agent, a renamed one
// and a session's pane alone (spec §9.2, §11). The refresh package tests each case; this checks
// the wiring through the verb: the tab closes, the record changes, the commit says so.
func TestRefreshClosesFinishedDispatch(t *testing.T) {
	t.Parallel()
	const tabClose = "close w1/t1\n"
	const ws = "/ws/acme/web/issue-13"
	for _, c := range []struct {
		name  string
		state string
		pane  string
		setup func(fakeRex)    // rex's state
		close bool             // tab close is called
		apply *refresh.Applied // what refresh reports applied; nil for nothing
		skip  string           // what it reports skipped, "" for nothing
	}{
		{name: "idle", state: "DROPPED", pane: "w1/p1", close: true,
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-13", "idle", ws, 1)) },
			apply: &refresh.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED", Pane: "w1/p1", Tab: "w1/t1", Workspace: ws}},
		{name: "a DONE record", state: "DONE", pane: "w1/p1", close: true,
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-13", "idle", ws, 1)) },
			apply: &refresh.Applied{Item: "old-form", Ref: "acme/web#13", From: "DONE", To: "DONE", Pane: "w1/p1", Tab: "w1/t1", Workspace: ws}},
		{name: "its pane gone", state: "DROPPED", pane: "w1/p1",
			setup: func(h fakeRex) { h.agents() },
			apply: &refresh.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED", Pane: "w1/p1", Workspace: ws}},
		{name: "working", state: "DROPPED", pane: "w1/p1",
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-13", "working", ws, 1)) },
			skip:  "its worker web-13 in pane w1/p1 is working: its tab closes once it is idle or done"},
		{name: "renamed", state: "DROPPED", pane: "w1/p1",
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "mine", "idle", ws, 1)) },
			skip:  `its worker in pane w1/p1 is named "mine", not as its dispatch named it, so it keeps its tab`},
		{name: "the close fails", state: "DROPPED", pane: "w1/p1", close: true,
			setup: func(h fakeRex) {
				h.agents(rexAgent("omp", "web-13", "idle", ws, 1))
				h.fail("close", "")
			},
			skip: "closing tab w1/t1 of pane w1/p1: rex api call session.close_window: close failed; retried next refresh"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newFakeRex(t)
			c.setup(h)
			src := finished(t, c.state, c.pane, ws)
			d := vaultDeps(t, map[string]string{"old-form": src})
			// The checkout is gone already: removing it prunes the project's worktrees.
			rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, nil)), Rex: h.Client(),
				Git:      func(context.Context, ...string) ([]byte, error) { return nil, nil },
				Projects: config.Projects{Root: "/src"}}
			out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
			if err != nil {
				t.Fatal(err)
			}
			if closed := strings.Contains(h.Writes(), tabClose); closed != c.close {
				t.Errorf("tab closed: %v, want %v; calls:\n%s", closed, c.close, h.Writes())
			}
			var applied []refresh.Applied
			if c.apply != nil {
				applied = []refresh.Applied{*c.apply}
			}
			if !slices.EqualFunc(out.Applied, applied, func(a, b refresh.Applied) bool {
				return a.Item == b.Item && a.Ref == b.Ref && a.From == b.From && a.To == b.To && a.Pane == b.Pane && a.Tab == b.Tab && a.Workspace == b.Workspace
			}) {
				t.Errorf("applied %+v, want %+v", out.Applied, applied)
			}
			var skip string
			for _, s := range out.SkippedItems {
				if s.Item == "old-form" {
					skip = s.Reason
				}
			}
			if skip != c.skip {
				t.Errorf("skipped %q, want %q", skip, c.skip)
			}
			r := d.rec(t, "old-form")
			if c.apply != nil {
				if r.Pane != "" || r.WS != "" {
					t.Errorf("record %+v: want its pane and its checkout dropped", r)
				}
				headline := "old-form pane w1/p1 dropped checkout removed"
				if c.apply.Tab != "" {
					headline = "old-form tab w1/t1 closed checkout removed"
				}
				if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
					"worklog(2026-10-16): refresh: "+headline+"\n") {
					t.Errorf("commit %q", log)
				}
			} else if got := d.recordFile(t, "old-form"); got != src {
				t.Errorf("a record refresh left alone changed:\n%s", got)
			}
		})
	}
}

// checkoutDeps is deps with jj and git, and a project acme/web under projects.root: a jj repo,
// or a git one, with one commit. Its fresh checkout for issue 13 is ws, made as dispatch makes
// it, and the vault's DROPPED record old-form records it alone, its tab closed already.
func checkoutDeps(t *testing.T, vcs string) (d Deps, project, ws string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, ws = filepath.Join(root, "src", "acme", "web"), filepath.Join(root, "ws", "acme", "web", "issue-13")
	d = vaultDeps(t, map[string]string{"old-form": finished(t, "DROPPED", "", ws)})
	d.Config.Projects.Root = filepath.Join(root, "src")
	if d.Git, err = exec.LookPath("git"); err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}
	for _, dir := range []string{project, filepath.Dir(ws)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if vcs == "jj" {
		d.jj(t, "git", "init", project)
		d.jj(t, "-R", project, "commit", "-m", "init")
		d.jj(t, "-R", project, "workspace", "add", "--name", "issue-13", ws)
	} else {
		d.git(t, "init", "-q", project)
		d.git(t, "-C", project, "commit", "-q", "--allow-empty", "-m", "init")
		d.git(t, "-C", project, "worktree", "add", "-q", "-b", "issue-13", ws)
	}
	return d, project, ws
}

func (d Deps) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(d.Git, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Env = d.Env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// refreshCheckout refreshes d, which GitHub proves nothing about and whose records rex is never
// asked about, and returns what it reports for the dropped record: applied, or skipped and why.
func (d Deps) refreshCheckout(t *testing.T) (applied *refresh.Applied, skip string) {
	t.Helper()
	rec := d.reconciler()
	rec.Tracker, rec.Rex = tracker.NewGitHub(ghFake(t, nil)), rex.Client{Run: noRun(t)}
	out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range out.Applied {
		if a.Item == "old-form" {
			applied = &a
		}
	}
	for _, s := range out.SkippedItems {
		if s.Item == "old-form" {
			skip = s.Reason
		}
	}
	return applied, skip
}

// checkRemoved checks that a refresh removed ws and dropped it from the record, and committed that.
func (d Deps) checkRemoved(t *testing.T, applied *refresh.Applied, skip, ws string) {
	t.Helper()
	if want := (refresh.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED", Workspace: ws}); applied == nil ||
		applied.Item != want.Item || applied.Ref != want.Ref || applied.From != want.From || applied.To != want.To ||
		applied.Pane != "" || applied.Workspace != want.Workspace || skip != "" {
		t.Errorf("applied %+v, skipped %q; want %+v", applied, skip, want)
	}
	if r := d.rec(t, "old-form"); r.WS != "" || r.Pane != "" {
		t.Errorf("the record still holds its checkout: %+v", r)
	}
	if _, err := os.Lstat(ws); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", ws, err)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
		"worklog(2026-10-16): refresh: old-form checkout removed\n") {
		t.Errorf("commit %q", log)
	}
}

// TestRefreshRemovesFinishedCheckout removes a DONE or DROPPED record's fresh checkout once its
// tab is closed: a jj workspace snapshotted, forgotten and deleted; a git worktree removed, never
// forced, so a dirty one stays until the next refresh finds it clean. Its issue-<N> branch
// stays (spec §9.2, §11).
func TestRefreshRemovesFinishedCheckout(t *testing.T) {
	t.Parallel()
	t.Run("jj", func(t *testing.T) {
		t.Parallel()
		d, project, ws := checkoutDeps(t, "jj")
		if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		applied, skip := d.refreshCheckout(t)
		d.checkRemoved(t, applied, skip, ws)
		if list := d.jj(t, "-R", project, "workspace", "list", "-T", `name ++ "\n"`); list != "default\n" {
			t.Errorf("workspaces:\n%s", list)
		}
		// The snapshot kept the work no one committed.
		if got := d.jj(t, "-R", project, "log", "--no-graph", "-r", `files(root:"work.txt")`, "-T", `"found\n"`); got != "found\n" {
			t.Errorf("work.txt in %q", got)
		}
	})
	t.Run("jj, stale after a rebase", func(t *testing.T) {
		t.Parallel()
		d, project, ws := checkoutDeps(t, "jj")
		if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		d.jj(t, "-R", ws, "status")
		// Rewriting its commit from another workspace, as linearising a stack does, leaves it stale.
		if err := os.WriteFile(filepath.Join(project, "other.txt"), []byte("other\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		d.jj(t, "-R", project, "commit", "-m", "other")
		d.jj(t, "-R", project, "rebase", "-r", filepath.Base(ws)+"@", "-d", "@-")
		// Written after its last snapshot, so only the stale working copy holds it.
		if err := os.WriteFile(filepath.Join(ws, "late.txt"), []byte("late\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		applied, skip := d.refreshCheckout(t)
		d.checkRemoved(t, applied, skip, ws)
		for _, f := range []string{"work.txt", "late.txt"} {
			if got := d.jj(t, "-R", project, "log", "--no-graph", "-r", `files(root:"`+f+`")`, "-T", `"found\n"`); !strings.Contains(got, "found") {
				t.Errorf("%s in no commit", f)
			}
		}
	})
	t.Run("jj, its directory gone", func(t *testing.T) {
		t.Parallel()
		d, project, ws := checkoutDeps(t, "jj")
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		applied, skip := d.refreshCheckout(t)
		d.checkRemoved(t, applied, skip, ws)
		if list := d.jj(t, "-R", project, "--ignore-working-copy", "workspace", "list", "-T", `name ++ "\n"`); list != "default\n" {
			t.Errorf("workspaces:\n%s", list)
		}
	})
	t.Run("git, dirty then clean", func(t *testing.T) {
		t.Parallel()
		d, project, ws := checkoutDeps(t, "git")
		if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		applied, skip := d.refreshCheckout(t)
		if applied != nil || !strings.HasPrefix(skip, "removing checkout "+ws+": git ") ||
			!strings.Contains(skip, "contains modified or untracked files") || !strings.HasSuffix(skip, "; retried next refresh") {
			t.Errorf("applied %+v, skipped %q", applied, skip)
		}
		if r := d.rec(t, "old-form"); r.WS != ws {
			t.Errorf("a checkout that stays dropped from its record: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(ws, "work.txt")); err != nil {
			t.Fatal(err)
		}
		// Committed, the work leaves the tree clean, and the next refresh removes it.
		d.git(t, "-C", ws, "add", "work.txt")
		d.git(t, "-C", ws, "commit", "-q", "-m", "work")
		applied, skip = d.refreshCheckout(t)
		d.checkRemoved(t, applied, skip, ws)
		if got := d.git(t, "-C", project, "show", "issue-13:work.txt"); got != "work\n" {
			t.Errorf("issue-13:work.txt %q", got)
		}
	})
	t.Run("git, its directory gone", func(t *testing.T) {
		t.Parallel()
		d, project, ws := checkoutDeps(t, "git")
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		applied, skip := d.refreshCheckout(t)
		d.checkRemoved(t, applied, skip, ws)
		if list := d.git(t, "-C", project, "worktree", "list"); strings.Contains(list, ws) {
			t.Errorf("worktrees:\n%s", list)
		}
		d.git(t, "-C", project, "rev-parse", "--verify", "-q", "issue-13")
	})
}

// TestRefreshWarnsOfPrivateTracker shows a private tracker's unguarded branch and a failed sync
// as warnings, and a guarded one as none.
func TestRefreshWarnsOfPrivateTracker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, bwRemote string
		syncFails      bool
		want           []string
	}{
		{"all well", "private\n", false, nil},
		{"git config names origin", "origin\n", false, []string{`acme/web: git config beadwork.remote is "origin", not the private remote "private"`}},
		{"sync failed", "private\n", true, []string{"acme/web: bw sync failed, so its private tracker may be stale or unpushed: bw: offline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := vaultDeps(t, refreshRecords(t))
			d.Beadwork = tracker.NewSyncedBeadwork(tracker.NewBeadwork(func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[0] == "sync" && tc.syncFails {
					return nil, errors.New("offline")
				}
				return []byte("[]"), nil
			}, func(string) (string, error) { return "/co/acme/web", nil }))
			if _, err := d.Beadwork.Ready(t.Context(), "acme/web", tracker.Filter{}); err != nil {
				t.Fatal(err)
			}
			git := func(_ context.Context, args ...string) ([]byte, error) {
				switch strings.Join(args[2:], " ") {
				case "config beadwork.remote":
					return []byte(tc.bwRemote), nil
				case "remote":
					return []byte("private\n"), nil
				}
				t.Errorf("git %v", args)
				return nil, errors.New("unexpected")
			}
			rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})),
				Rex: rex.Client{Run: noRun(t)}, Git: git,
				Projects: config.Projects{Repos: map[string]config.Project{"acme/web": {Path: "/co/acme/web", Private: &private.Config{Remote: "private"}}}}}
			out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Warnings) != len(tc.want) {
				t.Fatalf("warnings %q, want %q", out.Warnings, tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(out.Warnings[i], w) {
					t.Errorf("warning %d = %q, want %q", i, out.Warnings[i], w)
				}
			}
		})
	}
}

// TestRefreshClosesPrivateTask closes the task of a DONE record through bw once, and shows a bw
// failure as a warning naming the task, with the refresh itself succeeding.
func TestRefreshClosesPrivateTask(t *testing.T) {
	t.Parallel()
	task := recordSrc(t, "bw1", "state: DONE\nkind: issue\ntitle: settled, cookies only\nrepo: acme/web\nref: beadwork:acme/web/bw-a1b2\nclosed: 2026-10-15\n", "", "")
	for _, closeFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "closes", true: "bw fails"}[closeFails], func(t *testing.T) {
			t.Parallel()
			d := vaultDeps(t, map[string]string{"bw1": task})
			var mu sync.Mutex
			var closes []string
			d.Beadwork = tracker.NewSyncedBeadwork(tracker.NewBeadwork(func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch args[0] {
				case "show":
					return []byte(`{"id":"bw-a1b2","title":"t","status":"open"}`), nil
				case "close":
					mu.Lock()
					defer mu.Unlock()
					closes = append(closes, strings.Join(args, " "))
					if closeFails {
						return nil, errors.New("disk full")
					}
				}
				return nil, nil
			}, func(string) (string, error) { return "/co/acme/web", nil }))
			rec := refresh.Reconciler{Tracker: tracker.Router{GitHub: tracker.NewGitHub(ghFake(t, nil)), Beadwork: d.Beadwork},
				Rex: rex.Client{Run: noRun(t)}}
			out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"close bw-a1b2 --reason worklog record bw1 is DONE"}; !slices.Equal(closes, want) {
				t.Errorf("closes %q, want %q", closes, want)
			}
			switch {
			case closeFails && (len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "beadwork:acme/web/bw-a1b2") || !strings.Contains(out.Warnings[0], "disk full")):
				t.Errorf("warnings %q", out.Warnings)
			case !closeFails && len(out.Warnings) != 0:
				t.Errorf("warnings %q", out.Warnings)
			}
		})
	}
}

// TestRefreshWritesTriageCandidates keeps a project's triage candidates as records of kind
// triage, through the real writer, in a vault with no items directory yet; a second refresh
// changes nothing, and a project whose tracker fails warns while the others are written.
func TestRefreshWritesTriageCandidates(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	d.Config.Projects.Repos = map[string]config.Project{"acme/web": {}, "acme/infra": {}}
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "acme/web", N: 31}, Title: "login page crashes"})
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "acme/web", N: 32}, Title: "ready one", Labels: []string{tracker.Label}})
	gh.FailTriage("acme/infra", errors.New("gh: rate limited"))
	rec := d.reconciler()
	rec.Sources = tracker.Router{GitHub: gh}
	rec.Tracker = tracker.Router{GitHub: gh}
	out, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 1 || out.Applied[0].Item != "web-31" || out.Applied[0].To != "TODO" {
		t.Fatalf("applied %+v", out.Applied)
	}
	if !slices.Contains(out.Warnings, "acme/infra: triage candidates from gh: gh: rate limited") {
		t.Errorf("warnings %q", out.Warnings)
	}
	r := d.rec(t, "web-31")
	if r.Kind != "triage" || r.State != note.Todo || r.Title != "login page crashes" || r.Ref.URL() != "https://github.com/acme/web/issues/31" {
		t.Errorf("record %+v", r)
	}
	got := d.recordFile(t, "web-31")
	again, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Applied) != 0 || again.Changed {
		t.Errorf("a second refresh applied %+v", again.Applied)
	}
	if got2 := d.recordFile(t, "web-31"); got2 != got {
		t.Errorf("a second refresh rewrote the record:\n%s", got2)
	}
}

// TestRefreshWarnsBelowBudgetFloor reads the rate-limit budget through a fake gh: below the
// floor refresh warns and still applies what GitHub proves; above it, no warning.
func TestRefreshWarnsBelowBudgetFloor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		remaining int
		warns     bool
	}{{"below", 100, true}, {"above", 4000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := vaultDeps(t, refreshRecords(t))
			answers := ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})
			gh := func(ctx context.Context, args ...string) ([]byte, error) {
				if strings.Join(args, " ") == "api rate_limit" {
					return []byte(fmt.Sprintf(`{"resources":{"core":{"limit":5000,"remaining":%d,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000}}}`, tc.remaining)), nil
				}
				return answers(ctx, args...)
			}
			rec := refresh.Reconciler{Tracker: tracker.NewGitHub(gh), GH: gh, Rex: rex.Client{Run: noRun(t)}}
			out, err := d.refreshWith(t.Context(), RefreshInput{}, rec)
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Applied) == 0 {
				t.Errorf("refresh did not run: %+v", out)
			}
			got := slices.ContainsFunc(out.Warnings, func(w string) bool {
				return strings.Contains(w, "rate-limit budget is low (core 100/5000 left")
			})
			if got != tc.warns {
				t.Errorf("budget warning = %v, want %v: %q", got, tc.warns, out.Warnings)
			}
		})
	}
}

// TestRefreshBackfillsRun: after a refresh every open record has its ▶ link, whatever its kind
// and whether it has a prompt; a finished record is left as it is.
func TestRefreshBackfillsRun(t *testing.T) {
	t.Parallel()
	recs := refreshRecords(t)
	for id, src := range map[string]string{
		"pick-store": "state: WAITING\nkind: decision\ntitle: pick the store\n",
		"odd-pr":     "state: TODO\nkind: triage\ntitle: place this\nrepo: acme/web\n",
		"old":        "state: DONE\nkind: issue\ntitle: old\nrepo: acme/web\n",
	} {
		recs[id] = recordSrc(t, id, src, "", "")
	}
	d := vaultDeps(t, recs)
	rec := refresh.Reconciler{Tracker: tracker.NewGitHub(ghFake(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})), Rex: rex.Client{Run: noRun(t)}}
	if _, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pick-store", "odd-pr", "web-14", "login-stack"} {
		if r := d.rec(t, id); r.Run != runOf(id) {
			t.Errorf("%s: run %q, want %q", id, r.Run, runOf(id))
		}
	}
	if r := d.rec(t, "old"); r.Run != "" {
		t.Errorf("a finished record got a run: %q", r.Run)
	}
	// The next refresh has nothing to write.
	out, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil || out.Changed {
		t.Errorf("second refresh: %v %+v", err, out)
	}
}

// TestRefreshUntrustsCheckout: the refresh tool hands the config's trust files to the reconciler,
// so a removed checkout is dropped from them.
func TestRefreshUntrustsCheckout(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	d.Config.Harness = map[string]config.Harness{"agy": {Kind: "antigravity", TrustFile: "/agy/settings.json"}}
	if got := d.reconciler().TrustFiles; !slices.Equal(got, []string{"/agy/settings.json"}) {
		t.Errorf("trust files %q", got)
	}
}

// TestRefreshHeldPublishCommitsOnce: a held publish is returned in RefreshOutput.Held on every
// refresh, writes its summary to the record on the first, and makes no vault commit on a second
// refresh held for the same reason.
func TestRefreshHeldPublishCommitsOnce(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, run.ReportFile), reportBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7",
			"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\n"+
				"ws: "+ws+"\nrun: "+runOf("r-7")+"\n", "", ""),
	})
	const agentLine = "Couldn't sign message (signer): agent refused operation"
	rec := refresh.Reconciler{
		Tracker:  tracker.NewGitHub(ghFake(t, map[string]string{"o/r#7": `{"state":"open","html_url":"https://github.com/o/r/issues/7"}`})),
		Rex:      rex.Client{Run: noRun(t)},
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}},
		Run: run.Settings{
			Harnesses: map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}},
			Publish:   func(string) config.Publish { return config.Publish{Deny: config.PublishDenyFloor} },
		},
		GH: func(_ context.Context, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"api", "rate_limit"}) {
				return []byte(`{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000},"graphql":{"limit":5000,"remaining":4000,"reset":1800000000}}}`), nil
			}
			if slices.Equal(args, []string{"api", "repos/o/r"}) {
				return []byte(`{"default_branch":"main"}`), nil
			}
			return noRun(t)(context.Background(), args...)
		},
		Git: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[2] == "ls-remote" {
				return []byte("abc\trefs/heads/feat\n"), nil
			}
			return noRun(t)(context.Background(), args...)
		},
		JJ: func(_ context.Context, _ ...string) ([]byte, error) {
			return nil, errors.New("Signing error\n" + agentLine)
		},
	}

	wantHeld := []refresh.Held{{Item: "r-7", Ref: "o/r#7", Reason: "signing failed: " + agentLine}}
	out1, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !out1.Changed || !out1.Committed || !slices.Equal(out1.Held, wantHeld) {
		t.Fatalf("first refresh: %+v", out1)
	}
	if got, want := d.rec(t, "r-7").Summary, run.HeldPrefix+" signing failed: "+agentLine; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	head1 := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "commit_id")

	out2, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if out2.Changed || out2.Committed || len(out2.Applied) != 0 || !slices.Equal(out2.Held, wantHeld) {
		t.Fatalf("second refresh: %+v", out2)
	}
	if head2 := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "commit_id"); head2 != head1 {
		t.Errorf("second refresh made a vault commit: %s -> %s", head1, head2)
	}
}

// blockingFiler pauses its first File call until released, never deduplicating on its own so any
// overlapping refresh would file a second issue.
type blockingFiler struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (f *blockingFiler) File(_ context.Context, project string, _ tracker.NewIssue) (string, error) {
	n := f.calls.Add(1)
	if n == 1 {
		close(f.entered)
		<-f.release
	}
	return fmt.Sprintf("https://github.com/%s/issues/%d", project, n), nil
}

// TestRefreshSerializesConcurrentFollowups: two refreshes running at once over the same report
// serialize on refresh.lock, so the second waits until the first commits and files no second
// follow-up, while another vault mutation proceeds without waiting on refresh.lock.
func TestRefreshSerializesConcurrentFollowups(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"WAITING","summary":"question: which one?","followups":[{"title":"found bug","body":"details"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, run.ReportFile), reportBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7",
			"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\n"+
				"ws: "+ws+"\nrun: "+runOf("r-7")+"\n", "", ""),
	})
	filer := &blockingFiler{entered: make(chan struct{}), release: make(chan struct{})}
	rec := refresh.Reconciler{
		Tracker:  tracker.NewGitHub(ghFake(t, map[string]string{"o/r#7": `{"state":"open","html_url":"https://github.com/o/r/issues/7"}`})),
		Rex:      rex.Client{Run: noRun(t)},
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {}}},
		Run: run.Settings{
			Harnesses: map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}},
			Filer:     filer,
		},
	}

	type res struct {
		out RefreshOutput
		err error
	}
	first := make(chan res, 1)
	go func() {
		out, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
		first <- res{out, err}
	}()
	<-filer.entered

	// Another vault mutation takes vault.lock without waiting for refresh.lock.
	if _, err := d.actionUpsert(t.Context(), ActionUpsertInput{Date: fixtureDate, ID: "other", Text: "unrelated"}); err != nil {
		t.Fatalf("vault mutation blocked by refresh: %v", err)
	}

	// Start a second refresh while the first is mid-Gather; a timed probe confirms refresh.lock
	// is held and gives an unlocked second refresh time to race into File.
	second := make(chan res, 1)
	go func() {
		out, err := d.refreshWith(t.Context(), RefreshInput{Date: fixtureDate}, rec)
		second <- res{out, err}
	}()
	pctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := d.refreshWith(pctx, RefreshInput{Date: fixtureDate}, rec); !errors.Is(err, context.DeadlineExceeded) {
		close(filer.release)
		t.Fatalf("concurrent probe refresh got %v, want context.DeadlineExceeded", err)
	}
	if got := filer.calls.Load(); got != 1 {
		close(filer.release)
		t.Fatalf("File called %d times while first refresh still in flight, want 1", got)
	}

	close(filer.release)
	r1, r2 := <-first, <-second
	if r1.err != nil {
		t.Fatalf("first refresh: %v", r1.err)
	}
	if r2.err != nil {
		t.Fatalf("second refresh: %v", r2.err)
	}
	if got := filer.calls.Load(); got != 1 {
		t.Errorf("File called %d times total, want 1", got)
	}
	if !r1.out.Changed || len(r1.out.Applied) != 1 || !slices.Equal(r1.out.Applied[0].Followups, []string{"https://github.com/o/r/issues/1"}) {
		t.Errorf("first refresh: %+v", r1.out)
	}
	if r2.out.Changed || len(r2.out.Applied) != 0 {
		t.Errorf("second refresh should see committed state and change nothing: %+v", r2.out)
	}
	got := d.rec(t, "r-7")
	if len(got.Followups) != 1 || got.Followups[0].URL != "https://github.com/o/r/issues/1" || got.Followups[0].Pending {
		t.Errorf("record followups: %+v", got.Followups)
	}
}

// TestReportsIncludesWaitingRecords: `worklog reports` (bosun's pace probe) reports new reports
// for WAITING records whose summary came from a worker's report, and skips hand-set WAITING ones.
func TestReportsIncludesWaitingRecords(t *testing.T) {
	t.Parallel()
	ws := func(name, content string) string {
		dir := filepath.Join(t.TempDir(), "o", "r", name)
		if err := os.MkdirAll(filepath.Join(dir, ".quartermaster"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, run.ReportFile), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	inReview := `{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`
	d := vaultDeps(t, map[string]string{
		"r-asked": recordSrc(t, "r-asked",
			"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\n"+
				"ws: "+ws("issue-1", inReview)+"\nreport: oldhash\nsummary: \"question: which db?\"\n", "", ""),
		"r-hand": recordSrc(t, "r-hand",
			"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\n"+
				"ws: "+ws("issue-2", inReview)+"\nreport: oldhash\nsummary: \"waiting on Bob\"\n", "", ""),
	})
	fakeGit := filepath.Join(t.TempDir(), "git")
	if err := exectest.WriteScript(fakeGit, "#!/bin/sh\nprintf 'abc\\trefs/heads/feat\\n'\n"); err != nil {
		t.Fatal(err)
	}
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.Config.Projects = config.Projects{Root: "/src"}
	d.Git = fakeGit

	got, err := d.Reports(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["r-asked"] == "" {
		t.Errorf("Reports = %v, want only r-asked", got)
	}
}
