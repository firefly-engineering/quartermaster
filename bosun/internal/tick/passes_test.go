package tick

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

// TestBeadworkWiring builds the private tracker over bw run in the project's checkout, syncing
// around a read; with no private project there is none.
func TestBeadworkWiring(t *testing.T) {
	t.Parallel()
	f := setup(t, "")
	cfg := config.Config{ProjectsRoot: "/src", Projects: map[string]config.Project{"o/r": {Private: &private.Config{Remote: "priv"}}}}
	f.bw.on("", "")
	bw := beadwork(cfg, f.clients.Beadwork)
	if bw == nil {
		t.Fatal("no beadwork tracker for a project with a private remote")
	}
	if _, err := bw.Ready(t.Context(), "o/r", tracker.Filter{}); err == nil {
		t.Fatal("the fake bw prints no JSON: want the read to fail after its sync")
	}
	if got, want := f.calls.all(), []string{"bw /src/o/r sync", "bw /src/o/r ready --json"}; !slices.Equal(got, want) {
		t.Errorf("bw calls %q, want %q", got, want)
	}
	if beadwork(config.Config{Projects: map[string]config.Project{"o/r": {}}}, f.clients.Beadwork) != nil {
		t.Error("a beadwork tracker with no private project")
	}
}

// withoutActive is the calls less the tick's `worklog active`, which names every declared
// project, opted in or not, so Projects.md lists them all, and its `worklog environment tend`, which names
// those switched off.
func withoutActive(c *calls) string {
	return strings.Join(slices.DeleteFunc(c.all(), func(l string) bool { return strings.HasPrefix(l, "worklog active ") || strings.HasPrefix(l, tend) }), "\n")
}

// TestTickRunsMergePass runs the merge pass for a project with a policy, and writes its failure.
func TestTickRunsMergePass(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r")+"[projects.\"o/skipped\"]\n")
	f.repo("o/r", `[]`)
	f.wl.on("read ", `{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}`)
	f.mustRun()
	f.calls.want(t, "worklog read {}", "gh api repos/o/r\n")
	if strings.Contains(withoutActive(f.calls), "skipped") {
		t.Errorf("a project with no policy was touched:\n%s", f.calls)
	}

	// A failing project is reported and makes the tick fail. The failure is also an item of
	// Decisions for you, upserted through the worklog.
	f.gh.fail("", "boom")
	_, err := f.run()
	wantError(t, err, "auto-merge o/r")
	f.calls.want(t, `"id":"bosun-error-o-r"`, `"repo":"o/r"`, `"kind":"event"`, "bosun's auto-merge pass failed for o/r")

	// A worklog that cannot write the note: the event goes to the output, and the tick still ends
	// with the pass's failure alone.
	f.wl.fail("item ", "vault locked")
	out, err := f.run()
	wantError(t, err, "auto-merge o/r", "vault locked")
	wantOutput(t, out, "bosun: event ^bosun-error-o-r: bosun's auto-merge pass failed for o/r")
}

// TestTickMissingPrograms: a program main did not find fails the passes that need it, naming why.
func TestTickMissingPrograms(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	f.clients.GitHubErr = errors.New("gh: not on PATH")
	out, err := f.run()
	wantError(t, err, "auto-merge: gh: not on PATH")
	f.calls.want(t, `"id":"bosun-error-o-r"`)
	f.calls.lack(t, "gh ")
	if strings.Contains(out, "rate-limit") {
		t.Errorf("a budget with no gh was reported:\n%s", out)
	}

	f = setup(t, mergeTOML("o/r"))
	f.clients.Worklog, f.clients.WorklogErr = nil, errors.New("worklog: not on PATH")
	out, err = f.run()
	wantError(t, err, "projects: worklog: not on PATH")
	wantOutput(t, out, "bosun: event ^bosun-error-o-r: ")
	f.calls.lack(t, "gh ")
}

// TestTickKeepsETags runs two ticks against a repo read with an ETag: the first stores the ETag
// in the state directory, the second sends it and is served the kept body, so the pass still
// reads the default branch.
func TestTickKeepsETags(t *testing.T) {
	t.Parallel()
	f := setup(t, mergeTOML("o/r"))
	f.repo("o/r", `[]`)
	f.rest.Set("repos/o/r", `W/"1"`, `{"default_branch":"main"}`)
	f.mustRun()
	if _, notModified := f.rest.Answers(); notModified != 0 {
		t.Errorf("the first tick got %d 304s", notModified)
	}
	f.mustRun()
	f.calls.want(t, `gh api -H If-None-Match: W/"1" repos/o/r`)
	if _, notModified := f.rest.Answers(); notModified != 1 {
		t.Errorf("the second tick got %d 304s, want 1:\n%s", notModified, f.calls)
	}
	if _, err := os.Stat(filepath.Join(f.dir, ghcache.File)); err != nil {
		t.Errorf("no cache in the state directory: %v", err)
	}
}

const linearTOML = "[linear.acme]\napi_key_command = [\"key\"]\n"

func ref(t *testing.T, s string) tracker.Ref {
	t.Helper()
	r, err := tracker.ParseRef(s, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestTickRunsDispatchPass runs the dispatch pass for a GitHub project and a Linear one. The
// merge pass, with no policy, reads nothing.
func TestTickRunsDispatchPass(t *testing.T) {
	t.Parallel()
	f := setup(t, webTOML(t)+dispatchTOML("o/lin", tiers(t)[0], 2)+linearTOML+"[projects.\"o/off\"]\n")
	f.web()
	f.wl.on("projects ", `{"projects":[{"repo":"o/web"},{"repo":"o/lin","linear":{"team":"acme/ENG"}},{"repo":"o/off"}]}`)
	f.wl.on(`item {"repo":"o/lin","ref":"acme/ENG-3"`, `{"record":{"id":"acme-eng-3","state":"TODO","kind":"issue"}}`)
	linear := trackertest.New(t)
	linear.Add(tracker.Issue{Ref: ref(t, "acme/ENG-3"), Title: "Lin", URL: "https://linear.app/acme/issue/ENG-3", Priority: 1, Labels: []string{tracker.Label}})
	f.clients.Linear = linear

	out := f.mustRun()
	f.calls.want(t, `"ref":"o/web#5"`, dispatched("web-5"), `"ref":"acme/ENG-3"`, dispatched("acme-eng-3"))
	f.calls.lack(t, "gh api repos/")
	if _, err := os.Stat(filepath.Join(f.dir, stale.File)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale state with no stale_after: %v", err)
	}
	if strings.Contains(withoutActive(f.calls), "o/off") {
		t.Errorf("an unopted project was touched:\n%s", f.calls)
	}
	wantOutput(t, out, "o/web#5: dispatched ^web-5 in o/web")

	// A project whose issues cannot be listed is reported, makes the tick fail, and does not
	// stop the other.
	f.clients.GitHubErr = errors.New("not found: gh")
	f.calls.reset()
	_, err := f.run()
	wantError(t, err, "o/web: gh is not available")
	f.calls.want(t, dispatched("acme-eng-3"))
}

// TestTickUnblocks: an IN_REVIEW item whose PR has a red check is dispatched fresh with an
// instruction naming it, and the evidence is written into a Part, unless rex says its worker
// still works. With no rex the worklog's own guard stands alone.
func TestTickUnblocks(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		status string // the worker's in rex; "" for no rex
		want   bool
	}{{"no rex", "", true}, {"an idle worker", rex.Idle, true}, {"a running worker", rex.Working, false}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, webTOML(t))
			if tt.status != "" {
				fake := rextest.New(t)
				fake.Edit(func(s *rextest.State) {
					s.Agent(rex.Agent{Kind: "claude", Workspace: "s", Tab: "s/w", Pane: "s/b", Status: tt.status})
				})
				f.clients.Rex = fake.Client()
			}
			f.issues("o/web", `[]`)
			f.repo("o/web", `[{"number":9,"html_url":"https://github.com/o/web/pull/9","draft":false,"labels":[],"head":{"ref":"issue-5","sha":"s1","repo":{"full_name":"o/web"}},"base":{"ref":"main"}}]`)
			f.rest.Set("repos/o/web/commits/s1/check-runs?per_page=100", "", `{"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}`)
			f.rest.Set("repos/o/web/commits/s1/status", "", `{"statuses":[]}`)
			f.rest.Set("repos/o/web/pulls/9/comments?per_page=100", "", `[]`)
			f.rest.Set("repos/o/web/pulls/9/reviews?per_page=100", "", `[]`)
			f.rest.Set("repos/o/web/issues/9/comments?per_page=100", "", `[]`)
			f.rest.Set("repos/o/web/pulls/9", "", `{"mergeable":true}`)
			f.wl.on("read ", `{"note":{"objectives":[],"projects":[{"repo":"o/web","parts":[{"n":1,"kind":"Human session","title":"x","icon":"✅","body":""}]}]},"records":[{"id":"web-5","kind":"issue","repo":"o/web","state":"IN_REVIEW","ref":"o/web#5","dispatch":{"pane":"s/b","ws":"/w/o/web/issue-5"}}]}`)
			out := f.mustRun()
			if !tt.want {
				f.calls.lack(t, "worklog dispatch ", "worklog part ")
				return
			}
			f.calls.want(t, `"item":"web-5"`, `"mode":"fresh"`, "lint", `"title":"Unblocked"`, "- web-5 check `lint` @ s1")
			wantOutput(t, out, "unblocked ^web-5")
		})
	}
}

// TestTickRaisesAStaleSkip: the stale check ages a skip by the tick's clock, over the ticks, and
// raises its event once the skip has held longer than stale_after.
func TestTickRaisesAStaleSkip(t *testing.T) {
	t.Parallel()
	f := setup(t, "[dispatch]\nmax = 4\nstale_after = \"30m\"\n"+dispatchTOML("o/web", tiers(t)[0], 2))
	f.issues("o/web", webIssue)
	// A triage record of the issue is an unexpected reason to skip it.
	f.wl.on("read ", `{"note":{},"records":[{"id":"web-5","kind":"triage","repo":"o/web","state":"TODO","ref":"o/web#5"}]}`)
	f.mustRun()
	f.calls.lack(t, "bosun-stale-")
	f.now = f.now.Add(31 * time.Minute)
	f.mustRun()
	f.calls.want(t, `"id":"bosun-stale-web-5-o-web"`, "bosun has skipped o/web#5 since 2026-12-19 12:00 UTC")
}

// TestTickRituals: the rituals are checked first, a due one holds back what it covers, a failing
// check holds back everything and fails the tick, and the merge pass runs in every case.
func TestTickRituals(t *testing.T) {
	t.Parallel()
	const models = `"models":[{"name":"m","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"m"}`
	for _, tt := range []struct {
		name     string
		ritual   string // the one the worklog gives; "" fails the check
		dispatch bool
		out      string
	}{
		{"a ritual that is fine", `{"name":"vpn","scope":"global","due":false}`, true, "dispatched ^web-5"},
		{"a global ritual is due", `{"name":"vpn","scope":"global","due":true,"why":"check failed: down"}`, false, "ritual vpn (global) is due: check failed: down"},
		{"a project ritual is due", `{"name":"gcloud","scope":"project:o/web","due":true}`, false, "o/web: held back: ritual gcloud (project:o/web) is due"},
		{"a harness ritual is due", `{"name":"login","scope":"harness:claude","due":true}`, false, "ritual login (harness:claude) is due"},
		{"the check fails", "", false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, webTOML(t)+mergeTOML("o/m"))
			f.web()
			f.repo("o/m", `[]`)
			f.wl.on("rituals ", `{"rituals":[`+tt.ritual+`],`+models+`}`)
			if tt.ritual == "" {
				f.wl.fail("rituals ", "no such ritual check")
			}
			out, err := f.run()
			if tt.ritual == "" {
				wantError(t, err, "nothing is dispatched this tick")
			} else if err != nil {
				t.Fatal(err)
			}
			wantOutput(t, out, tt.out)
			f.calls.want(t, "gh api repos/o/m\n")
			if got := f.calls.index("worklog dispatch ") >= 0; got != tt.dispatch {
				t.Errorf("dispatched = %v, want %v:\n%s", got, tt.dispatch, f.calls)
			}
		})
	}
}

// TestTickMergePassReadsLinearIssue holds a Linear-dispatched PR whose Linear issue has
// no-automerge: the merge pass reads the issue the PR's branch names, mapped by the project's
// linear.team.
func TestTickMergePassReadsLinearIssue(t *testing.T) {
	t.Parallel()
	f := setup(t, linearTOML+mergeTOML("o/r"))
	f.greenPR("eng-5")
	f.wl.on("projects ", `{"projects":[{"repo":"o/r","linear":{"team":"acme/ENG"}}]}`)
	f.wl.on("read ", `{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"eng-5","repo":"o/r","dispatch":{"ws":"/w/eng-5"}}]}`)
	linear := trackertest.New(t)
	linear.Add(tracker.Issue{Ref: ref(t, "acme/ENG-5"), Title: "t", Labels: []string{"no-automerge"}})
	f.clients.Linear = linear
	wantOutput(t, f.mustRun(), "#1 no-automerge: its issue has the label")
	if got := linear.Reads(); !slices.Equal(got, []tracker.Ref{ref(t, "acme/ENG-5")}) {
		t.Errorf("Linear was asked for %v, want the one issue once", got)
	}
}

const privateTOML = "[projects]\nroot = \"/src\"\n[projects.\"o/r\"]\nprivate = { remote = \"priv\" }\n"

// remotes makes o/r's checkout have the remotes in names, one a line, with the URLs given.
func (f *fixture) remotes(names, origin, priv string) {
	f.git.on("-C /src/o/r remote", names)
	f.git.on("-C /src/o/r remote get-url origin", origin+"\n")
	f.git.on("-C /src/o/r remote get-url priv", priv+"\n")
}

// TestTickPrivateRemoteURL refuses a private remote with origin's URL.
func TestTickPrivateRemoteURL(t *testing.T) {
	t.Parallel()
	f := setup(t, privateTOML)
	f.remotes("origin\npriv\n", "git@h:o/r.git", "git@h:o/r.git")
	_, err := f.run()
	wantError(t, err, `projects."o/r".private`, "origin's URL")
	f.remotes("origin\npriv\n", "git@h:o/r.git", "git@h:o/r-private.git")
	f.mustRun()
}

// TestTickPrivateRemoteMissing turns a project's private tracker off, with a warning on the
// pass's output, when its remote is not one of the checkout's: the tick still succeeds.
func TestTickPrivateRemoteMissing(t *testing.T) {
	t.Parallel()
	f := setup(t, privateTOML)
	f.remotes("origin\n", "git@h:o/r.git", "")
	wantOutput(t, f.mustRun(), `o/r: private remote "priv" does not exist in /src/o/r, so its private tracker is off`)
}

// TestTickMergePassReadsPrivateTask wires the merge pass to the private tracker: a PR whose
// branch is a task id is held for the task's no-automerge label, read with bw in the project's checkout.
func TestTickMergePassReadsPrivateTask(t *testing.T) {
	t.Parallel()
	f := setup(t, privateTOML+mergeTOML("o/r"))
	f.remotes("origin\npriv\n", "git@h:o/r.git", "git@h:o/r-private.git")
	f.greenPR("bw-a1b2")
	f.wl.on("read ", `{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"bw-a1b2","repo":"o/r","dispatch":{"ws":"/w/bw-a1b2"}}]}`)
	f.bw.on("/src/o/r sync", "")
	f.bw.on("/src/o/r show ", `{"id":"bw-a1b2","title":"t","status":"open","labels":["no-automerge"]}`)
	wantOutput(t, f.mustRun(), "#1 no-automerge: its issue has the label")
}

// TestTickDispatchReadsGitUserName gives the dispatch pass git: `me` in a private project's
// filter is git's user.name in its checkout, so only that person's task is dispatched.
func TestTickDispatchReadsGitUserName(t *testing.T) {
	t.Parallel()
	f := setup(t, "[dispatch]\nmax = 4\n"+privateTOML+"filter = { assignee = [\"me\"] }\n"+dispatchTOML("o/r", tiers(t)[0], 2))
	f.remotes("origin\npriv\n", "git@h:o/r.git", "git@h:o/r-private.git")
	f.git.on("-C /src/o/r config user.name", "Ann\n")
	f.issues("o/r", `[]`)
	f.bw.on("/src/o/r sync", "")
	f.bw.on("/src/o/r ready ", `[{"id":"bw-a1","title":"One","status":"open","assignee":"Ann","labels":["ready-for-agent"]},{"id":"bw-b2","title":"Two","status":"open","assignee":"Bob","labels":["ready-for-agent"]}]`)
	f.wl.on("record ", `{"record":null}`)
	f.wl.on("item ", `{"record":{"id":"bw-a1","state":"TODO","kind":"issue"}}`)
	f.mustRun()
	f.calls.want(t, "git -C /src/o/r config user.name", "bw-a1", dispatched("bw-a1"))
	f.calls.lack(t, "bw-b2")
}

// wildcards is a tick over projects."o/*" and projects."bad/*" with an explicit "p/web": gh lists
// o's repos (web, api, a checkout-less one, and off, declared without a pass) and fails for bad.
func wildcards(t *testing.T, o, bad string) *fixture {
	t.Helper()
	tier := tiers(t)[0]
	f := setup(t, "[dispatch]\nmax = 4\n[projects]\nroot = \"/r\"\n"+
		dispatchTOML(o, tier, 1)+dispatchTOML(bad, tier, 1)+dispatchTOML("p/web", tier, 1)+"[projects.\"o/off\"]\n")
	f.gh.on("repo list o --no-archived --limit 1000 --json nameWithOwner",
		`[{"nameWithOwner":"o/web"},{"nameWithOwner":"o/api"},{"nameWithOwner":"o/nocheckout"},{"nameWithOwner":"o/off"}]`)
	f.gh.fail("repo list bad ", "HTTP 404")
	f.gh.on("api --paginate search/issues?advanced_search=true&per_page=100&q=user%3Ao+",
		`{"total_count":2,"items":[{"number":5,"title":"Fix it","body":"","html_url":"https://github.com/o/web/issues/5","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository_url":"https://api.github.com/repos/o/web"},{"number":9,"title":"No checkout","body":"","html_url":"https://github.com/o/nocheckout/issues/9","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository_url":"https://api.github.com/repos/o/nocheckout"}]}`)
	f.gh.on("issue list -R ", `[]`)
	f.clients.IsDir = func(p string) bool {
		return slices.Contains([]string{"/r/o/web", "/r/o/api", "/r/o/off", "/r/p/web"}, p)
	}
	return f
}

func TestTickWildcardProjects(t *testing.T) {
	t.Parallel()
	f := wildcards(t, "o/*", "bad/*")
	out, err := f.run()
	// bad/* fails its listing: the tick fails naming it, and the other projects still ran.
	wantError(t, err, `projects."bad/*"`)
	f.calls.want(t, "gh repo list o --no-archived", "issue list -R p/web", `"ref":"o/web#5"`)
	if n := len(f.calls.starting("gh api --paginate search/issues?advanced_search=true&per_page=100&q=user%3Ao+")); n != 1 {
		t.Errorf("%d searches of o, want one:\n%s", n, f.calls)
	}
	f.calls.lack(t, "issue list -R o/", "nocheckout#9", "nocheckout-9")
	wantOutput(t, out, "bosun: o/nocheckout: no checkout at /r/o/nocheckout")
	f.calls.want(t, `"repo":"bad/*"`, "repo listing") // the failure is an event
}

func TestTickWithoutWildcardsListsNoRepos(t *testing.T) {
	t.Parallel()
	f := wildcards(t, "o/x", "bad/x")
	f.mustRun()
	f.calls.lack(t, "repo list")
}

// TestTickKeepsReadyState runs the tick twice: the first lists in full and leaves ready.json in
// the state directory, the second asks GitHub for the changes since the first's start, five
// minutes before it.
func TestTickKeepsReadyState(t *testing.T) {
	t.Parallel()
	f := setup(t, webTOML(t))
	f.web()
	f.now = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	f.mustRun()
	if _, err := os.Stat(filepath.Join(f.dir, readystate.File)); err != nil {
		t.Error(err)
	}
	f.now = f.now.Add(time.Hour)
	f.mustRun()
	lists := f.calls.starting("gh issue list")
	if len(lists) != 2 || !strings.Contains(lists[0], "--state open") || strings.Contains(lists[0], "updated:") ||
		!strings.Contains(lists[1], "--state all") || !strings.Contains(lists[1], "--search updated:>=2026-12-19T07:55:00Z") {
		t.Errorf("lists:\n%s", strings.Join(lists, "\n"))
	}
}

// active is a tick over two projects that both have a merge policy and a dispatch table.
func active(t *testing.T) *fixture {
	t.Helper()
	toml := "[dispatch]\nmax = 4\n"
	for _, repo := range []string{"o/on", "o/off"} {
		toml += mergeTOML(repo) + dispatchTOML(repo, tiers(t)[0], 2)
	}
	f := setup(t, toml)
	for _, repo := range []string{"o/on", "o/off"} {
		f.repo(repo, `[]`)
		f.issues(repo, `[]`)
	}
	return f
}

// An inactive project gets no merge, unblock or dispatch work: gh is never asked about it,
// and it is said once. The active one is served as before.
func TestTickSkipsAnInactiveProject(t *testing.T) {
	t.Parallel()
	f := active(t)
	f.wl.on("active ", `{"inactive":["o/off"],"added":[]}`)
	out := f.mustRun()
	if strings.Contains(withoutActive(f.calls), "o/off") {
		t.Errorf("the inactive project was touched:\n%s", f.calls)
	}
	f.calls.want(t, "api repos/o/on", "issue list -R o/on", `active {"known":["o/off","o/on"]}`)
	if n := strings.Count(out, "o/off is inactive in Projects.md: skipped"); n != 1 {
		t.Errorf("%d notices, want one:\n%s", n, out)
	}
}

// The checkbox only narrows: a name the config does not declare is not a project.
func TestTickServesEveryActiveProject(t *testing.T) {
	t.Parallel()
	for _, inactive := range []string{`[]`, `["o/other"]`} {
		f := active(t)
		f.wl.on("active ", `{"inactive":`+inactive+`,"added":[]}`)
		out := f.mustRun()
		f.calls.want(t, "api repos/o/on", "api repos/o/off", "issue list -R o/on", "issue list -R o/off")
		if strings.Contains(out, "inactive") || strings.Contains(out, "skipped") {
			t.Errorf("inactive %s: output:\n%s", inactive, out)
		}
	}
}

// A worklog that cannot say which projects are off, or their Linear mapping, fails the tick
// before any pass: running them would dispatch for a project the developer switched off, or with
// a wrong mapping.
func TestTickFailsClosedWhenProjectsCannotBeRead(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"active", "projects", "profile"} {
		f := active(t)
		f.wl.fail(verb+" ", "cannot say")
		_, err := f.run()
		wantError(t, err, "projects: worklog note "+verb+": cannot say")
		f.calls.lack(t, "gh ")
	}
}

// Switched off, a tick lists and starts no issue, and says so once, while the refresh, which publishes
// what reported, the merges, the rituals and the pulse go on.
func TestTickSwitchedOff(t *testing.T) {
	t.Parallel()
	f := setup(t, webTOML(t)+mergeTOML("o/r"))
	f.web()
	f.greenPR("issue-7")
	f.wl.on("read ", `{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"r-7","repo":"o/r","state":"IN_REVIEW","dispatch":{"ws":"/w/issue-7"}}]}`)
	f.rest.Set("repos/o/r/issues/7", "", `{"number":7,"title":"t","state":"open","labels":[]}`)
	// GitHub refuses the merge, whose success would be waited for in real time: that it is asked is enough.
	const merge = "api --method PUT repos/o/r/pulls/1/merge-async"
	f.gh.fail(merge, "not now")
	f.wl.on("profile ", `{"profile":"off","projects":[]}`)
	out, err := f.run()
	wantError(t, err, "not now")
	if strings.Count(out, "bosun: switched off: starting nothing new") != 1 {
		t.Errorf("output:\n%s", out)
	}
	f.calls.lack(t, "issue list", "worklog dispatch ")
	f.calls.want(t, "worklog refresh ", "worklog rituals", merge, "worklog pulse ")

	f.wl.on("profile ", `{"profile":"none","projects":[]}`)
	_, err = f.run()
	wantError(t, err, "not now")
	f.calls.want(t, dispatched("web-5"))
}
