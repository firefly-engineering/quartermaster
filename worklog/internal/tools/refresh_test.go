package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// ghFake answers gh's read of each issue or PR, keyed `owner/repo#N`, with its REST JSON, asked
// one at a time or in a batch (ghBatch). A question it has no answer for fails the test.
func ghFake(t *testing.T, answers map[string]string) refresh.Runner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"api", "rate_limit"}) {
			return nil, errors.New("no budget")
		}
		// The owner-wide triage search: no candidates.
		if len(args) == 3 && strings.HasPrefix(args[2], "search/issues?") && strings.Contains(args[2], "state%3Aopen") {
			return []byte(`{"total_count":0,"items":[]}`), nil
		}
		if len(args) > 1 && args[1] == "graphql" {
			return ghBatch(t, answers, args)
		}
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

// ghBatch answers the one GraphQL query that reads several issues or PRs of a repository, as
// refresh's watch asks it, from their REST JSON in answers.
func ghBatch(t *testing.T, answers map[string]string, args []string) ([]byte, error) {
	field := func(name string) string {
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				return v
			}
		}
		return ""
	}
	repo := field("owner") + "/" + field("name")
	nodes := map[string]any{}
	for _, rest := range strings.Split(field("query"), "issueOrPullRequest(number: ")[1:] {
		n, _, _ := strings.Cut(rest, ")")
		out, ok := answers[repo+"#"+n]
		if !ok {
			t.Errorf("gh asked about %s#%s", repo, n)
			return nil, errors.New("unexpected")
		}
		var is struct {
			Title       string `json:"title"`
			URL         string `json:"html_url"`
			State       string `json:"state"`
			PullRequest *struct {
				MergedAt *string `json:"merged_at"`
			} `json:"pull_request"`
		}
		if err := json.Unmarshal([]byte(out), &is); err != nil {
			return nil, err
		}
		typ, key, state := "Issue", "issueState", strings.ToUpper(is.State)
		if is.PullRequest != nil {
			typ, key = "PullRequest", "prState"
			if is.PullRequest.MergedAt != nil {
				state = "MERGED"
			}
		}
		nodes["i"+n] = map[string]any{"__typename": typ, "title": is.Title, "url": is.URL, key: state}
	}
	return json.Marshal(map[string]any{"data": map[string]any{"repository": nodes}})
}

// github stands a fake gh in for d's, answering answers, and a rex that is never asked.
func (d *Deps) github(t *testing.T, answers map[string]string) {
	d.Host.GH = ghExec(ghFake(t, answers))
	d.Host.Rex = rex.Client{Run: noRun(t)}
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
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})
	out, err := d.refresh(t.Context(), RefreshInput{})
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
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})
	out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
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
	if log := d.head(t); !strings.HasPrefix(log,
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
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})
	out, err := d.refresh(t.Context(), RefreshInput{})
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
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})
	out, err := d.refresh(t.Context(), RefreshInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 1 || !d.hasRecord("ritual-gcloud") {
		t.Errorf("out %+v", out)
	}
	if log := d.head(t); !strings.HasPrefix(log,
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
			apply: &refresh.Applied{Applied: run.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED"}, Pane: "w1/p1", Tab: "w1/t1", Workspace: ws}},
		{name: "a DONE record", state: "DONE", pane: "w1/p1", close: true,
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-13", "idle", ws, 1)) },
			apply: &refresh.Applied{Applied: run.Applied{Item: "old-form", Ref: "acme/web#13", From: "DONE", To: "DONE"}, Pane: "w1/p1", Tab: "w1/t1", Workspace: ws}},
		{name: "its pane gone", state: "DROPPED", pane: "w1/p1",
			setup: func(h fakeRex) { h.agents() },
			apply: &refresh.Applied{Applied: run.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED"}, Pane: "w1/p1", Workspace: ws}},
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
			d.github(t, nil)
			d.Host.Rex = h.Client()
			d.Host.Git = ghExec(func(context.Context, ...string) ([]byte, error) { return nil, nil })
			d.Config.Projects = config.Projects{Root: "/src"}
			out, err := d.refresh(t.Context(), RefreshInput{})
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
				if log := d.head(t); !strings.HasPrefix(log,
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
	realVCS(t, &d)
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
	d.onHost(t)
	return d, project, ws
}

// refreshCheckout refreshes d, which GitHub proves nothing about and whose records rex is never
// asked about, and returns what it reports for the dropped record: applied, or skipped and why.
func (d Deps) refreshCheckout(t *testing.T) (applied *refresh.Applied, skip string) {
	t.Helper()
	d.github(t, nil)
	out, err := d.refresh(t.Context(), RefreshInput{})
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
	if want := (refresh.Applied{Applied: run.Applied{Item: "old-form", Ref: "acme/web#13", From: "DROPPED", To: "DROPPED"}, Workspace: ws}); applied == nil ||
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
	if log := d.head(t); !strings.HasPrefix(log,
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
			d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})
			d.Host.Git = ghExec(git)
			// The project is no jj checkout, so jj answers nothing of it.
			d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, ghExec(func(context.Context, ...string) ([]byte, error) { return nil, nil }))
			d.Config.Projects = config.Projects{Repos: map[string]config.Project{"acme/web": {Path: "/co/acme/web", Private: &private.Config{Remote: "private"}}}}
			out, err := d.refresh(t.Context(), RefreshInput{})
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
			d.github(t, nil)
			out, err := d.refresh(t.Context(), RefreshInput{})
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
	d.Config.Projects.Repos = map[string]config.Project{"acme/web": {}, "other/infra": {}}
	d.Host.GH = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		switch {
		case call == "api rate_limit":
			return nil, errors.New("no budget")
		case strings.Contains(call, "user%3Aother"):
			return nil, errors.New("rate limited")
		case strings.HasPrefix(call, "api graphql "):
			return ghBatch(t, map[string]string{"acme/web#31": `{"state":"open","title":"login page crashes","html_url":"https://github.com/acme/web/issues/31"}`}, args)
		case strings.HasPrefix(call, "api --paginate search/issues?") && strings.Contains(call, "user%3Aacme"):
			item := func(n int, title, label string) string {
				return fmt.Sprintf(`{"number":%d,"title":%q,"state":"open","repository_url":"https://api.github.com/repos/acme/web","labels":[%s]}`, n, title, label)
			}
			return []byte(`{"total_count":2,"items":[` + item(31, "login page crashes", "") + "," +
				item(32, "ready one", `{"name":"`+tracker.Label+`"}`) + `]}`), nil
		}
		t.Errorf("gh %s", call)
		return nil, errors.New("unexpected")
	})
	out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 1 || out.Applied[0].Item != "web-31" || out.Applied[0].To != "TODO" {
		t.Fatalf("applied %+v", out.Applied)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "other/infra: triage candidates") && strings.HasSuffix(w, "rate limited")
	}) {
		t.Errorf("warnings %q", out.Warnings)
	}
	r := d.rec(t, "web-31")
	if r.Kind != "triage" || r.State != note.Todo || r.Title != "login page crashes" || r.Ref.URL() != "https://github.com/acme/web/issues/31" {
		t.Errorf("record %+v", r)
	}
	got := d.recordFile(t, "web-31")
	again, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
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
			d.Host.GH, d.Host.Rex = ghExec(gh), rex.Client{Run: noRun(t)}
			out, err := d.refresh(t.Context(), RefreshInput{})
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
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR})
	if _, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate}); err != nil {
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
	out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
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
	if got := d.reconciler(fixtureDate).TrustFiles; !slices.Equal(got, []string{"/agy/settings.json"}) {
		t.Errorf("trust files %q", got)
	}
}

// reportedRun is a vault whose one record, r-7, has a sandboxed run with an IN_REVIEW report, of which
// every jj command of the publisher fails with fails.
func reportedRun(t *testing.T, fails error) Deps {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), reportBytes, 0o644); err != nil {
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
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}}
	issue := ghFake(t, map[string]string{"o/r#7": `{"state":"open","html_url":"https://github.com/o/r/issues/7"}`})
	other := func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"api", "rate_limit"}) {
			return []byte(`{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000},"graphql":{"limit":5000,"remaining":4000,"reset":1800000000}}}`), nil
		}
		if slices.Equal(args, []string{"api", "repos/o/r"}) {
			return []byte(`{"default_branch":"main"}`), nil
		}
		return noRun(t)(context.Background(), args...)
	}
	d.Host.GH = ghExec(func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 1 && (args[1] == "graphql" || strings.HasPrefix(args[1], "repos/o/r/issues/")) ||
			len(args) == 3 && strings.HasPrefix(args[2], "search/issues?") {
			return issue(ctx, args...)
		}
		return other(ctx, args...)
	})
	d.Host.Git = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 4 && args[2] == "ls-remote" {
			return []byte("abc\trefs/heads/feat\n"), nil
		}
		return noRun(t)(context.Background(), args...)
	})
	d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, ghExec(func(_ context.Context, _ ...string) ([]byte, error) {
		return nil, fails
	}))
	d.Host.Rex = rex.Client{Run: noRun(t)}
	d.onHost(t)
	return d
}

// TestRefreshHeldPublishCommitsOnce: a held publish is returned in RefreshOutput.Held on every
// refresh, writes its summary to the record on the first, and makes no vault commit on a second
// refresh held for the same reason.
func TestRefreshHeldPublishCommitsOnce(t *testing.T) {
	t.Parallel()
	const agentLine = "Couldn't sign message (signer): agent refused operation"
	d := reportedRun(t, errors.New("Signing error\n"+agentLine))
	wantHeld := []refresh.Held{{Item: "r-7", Ref: "o/r#7", Reason: "signing failed: " + agentLine,
		Repo: "o/r", Why: "the signing agent refused to sign", Since: "2026-12-24 10:00:00"}}
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	d.Now = func() time.Time { return at }
	out1, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
	if err != nil {
		t.Fatal(err)
	}
	if !out1.Changed || !out1.Committed || !slices.Equal(out1.Held, wantHeld) {
		t.Fatalf("first refresh: %+v", out1)
	}
	if got, want := d.rec(t, "r-7").Summary, run.HeldPrefix+" signing failed: "+agentLine; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	head1 := len(d.commits(t))

	out2, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
	if err != nil {
		t.Fatal(err)
	}
	if out2.Changed || out2.Committed || len(out2.Applied) != 0 || !slices.Equal(out2.Held, wantHeld) {
		t.Fatalf("second refresh: %+v", out2)
	}
	if head2 := len(d.commits(t)); head2 != head1 {
		t.Errorf("second refresh made a vault commit: %d -> %d commits", head1, head2)
	}

	// Past the default of [refresh] held_after it is overdue, written once.
	at = at.Add(31 * time.Minute)
	wantHeld[0].Overdue = true
	for i, writes := range []bool{true, false} {
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		if err != nil || out.Changed != writes || !slices.Equal(out.Held, wantHeld) {
			t.Fatalf("overdue refresh %d: %v, %+v", i+1, err, out)
		}
	}
	if v, err := recordView(d.rec(t, "r-7")); err != nil || !v.HoldOverdue {
		t.Errorf("read says %+v, %v", v, err)
	}
}

// TestRefreshReportsWaits: a run whose next step finds its environment not prepared for the project is in
// RefreshOutput.Waits with both, beside its warning, on every refresh that finds it so.
func TestRefreshReportsWaits(t *testing.T) {
	t.Parallel()
	lacks := &environment.NotReadyError{Environment: "far", Repo: "o/r", Lacks: "guests with no agy", First: "add it"}
	d := reportedRun(t, lacks)
	want := []refresh.Wait{{Item: "r-7", Ref: "o/r#7", Repo: "o/r", Environment: "far", Reason: lacks.Error()}}
	for range 2 {
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(out.Waits, want) || !strings.Contains(strings.Join(out.Warnings, "\n"), "r-7: waits: ") {
			t.Errorf("waits %+v, warnings %q", out.Waits, out.Warnings)
		}
	}
}

// TestRefreshReportsWaitsOnAMachine: what a run on another machine waits for is that machine, named beside the
// environment its record names.
func TestRefreshReportsWaitsOnAMachine(t *testing.T) {
	t.Parallel()
	d := reportedRun(t, &environment.NotReadyError{Machine: "shirka", Repo: "o/r", Lacks: "no devshell built"})
	out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Waits) != 1 || out.Waits[0].Machine != "shirka" || out.Waits[0].Repo != "o/r" ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "`worklog environment prepare --machine shirka o/r`") {
		t.Errorf("waits %+v, warnings %q", out.Waits, out.Warnings)
	}
}

// blockingFiler is a gh that files follow-up issues, pausing its first filing until released,
// and never finding one filed already, so any overlapping refresh would file a second.
type blockingFiler struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (f *blockingFiler) gh(t *testing.T) func(context.Context, ...string) ([]byte, error) {
	issue := ghFake(t, map[string]string{"o/r#7": `{"state":"open","html_url":"https://github.com/o/r/issues/7"}`})
	return func(ctx context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		switch {
		case call == "api rate_limit", strings.Contains(call, "/issues?"):
			return []byte("[]"), nil
		case strings.HasPrefix(call, "api --method POST repos/o/r/issues "):
			n := f.calls.Add(1)
			if n == 1 {
				close(f.entered)
				<-f.release
			}
			return fmt.Appendf(nil, `{"number":%d,"html_url":"https://github.com/o/r/issues/%d"}`, n, n), nil
		case strings.Contains(call, "/labels"):
			return []byte("{}"), nil
		}
		return issue(ctx, args...)
	}
}

// TestRefreshSerializesConcurrentFollowups: two refreshes running at once over the same report
// serialize on the run lock, so the second waits until the first commits and files no second
// follow-up, while another vault mutation proceeds without waiting on the run lock.
func TestRefreshSerializesConcurrentFollowups(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-7")
	reportBytes := []byte(`{"state":"WAITING","summary":"question: which one?","followups":[{"title":"found bug","body":"details"}]}`)
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), reportBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	d := vaultDeps(t, map[string]string{
		"r-7": recordSrc(t, "r-7",
			"state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nharness: box\n"+
				"ws: "+ws+"\nrun: "+runOf("r-7")+"\n", "", ""),
		// It has its ▶ link: either refresh may be the one to give a record that lacks one its link.
		"other": recordSrc(t, "other", "state: TODO\nkind: action\ntitle: before\ncheckbox: true\nrun: "+runOf("other")+"\n", "", ""),
	})
	filer := &blockingFiler{entered: make(chan struct{}), release: make(chan struct{})}
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.Config.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {}}}
	d.Host.GH, d.Host.Rex = ghExec(filer.gh(t)), rex.Client{Run: noRun(t)}
	d.onHost(t)

	type res struct {
		out RefreshOutput
		err error
	}
	first := make(chan res, 1)
	go func() {
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		first <- res{out, err}
	}()
	<-filer.entered

	// Another vault mutation takes vault.lock without waiting for the run lock.
	if _, err := d.actionUpsert(t.Context(), ActionUpsertInput{Date: fixtureDate, ID: "other", Text: "unrelated"}); err != nil {
		t.Fatalf("vault mutation blocked by refresh: %v", err)
	}

	// Start a second refresh while the first is mid-Gather; a timed probe confirms the run lock
	// is held and gives an unlocked second refresh time to race into File.
	second := make(chan res, 1)
	go func() {
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		second <- res{out, err}
	}()
	pctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := d.refresh(pctx, RefreshInput{Date: fixtureDate}); !errors.Is(err, context.DeadlineExceeded) {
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
		if err := os.WriteFile(filepath.Join(dir, publish.ReportFile), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	inReview := `{"state":"IN_REVIEW","summary":"done","changes":[{"bookmark":"feat","title":"t","body":"b"}]}`
	d := vaultDeps(t, map[string]string{
		"r-asked": recordSrc(t, "r-asked",
			"state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\n"+
				"ws: "+ws("issue-1", inReview)+"\nreport: oldhash\nphase: question\nsummary: \"question: which db?\"\n", "", ""),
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
	d.Host.Git = hosttools.Program(fakeGit, nil)

	d.onHost(t)
	got, err := d.Reports(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["r-asked"] == "" {
		t.Errorf("Reports = %v, want only r-asked", got)
	}
}

// A record waiting since before the phase was a key gets it from a refresh, so that the next one
// reads what its answered worker reports; one that waits by hand is left alone.
func TestRefreshBackfillsPhase(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-1")
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(`{"state":"WAITING","summary":"question: which port?"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const front = "state: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\nreport: oldhash\nrun: obsidian://run\nchanged: 2026-01-02\n"
	d := vaultDeps(t, map[string]string{
		"r-old":  recordSrc(t, "r-old", front+"waiting_since: 2026-01-02 10:00:00\nws: "+ws+"\nsummary: \"question: which db?\"\n", "", ""),
		"r-hand": recordSrc(t, "r-hand", front+"summary: waiting on Bob\n", "", ""),
	})
	d.github(t, nil)
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.onHost(t)
	refresh := func() RefreshOutput {
		t.Helper()
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	refresh()
	if r := d.rec(t, "r-old"); r.Phase != record.PhaseQuestion || r.Summary != "question: which db?" || r.Changed != "2026-01-02" {
		t.Errorf("first refresh: %+v", r)
	}
	refresh()
	if r := d.rec(t, "r-old"); r.Phase != record.PhaseQuestion || r.Summary != "question: which port?" {
		t.Errorf("second refresh: %+v", r)
	}
	if out := refresh(); out.Changed {
		t.Errorf("third refresh wrote: %+v", out)
	}
	if r := d.rec(t, "r-hand"); r.Phase != "" || r.Changed != "2026-01-02" {
		t.Errorf("by hand: %+v", r)
	}
}

// refresh, publish and reports look at a run with the one reconciler, which has the decision module
// and each decision's own threshold.
func TestReconcilerDecisions(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, nil)
	if got := d.reconciler(fixtureDate).Run.Decisions; got.Module.Backend != nil || got.WorthReworking != nil || got.NothingNew != nil {
		t.Errorf("by default: %+v", got)
	}
	worth, nothing := 0.7, 0.9
	d.Decisions = decision.Module{Backend: &decision.Claude{}}
	d.Config.Decisions = config.Decisions{WorthReworking: &worth, NothingNew: &nothing}
	if got := d.reconciler(fixtureDate).Run.Decisions; got.Module.Backend != d.Decisions.Backend || *got.WorthReworking != worth || *got.NothingNew != nothing {
		t.Errorf("configured: %+v", got)
	}
}

// TestRefreshReportsKeptTabs checks the wiring through the refresh verb: a DONE record whose
// agent is working past refresh.kept_tab_after appears in KeptTabs with its reason and Since
// without making a vault commit; one under the time does not; one whose agent is idle has its
// tab closed.
func TestRefreshReportsKeptTabs(t *testing.T) {
	t.Parallel()
	const ws = "/ws/acme/web/issue-13"
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	h := newFakeRex(t)
	h.agents(rexAgent("claude", "web-13", "working", ws, 1))

	d := vaultDeps(t, map[string]string{"old-form": finished(t, "DONE", "w1/p1", ws)})
	d.github(t, nil)
	d.Host.Rex = h.Client()
	d.Host.Git = ghExec(func(context.Context, ...string) ([]byte, error) { return nil, nil })
	d.Config.Projects = config.Projects{Root: "/src"}
	d.Config.Refresh.KeptTabAfter = config.Duration(10 * time.Minute)
	d.StateDir = t.TempDir()
	d.Now = func() time.Time { return now }

	out1, err := d.refresh(t.Context(), RefreshInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out1.KeptTabs) != 0 || out1.Changed {
		t.Fatalf("at t0: %+v", out1)
	}
	commitsAfterFirst := len(d.commits(t))

	now = t0.Add(11 * time.Minute)
	out2, err := d.refresh(t.Context(), RefreshInput{})
	if err != nil {
		t.Fatal(err)
	}
	want := []refresh.KeptTab{{
		Item:   "old-form",
		Ref:    "acme/web#13",
		Reason: "its worker web-13 in pane w1/p1 is working: its tab closes once it is idle or done",
		Since:  t0,
	}}
	if len(out2.KeptTabs) != 1 || out2.KeptTabs[0].Item != want[0].Item || out2.KeptTabs[0].Ref != want[0].Ref ||
		out2.KeptTabs[0].Reason != want[0].Reason || !out2.KeptTabs[0].Since.Equal(want[0].Since) {
		t.Fatalf("at t0+11m: KeptTabs = %+v, want %+v", out2.KeptTabs, want)
	}
	if out2.Changed || out2.Committed || len(d.commits(t)) != commitsAfterFirst {
		t.Errorf("reporting a kept tab made a vault commit: %+v", out2)
	}

	h.agents(rexAgent("claude", "web-13", "idle", ws, 1))
	now = t0.Add(12 * time.Minute)
	out3, err := d.refresh(t.Context(), RefreshInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out3.KeptTabs) != 0 || !strings.Contains(h.Writes(), "close w1/t1\n") {
		t.Fatalf("once idle: KeptTabs = %+v, writes:\n%s", out3.KeptTabs, h.Writes())
	}
}

// A machine that does not answer is told once, with its records, which stay as they are.
func TestRefreshUnanswered(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, map[string]string{
		"session-store": sessionStore(t, "pane: w1/p1\nws: /work/o/r/session-store\nmachine: shirka\npane_machine: shirka\n", "web"),
	}, newFakeRex(t))
	d.github(t, map[string]string{"acme/web#14": openIssue})
	d.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: "/work"}}
	m := machinetest.New(nil)
	m.Client = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no route") }}
	d.Machines = map[string]machine.Machine{"shirka": m}
	before := d.rec(t, "session-store")
	out, err := d.refresh(t.Context(), RefreshInput{})
	if err != nil || len(out.Unanswered) != 1 || out.Unanswered[0].Machine != "shirka" || !slices.Equal(out.Unanswered[0].Items, []string{"session-store"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if strings.Contains(strings.Join(out.Warnings, "\n"), "shirka") || len(out.Applied) != 0 {
		t.Errorf("applied %+v, warnings %q", out.Applied, out.Warnings)
	}
	if after := d.rec(t, "session-store"); after.State != before.State || after.Pane != before.Pane || after.Phase != before.Phase {
		t.Errorf("moved: %+v", after)
	}
}

// The warning is of the default identity's budget: there is none when its projects are skipped.
func TestRefreshBudgetWarning(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{})
	d.github(t, nil)
	d.Host.GH = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		if !slices.Equal(args, []string{"api", "rate_limit"}) {
			t.Errorf("gh %v", args)
		}
		return []byte(`{"resources":{"core":{"limit":5000,"remaining":100,"reset":1}}}`), nil
	})
	d.Config.Identity = map[string]identity.Identity{"work": identitytest.LoggedIn(t, "work")}
	for _, tt := range []struct {
		skip []string
		want bool
	}{{nil, true}, {[]string{"work"}, true}, {[]string{"", "work"}, false}} {
		out, err := d.refresh(t.Context(), RefreshInput{SkipIdentities: tt.skip})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(out.Warnings, "\n"), "rate-limit budget is low"); got != tt.want {
			t.Errorf("skipping %q: warned %v, want %v: %q", tt.skip, got, tt.want, out.Warnings)
		}
	}
}

// The records of a skipped identity's projects stay as they are, whatever GitHub would prove, those of a project
// that only its owner's table covers too. A name that is no identity's is refused, rather than the projects it was
// meant for reconciled.
func TestRefreshSkips(t *testing.T) {
	t.Parallel()
	recs := refreshRecords(t)
	// One with neither the run link nor the phase that a refresh gives.
	recs["web-15"] = recordSrc(t, "web-15", "state: WAITING\nkind: issue\ntitle: old\nrepo: acme/web\nsummary: \"question: which?\"\n", "", "")
	d := vaultDeps(t, recs)
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": mergedPR})
	d.Config.Identity = map[string]identity.Identity{"work": identitytest.LoggedIn(t, "work")}
	skips := func(name string) {
		t.Helper()
		out, err := d.refresh(t.Context(), RefreshInput{SkipIdentities: []string{name}})
		if err != nil || out.Changed || len(out.Applied) != 0 || len(out.SkippedItems) != 0 {
			t.Errorf("skipping %q: out %+v, %v", name, out, err)
		}
	}
	skips("") // no table covers acme/web
	d.Config.Projects.Wildcards = map[string]config.Project{"acme": {Identity: new("work")}}
	skips("work")
	if _, err := d.refresh(t.Context(), RefreshInput{SkipIdentities: []string{"wrok"}}); err == nil || !strings.Contains(err.Error(), "no [identity.wrok]") {
		t.Errorf("an unknown identity: %v", err)
	}
	if out, err := d.refresh(t.Context(), RefreshInput{SkipIdentities: []string{""}}); err != nil || !out.Changed {
		t.Errorf("not skipped: out %+v, %v", out, err)
	}
}

// For a Jira ticket whose run has two or more branches, refresh reads each branch's pull requests as the
// project's GitHub identity, never the default one's (which only reads the rate-limit budget), and reports a
// failed read without falling back. A project on the default identity works as before.
func TestRefreshJiraBranchesAsProjectIdentity(t *testing.T) {
	t.Parallel()
	const (
		pr5JSON = `{"state":"closed","html_url":"https://github.com/o/r/pull/5","body":"Part 1 of ENG-1","pull_request":{"merged_at":"2026-01-01T00:00:00Z"}}`
		b1JSON  = `[{"html_url":"https://github.com/o/r/pull/5","state":"closed","merged_at":"2026-01-01T00:00:00Z","body":"Part 1 of ENG-1"}]`
		b2JSON  = `[{"html_url":"https://github.com/o/r/pull/6","state":"closed","merged_at":"2026-01-02T00:00:00Z","body":"Fixes [ENG-1](https://acme.atlassian.net/browse/ENG-1)"}]`
		budget  = `{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000}}}`
	)
	jiraCfg := &config.JiraProject{Project: "acme/ENG", InProgress: "In Progress", InReview: "In Review", Done: "Done"}
	newDeps := func(t *testing.T, id *string) (Deps, *trackertest.JiraServer) {
		t.Helper()
		rec := recordSrc(t, "e",
			"state: IN_REVIEW\nkind: issue\ntitle: stacked\nrepo: o/r\nref: jira:acme/ENG-1\n"+
				"pr: https://github.com/o/r/pull/5\nbranches: [part-1, part-2]\nrun: "+runOf("e")+"\n", "", "")
		d := vaultDeps(t, map[string]string{"e": rec})
		srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Status: "In Review"})
		d.Jira = srv.Tracker()
		d.Host.Rex = rex.Client{Run: noRun(t)}
		d.Config.Projects.Repos = map[string]config.Project{"o/r": {Identity: id, Jira: jiraCfg}}
		return d, srv
	}
	answerProject := func(t *testing.T, calls *[]string, branchErr error) refresh.Runner {
		return func(_ context.Context, args ...string) ([]byte, error) {
			call := strings.Join(args, " ")
			*calls = append(*calls, call)
			switch call {
			case "api repos/o/r/issues/5":
				return []byte(pr5JSON), nil
			case "api repos/o/r/pulls?state=all&head=o%3Apart-1":
				if branchErr != nil {
					return nil, branchErr
				}
				return []byte(b1JSON), nil
			case "api repos/o/r/pulls?state=all&head=o%3Apart-2":
				if branchErr != nil {
					return nil, branchErr
				}
				return []byte(b2JSON), nil
			}
			t.Errorf("project gh asked for %q", call)
			return nil, errors.New("unexpected")
		}
	}

	runNamed := func(t *testing.T, branchErr error) (Deps, *trackertest.JiraServer, RefreshOutput, []string) {
		t.Helper()
		who := identitytest.LoggedIn(t, "work")
		d, srv := newDeps(t, new("work"))
		d.Config.Identity = map[string]identity.Identity{"work": who}
		var defaultCalls, workCalls []string
		d.Host.GH = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
			call := strings.Join(args, " ")
			defaultCalls = append(defaultCalls, call)
			if call == "api rate_limit" {
				return []byte(budget), nil
			}
			t.Errorf("default gh asked for %q", call)
			return nil, errors.New("unexpected")
		})
		workGH := ghExec(answerProject(t, &workCalls, branchErr))
		d.Host.ForProject = func(repo string) hosttools.Tools {
			if repo == "o/r" {
				return hosttools.Tools{Identity: who, GH: workGH}
			}
			return d.Host
		}
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(defaultCalls, []string{"api rate_limit"}) {
			t.Errorf("default gh calls = %q, want only api rate_limit", defaultCalls)
		}
		return d, srv, out, workCalls
	}

	t.Run("named identity", func(t *testing.T) {
		t.Parallel()
		d, srv, out, workCalls := runNamed(t, nil)
		if want := []string{
			"api repos/o/r/issues/5",
			"api repos/o/r/pulls?state=all&head=o%3Apart-1",
			"api repos/o/r/pulls?state=all&head=o%3Apart-2",
		}; !slices.Equal(workCalls, want) {
			t.Errorf("work gh calls = %q, want %q", workCalls, want)
		}
		if r := d.rec(t, "e"); r.State != note.Done || r.TicketPoint != record.PointDone {
			t.Errorf("record = %s at %q, applied = %+v, skipped = %+v", r.State, r.TicketPoint, out.Applied, out.SkippedItems)
		}
		if got := srv.Ticket("ENG-1").Status; got != "Done" {
			t.Errorf("ticket status = %q, want Done", got)
		}
	})

	t.Run("named identity branch read fails without fallback", func(t *testing.T) {
		t.Parallel()
		d, srv, out, _ := runNamed(t, errors.New("identity work: no login"))
		if r := d.rec(t, "e"); r.State != note.InReview {
			t.Errorf("record = %s, want IN_REVIEW", r.State)
		}
		if got := srv.Ticket("ENG-1").Status; got != "In Review" {
			t.Errorf("ticket status = %q, want In Review", got)
		}
		if len(out.SkippedItems) != 1 || !strings.Contains(out.SkippedItems[0].Reason, "the pull request of part-1 could not be read") || !strings.Contains(out.SkippedItems[0].Reason, "identity work: no login") {
			t.Errorf("skipped = %+v", out.SkippedItems)
		}
	})

	t.Run("default identity unchanged", func(t *testing.T) {
		t.Parallel()
		d, srv := newDeps(t, nil)
		var calls []string
		proj := answerProject(t, &calls, nil)
		d.Host.GH = ghExec(func(ctx context.Context, args ...string) ([]byte, error) {
			if slices.Equal(args, []string{"api", "rate_limit"}) {
				return []byte(budget), nil
			}
			return proj(ctx, args...)
		})
		out, err := d.refresh(t.Context(), RefreshInput{Date: fixtureDate})
		if err != nil {
			t.Fatal(err)
		}
		if r := d.rec(t, "e"); r.State != note.Done || r.TicketPoint != record.PointDone {
			t.Errorf("record = %s at %q, applied = %+v, skipped = %+v", r.State, r.TicketPoint, out.Applied, out.SkippedItems)
		}
		if got := srv.Ticket("ENG-1").Status; got != "Done" {
			t.Errorf("ticket status = %q, want Done", got)
		}
	})
}
