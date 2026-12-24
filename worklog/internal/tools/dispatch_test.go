package tools

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// TestTaskDispatchRefuses checks the input task_dispatch validates itself; worklog/internal/dispatch
// tests the dispatching.
func TestTaskDispatchRefuses(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, settled(t), false)
	for _, c := range []struct {
		in   TaskDispatchInput
		want string
	}{
		{TaskDispatchInput{Ref: "#12"}, "owner/repo#N"},
		{TaskDispatchInput{Ref: "ENG-412"}, "<workspace>/<TEAM>-<N>"},
		{TaskDispatchInput{Ref: "acme/ENG-999"}, "item_upsert"},
		{TaskDispatchInput{Ref: "acme/web#12", Mode: "later"}, "mode"},
		{TaskDispatchInput{Ref: "acme/web#12", Date: "today"}, "not a date"},
	} {
		if _, err := d.taskDispatch(t.Context(), c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
}

// vaultDeps are deps for a vault of records and a journal, in a jj repo, with buttons set up.
func vaultDeps(t *testing.T, recs map[string]string) Deps {
	t.Helper()
	files := map[string]string{fixtureDate + ".md": journalSrc, shellCommandsData: shellCommands}
	for id, src := range recs {
		files["items/"+id+".md"] = src
	}
	return newDeps(t, friday, files, true)
}

// issueRecord is a TODO record of an acme/web issue, with a tier when tier is not empty.
func issueRecord(t *testing.T, id string, n int, tier, state string) string {
	t.Helper()
	fm := "state: " + state + "\nkind: issue\ntitle: ticket " + strconv.Itoa(n) + "\nrepo: acme/web\nref: acme/web#" + strconv.Itoa(n) + "\n"
	if tier != "" {
		fm += "tier: " + tier + "\n"
	}
	return recordSrc(t, id, fm, "", "")
}

// TestTaskDispatchFreshRoutesByTier dispatches fresh records of each tier: [tiers] picks the
// harness the new agent starts as, and a record with no tier, or one [tiers] does not list,
// goes to default.
func TestTaskDispatchFreshRoutesByTier(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ref, id, tier, start string
	}{
		{"acme/web#20", "web-20", "refactoring", start("w1/p9", "web-20", "omp --model glm-5")},
		{"acme/web#21", "web-21", "", "label w1/p9 web-21\npaste w1/p9 claude --session-id "},
		{"acme/web#22", "web-22", "research", "label w1/p9 web-22\npaste w1/p9 claude --session-id "},
	} {
		t.Run(c.ref, func(t *testing.T) {
			t.Parallel()
			n, _ := strconv.Atoi(c.ref[strings.Index(c.ref, "#")+1:])
			d := vaultDeps(t, map[string]string{c.id: issueRecord(t, c.id, n, c.tier, "TODO")})
			h := newFakeRex(t)
			d.Rex = h.Bin
			checkout := filepath.Join(t.TempDir(), "web")
			d.jj(t, "git", "init", checkout)
			d.Config.Dispatch.WorkspaceRoot = filepath.Join(t.TempDir(), "ws")
			d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: checkout}}
			d.Config.Harness = map[string]config.Harness{
				"claude": {Kind: "claude"},
				"glm":    {Kind: "omp", Args: []string{"--model", "glm-5"}},
			}
			routeTiers(&d.Config, map[string]string{config.DefaultTier: "claude", "refactoring": "glm"})

			var out bytes.Buffer
			in := `{"ref":"` + c.ref + `","mode":"fresh","date":"` + fixtureDate + `"}`
			if err := RunVerb(t.Context(), All(d), "dispatch", []byte(in), &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), `"item": "`+c.id+`"`) || !strings.Contains(out.String(), `"pane": "w1/p9"`) {
				t.Errorf("output:\n%s", out.String())
			}
			if calls := h.Writes(); !strings.Contains(calls, c.start) {
				t.Errorf("rex writes:\n%s\nlack %s", calls, c.start)
			}
			if r := d.rec(t, c.id); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS == "" {
				t.Errorf("record %+v is not claimed with its pane and workspace", r)
			}
		})
	}
}

// TestTaskDispatchAgain dispatches a WAITING item fresh again, as escalation does (spec §9.2):
// its checkout is reused, and its previous worker's tab is closed first under refresh's guards,
// or the dispatch is refused while that worker runs.
func TestTaskDispatchAgain(t *testing.T) {
	t.Parallel()
	const tabClose, tabCreate = "close w1/t1\n", "window new "
	for _, c := range []struct {
		name    string
		pane    string        // the record's pane
		setup   func(fakeRex) // rex's state
		close   bool          // tab close is called
		closed  string        // the tab task_dispatch reports closed
		refused string        // the error; "" when it dispatches
	}{
		{name: "idle", pane: "w1/p1", close: true, closed: "w1/t1",
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-20", "idle", "", 1)) }},
		{name: "done, its name counted", pane: "w1/p1", close: true, closed: "w1/t1",
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "web-20-2", "done", "", 1)) }},
		{name: "its agent exited", pane: "w1/p1", close: true, closed: "w1/t1",
			setup: func(h fakeRex) {
				h.panes(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Status: ""})
			}},
		{name: "its pane gone", pane: "w1/p1", setup: func(fakeRex) {}},
		{name: "its tab gone as it closes", pane: "w1/p1", close: true,
			setup: func(h fakeRex) {
				h.agents(rexAgent("omp", "web-20", "idle", "", 1))
				h.fail("close", "Error: window gone (status=404 code=not_found)")
			}},
		{name: "no pane recorded", pane: "", setup: func(fakeRex) {}},
		{name: "working", pane: "w1/p1",
			setup:   func(h fakeRex) { h.agents(rexAgent("omp", "web-20", "working", "", 1)) },
			refused: "web-20: its worker is still running: web-20 in pane w1/p1 is working; dispatch it again once it is idle or done"},
		{name: "working, the project's workspace gone", pane: "w1/p1",
			setup: func(h fakeRex) {
				h.workspaces(rex.Workspace{ID: "w1", Label: "elsewhere"})
				h.agents(rexAgent("omp", "web-20", "working", "", 1))
			},
			refused: "web-20: its worker is still running: web-20 in pane w1/p1 is working; dispatch it again once it is idle or done"},
		{name: "blocked", pane: "w1/p1",
			setup:   func(h fakeRex) { h.agents(rexAgent("omp", "web-20", "blocked", "", 1)) },
			refused: "web-20: its worker is still running: web-20 in pane w1/p1 is blocked; dispatch it again once it is idle or done"},
		{name: "renamed", pane: "w1/p1",
			setup: func(h fakeRex) { h.agents(rexAgent("omp", "mine", "idle", "", 1)) },
			refused: `web-20: not dispatched again: its worker in pane w1/p1 is named "mine", not as its dispatch named it, ` +
				"so it keeps its tab"},
		{name: "the close fails", pane: "w1/p1", close: true,
			setup: func(h fakeRex) {
				h.agents(rexAgent("omp", "web-20", "idle", "", 1))
				h.fail("close", "")
			},
			refused: "web-20: not dispatched again: closing tab w1/t1 of pane w1/p1: rex api call session.close_window: close failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newFakeRex(t)
			root := t.TempDir()
			ws := filepath.Join(root, "acme", "web", "issue-20")
			project := filepath.Join(t.TempDir(), "web")
			d := vaultDeps(t, nil)
			d.jj(t, "git", "init", project)
			if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
				t.Fatal(err)
			}
			d.jj(t, "-R", project, "workspace", "add", "--name", "issue-20", ws)
			if err := os.WriteFile(filepath.Join(ws, "attempt.txt"), []byte("the first worker's"), 0o644); err != nil {
				t.Fatal(err)
			}
			d.Rex = h.Bin
			d.Config.Dispatch.WorkspaceRoot = root
			d.Config.Harness = map[string]config.Harness{"claude": {Kind: "claude"}}
			routeTiers(&d.Config, map[string]string{config.DefaultTier: "claude"})
			d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: project}}
			fm := "state: WAITING\nkind: issue\ntitle: cache headers\nrepo: acme/web\nref: acme/web#20\ntier: complex-implementation\n" +
				"summary: \"stuck: the cache layer is beyond me\"\n"
			if c.pane != "" {
				fm += "pane: " + c.pane + "\n"
			}
			fm += "ws: " + ws + "\n"
			src := recordSrc(t, "web-20", fm, "", "")
			if err := os.MkdirAll(filepath.Join(d.Config.Vault.Repo, "worklog", "items"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d.Config.Vault.Repo, "worklog", "items", "web-20.md"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			c.setup(h)

			out, err := d.taskDispatch(t.Context(), TaskDispatchInput{Date: fixtureDate, Ref: "acme/web#20", Mode: "fresh"})
			calls := h.Writes()
			if closed := strings.Contains(calls, tabClose); closed != c.close {
				t.Errorf("tab closed: %v, want %v; calls:\n%s", closed, c.close, calls)
			}
			if c.refused != "" {
				if err == nil || err.Error() != c.refused {
					t.Errorf("err %v, want %q", err, c.refused)
				}
				if strings.Contains(calls, tabCreate) {
					t.Errorf("a worker started; calls:\n%s", calls)
				}
				if h.wrote("new ") {
					t.Errorf("a workspace was created before the refusal; calls:\n%s", calls)
				}
				if got := d.recordFile(t, "web-20"); got != src {
					t.Errorf("a refused dispatch changed the record:\n%s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if i := strings.Index(calls, tabCreate); c.close && strings.Index(calls, tabClose) > i {
				t.Errorf("tab closed after the new one was made; calls:\n%s", calls)
			}
			if !out.Reused || out.Workspace != ws || out.Pane != "w1/p9" || out.Closed != c.closed {
				t.Errorf("output %+v", out)
			}
			if b, err := os.ReadFile(filepath.Join(ws, "attempt.txt")); err != nil || string(b) != "the first worker's" {
				t.Errorf("the checkout was not reused: %q %v", b, err)
			}
			if r := d.rec(t, "web-20"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// batchRecord is a batch record: no ref, a tier, and a prompt that runs /mass-implement on two tickets.
func batchRecord(t *testing.T, id string) string {
	t.Helper()
	return recordSrc(t, id, "state: TODO\nkind: send\ntitle: \"Wave 2: the form and the store\"\nrepo: acme/web\ntier: basic-implementation\n",
		"web", "/mass-implement acme/web #20 #21")
}

// TestTaskDispatchItemRefuses checks the item input: exactly one of ref and item, and a batch
// that can be started.
func TestTaskDispatchItemRefuses(t *testing.T) {
	t.Parallel()
	d := vaultDeps(t, map[string]string{
		"wave-2":   batchRecord(t, "wave-2"),
		"old-form": recordSrc(t, "old-form", "state: DROPPED\nkind: send\ntitle: old\nsummary: not needed\nrepo: acme/web\n", "web", "/x"),
		"wave-3":   recordSrc(t, "wave-3", "state: TODO\nkind: send\ntitle: no prompt yet\nrepo: acme/web\n", "", ""),
		"issue-7":  batchRecord(t, "issue-7"),
	})
	for _, c := range []struct {
		in   TaskDispatchInput
		want string
	}{
		{TaskDispatchInput{}, "give ref or item, not both"},
		{TaskDispatchInput{Ref: "acme/web#12", Item: "wave-2"}, "give ref or item, not both"},
		{TaskDispatchInput{Item: "Wave 2"}, "not a record id"},
		{TaskDispatchInput{Item: "wave-9", Date: fixtureDate}, "wave-9"},
		{TaskDispatchInput{Item: "old-form", Date: fixtureDate}, "old-form is DROPPED"},
		{TaskDispatchInput{Item: "wave-3", Date: fixtureDate}, "wave-3 has no ref and no prompt"},
		{TaskDispatchInput{Item: "issue-7", Date: fixtureDate, Mode: "fresh"}, "cannot start with - or issue-"},
	} {
		if _, err := d.taskDispatch(t.Context(), c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
}

// TestTaskDispatchBatchSession sends a batch's prompt to its project's session, as any record's:
// to an available agent of the harness its tier routes to, whose pane the batch records as its claim.
func TestTaskDispatchBatchSession(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, mixed()...)
	d := sendDeps(t, map[string]string{"wave-2": batchRecord(t, "wave-2")}, h)

	var out bytes.Buffer
	in := `{"item":"wave-2","date":"` + fixtureDate + `"}`
	if err := RunVerb(t.Context(), All(d), "dispatch", []byte(in), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, `"ref"`) || !strings.Contains(got, `"item": "wave-2"`) ||
		!strings.Contains(got, `"mode": "session"`) || !strings.Contains(got, `"pane": "w1/p2"`) ||
		!strings.Contains(got, `"committed": true`) {
		t.Errorf("output:\n%s", got)
	}
	if calls := h.Writes(); !strings.Contains(calls, "paste w1/p2 /skill:mass-implement acme/web #20 #21\n") {
		t.Errorf("rex writes:\n%s\nlack the batch's prompt to the glm agent", calls)
	}
	if r := d.rec(t, "wave-2"); r.State != note.InProgress || r.Pane != "w1/p2" {
		t.Errorf("record %+v", r)
	}
}

// TestTaskDispatchUnattended dispatches in a session as bosun does: an idle agent of the tier's
// harness that a send started is reused, and one started by hand is left alone for a new one.
func TestTaskDispatchUnattended(t *testing.T) {
	t.Parallel()
	for name, reused := range map[string]bool{"web-glm-glm": true, "mine": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agents := mixed()
			agents[1].Name = name
			h := newFakeRex(t, agents...)
			d := sendDeps(t, map[string]string{"wave-2": batchRecord(t, "wave-2")}, h)

			var out bytes.Buffer
			in := `{"item":"wave-2","unattended":true,"date":"` + fixtureDate + `"}`
			if err := RunVerb(t.Context(), All(d), "dispatch", []byte(in), &out); err != nil {
				t.Fatal(err)
			}
			if calls := h.Writes(); strings.Contains(calls, "paste w1/p2 ") != reused {
				t.Errorf("rex writes:\n%s\nreuse of pane w1/p2: want %t", calls, reused)
			}
			if r := d.rec(t, "wave-2"); r.State != note.InProgress || (r.Pane == "w1/p2") != reused {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestTaskDispatchBatchFresh dispatches a batch fresh, in a jj project and in a git one: its
// checkout directory, jj workspace or git branch, and agent are named after its id, and
// its agent gets the batch's prompt.
func TestTaskDispatchBatchFresh(t *testing.T) {
	t.Parallel()
	for _, vcs := range []string{"jj", "git"} {
		t.Run(vcs, func(t *testing.T) {
			t.Parallel()
			d := vaultDeps(t, map[string]string{"wave-2": batchRecord(t, "wave-2")})
			h := newFakeRex(t)
			d.Rex = h.Bin
			checkout := filepath.Join(t.TempDir(), "web")
			if vcs == "jj" {
				d.jj(t, "git", "init", checkout)
			} else {
				d.Git = gitRepo(t, d, checkout)
			}
			root := filepath.Join(t.TempDir(), "ws")
			d.Config.Dispatch.WorkspaceRoot = root
			d.Config.Projects.Repos = map[string]config.Project{"acme/web": {Path: checkout}}
			d.Config.Harness = map[string]config.Harness{
				"claude": {Kind: "claude"},
				"glm":    {Kind: "omp", Args: []string{"--model", "glm-5"}},
			}
			routeTiers(&d.Config, map[string]string{config.DefaultTier: "claude", "basic-implementation": "glm"})

			var out bytes.Buffer
			in := `{"item":"wave-2","mode":"fresh","date":"` + fixtureDate + `","instruction":"Keep it small."}`
			if err := RunVerb(t.Context(), All(d), "dispatch", []byte(in), &out); err != nil {
				t.Fatal(err)
			}
			ws := filepath.Join(root, "acme", "web", "wave-2")
			if got := out.String(); strings.Contains(got, `"ref"`) || !strings.Contains(got, `"item": "wave-2"`) ||
				!strings.Contains(got, `"workspace": "`+ws+`"`) {
				t.Errorf("output:\n%s", got)
			}
			calls := h.Writes()
			for _, want := range []string{
				"window new w1 web-wave-2 " + ws + "\n",
				start("w1/p9", "web-wave-2", "omp --model glm-5"),
				"paste w1/p9 Follow the `mass-implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\nacme/web #20 #21\n\nKeep it small.\n\n",
			} {
				if !strings.Contains(calls, want) {
					t.Errorf("rex writes:\n%s\nlack %s", calls, want)
				}
			}
			if !strings.Contains(calls, "work item wave-2 in ") {
				t.Errorf("the prompt lacks its closing line:\n%s", calls)
			}
			if vcs == "jj" {
				if got := d.jj(t, "-R", checkout, "workspace", "list"); !strings.Contains(got, "wave-2:") {
					t.Errorf("jj workspaces:\n%s\nlack wave-2", got)
				}
			} else if b := strings.TrimSpace(git(t, d, ws, "branch", "--show-current")); b != "wave-2" {
				t.Errorf("branch %q, want wave-2", b)
			}
			if r := d.rec(t, "wave-2"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws {
				t.Errorf("wave-2 is not recorded as dispatched: %+v", r)
			}
		})
	}
}

// gitRepo makes a git repository with one commit at dir, and returns git's path.
func gitRepo(t *testing.T, d Deps, dir string) string {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH")
	}
	d.Git = bin
	git(t, d, "", "init", "-q", dir)
	git(t, d, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init")
	return bin
}

// git runs d's git in dir.
func git(t *testing.T, d Deps, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(d.Git, args...)
	cmd.Env, cmd.Dir = d.Env, dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
