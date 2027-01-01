package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

const date = "2026-10-18"

// testRecords holds a record for each case: o/r#11 to dispatch, o/r#12 done, o/r#13 with a
// prompt to another workspace, o/g#5 in a git project, a Linear and two private tasks, and
// batch, a record with no ref.
var testRecords = []struct{ id, fm, to, prompt string }{
	{"r-11", "state: TODO\nkind: issue\ntitle: dispatch\nrepo: o/r\nref: o/r#11\n", "", ""},
	{"r-12", "state: DONE\nkind: issue\ntitle: done already\nrepo: o/r\nref: o/r#12\nclosed: 2026-10-01\n", "", ""},
	{"g-5", "state: TODO\nkind: issue\ntitle: in git\nrepo: o/g\nref: o/g#5\n", "", ""},
	{"acme-eng-412", "state: TODO\nkind: issue\ntitle: linear\nrepo: o/r\nref: acme/ENG-412\n", "", ""},
	{"beadwork-bw-a1b2", "state: TODO\nkind: issue\ntitle: private\nrepo: o/r\nref: beadwork:o/r/bw-a1b2\n", "", ""},
	{"beadwork-bw-c3d4", "state: TODO\nkind: issue\ntitle: private, in the wrong project\nrepo: o/r\nref: beadwork:o/g/bw-c3d4\n", "", ""},
	{"r-13", "state: TODO\nkind: issue\ntitle: with a prompt\nrepo: o/r\nref: o/r#13\n", "iac", "Please do it."},
	{"batch", "state: TODO\nkind: send\ntitle: a batch\nrepo: o/r\n", "r", "/mass-implement o/r #1 #2"},
	{"waiting", "state: WAITING\nkind: issue\ntitle: stuck\nrepo: o/r\nref: o/r#15\nsummary: 'stuck: needs more'\nphase: stuck\n", "", ""},
}

// fixture is a vault holding testNote, a jj project o/r and a git project o/g, a workspace
// root, and a Dispatcher on them with a fake rex, whose new tab is w1/t9, its pane w1/p9.
type fixture struct {
	gh        *trackertest.Fake // jiraFixture's GitHub, which says what is private
	d         Dispatcher
	rex       *rextest.Fake
	jjRepo    string
	gitRepo   string
	root      string
	vault     string // the vault's directory, <repo>/worklog
	initial   string // every record as written
	jjBin     string
	gitBin    string
	toolchain []string // the env jj and git run with
	bare      string   // o/r's origin, once sandboxed gives it one
	box       *box     // playpen, once sandboxed
	shellBin  string   // the sandboxed devshell's PATH, once sandboxed
}

// about is a rework's ReworkRun.About, for a test that does not read it.
func about(string) string { return "Notes." }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{rex: rextest.New(t), root: filepath.Join(t.TempDir(), "ws")}
	var err error
	if f.jjBin, err = exec.LookPath("jj"); err != nil {
		t.Fatal("jj not found: run the tests in the dev shell")
	}
	if f.gitBin, err = exec.LookPath("git"); err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}
	f.toolchain = exectest.VCSEnv(t)

	vaultRepo := t.TempDir()
	f.vault = filepath.Join(vaultRepo, "worklog")
	for _, r := range testRecords {
		rec, err := record.Parse(r.id, []byte("---\n"+r.fm+"---\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.to != "" {
			if err := rec.SetPrompt(r.to, r.prompt); err != nil {
				t.Fatal(err)
			}
		}
		b, err := rec.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(f.vault, record.Dir, r.id+".md"), string(b))
	}
	f.initial = f.records(t)

	f.jjRepo = filepath.Join(t.TempDir(), "r")
	f.run(t, f.jjBin, "git", "init", f.jjRepo)
	f.gitRepo = filepath.Join(t.TempDir(), "g")
	f.run(t, f.gitBin, "init", f.gitRepo)
	f.run(t, f.gitBin, "-C", f.gitRepo, "commit", "--allow-empty", "-m", "init")

	// An idle omp agent, of harness glm, in o/r's checkout and in o/iac's.
	f.agents(rex.Agent{Kind: "omp", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: f.jjRepo, Status: rex.Idle},
		rex.Agent{Kind: "omp", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Cwd: "/src/iac", Status: rex.Idle})
	f.d = Dispatcher{
		Config: config.Config{
			Dispatch:    config.Dispatch{WorkspaceRoot: f.root},
			Harness:     map[string]config.Harness{"glm": {Kind: "omp", Args: []string{"--model", "glm-5"}}},
			Models:      []config.Model{{Name: "glm-5", Channels: []config.Channel{{Harness: "glm"}}}},
			TierMinimum: map[string]string{config.DefaultTier: "glm-5"},
			// o/r's workspace is found by its label, r; o/g's and o/iac's are set.
			Projects: config.Projects{Repos: map[string]config.Project{
				"o/r":   {Path: f.jjRepo},
				"o/g":   {Path: f.gitRepo, Workspace: "r"},
				"o/iac": {Path: "/src/iac", Workspace: "iac"},
			}},
		},
		Engine:  &engine.Engine{Repo: vaultRepo, Dir: "worklog"},
		Host:    f.host(f.toolchain),
		TempDir: t.TempDir(),
	}
	return f
}

// host is the fake rex in process, and the real jj and git run with env.
func (f *fixture) host(env []string) hosttools.Tools {
	return hosttools.Tools{Rex: f.rex.Client(), JJ: hosttools.Program(f.jjBin, env), Git: hosttools.Program(f.gitBin, env), Env: env}
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agents makes the fake's sessions w1, labelled r, and w2, labelled iac, holding agents.
func (f *fixture) agents(agents ...rex.Agent) {
	f.rex.Edit(func(s *rextest.State) {
		s.Sessions = nil
		s.Workspace("w1", "r")
		s.Workspace("w2", "iac")
		for _, a := range agents {
			s.Agent(a)
		}
	})
}

// run runs a real jj or git with the fixture's env, failing the test on error.
func (f *fixture) run(t *testing.T, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = f.toolchain
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, out)
	}
	return string(out)
}

// tabLabel is the label of the tab holding pane.
func (f *fixture) tabLabel(pane string) (label string) {
	f.rex.Edit(func(s *rextest.State) { label = s.TabLabel("w1/" + s.Block(pane).Window) })
	return label
}

// started reports whether dispatch made anything in rex: finding a workspace only reads.
func (f *fixture) started() bool { return f.rex.Writes() != "" }

// rec reads record id back.
func (f *fixture) rec(t *testing.T, id string) *record.Record {
	t.Helper()
	r, err := (&record.Store{Engine: f.d.Engine}).Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// records is every record's file, in id order, as one string: what a test compares to see
// that nothing was written.
func (f *fixture) records(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.vault, record.Dir, "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, p := range files {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(p + "\n" + string(src))
	}
	return b.String()
}

// path is the file of record id.
// set edits record id through the store, as another tool would.
func (f *fixture) set(t *testing.T, id string, edit func(*record.Record)) {
	t.Helper()
	if _, err := (&record.Store{Engine: f.d.Engine}).Update(context.Background(), date, "test", id, func(r *record.Record) error {
		edit(r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) path(id string) string { return filepath.Join(f.vault, record.Dir, id+".md") }

func ref(t *testing.T, s string) note.Ref {
	t.Helper()
	r, err := note.ParseRef(s, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func same(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	return ra == rb
}

// freshCalls are the rex writes of a fresh dispatch of o/r#n into ws: its tab, its agent
// started, then its prompt.
func freshCalls(ws string, n int, prompt string) string {
	return freshCallsNamed("r-"+strconv.Itoa(n), ws, prompt)
}

// freshCallsNamed is freshCalls for the agent called name.
func freshCallsNamed(name, ws, prompt string) string {
	return "window new w1 " + name + " " + ws + "\n" +
		"label w1/p9 " + name + "\n" +
		"paste w1/p9 omp --model glm-5\nsend-key w1/p9 enter\n" +
		"paste w1/p9 " + prompt + "\nsend-key w1/p9 enter\n"
}

// A fresh agent starts with the harness's arguments followed by its channel's, and the record
// keeps the model and harness it ran on (ADR 0024).
func TestFreshStartsOnItsChannel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.d.Config.Models[0].Channels[0].Args = []string{"--effort", "high"}
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.rex.Writes(), "paste w1/p9 omp --model glm-5 --effort high\n") {
		t.Errorf("rex writes:\n%s", f.rex.Writes())
	}
	if r := f.rec(t, "r-11"); r.Model != "glm-5" || r.Harness != "glm" || res.Model != "glm-5" || res.Harness != "glm" {
		t.Errorf("record model %q harness %q, result %q %q", r.Model, r.Harness, res.Model, res.Harness)
	}
}

func TestFreshJJ(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "Keep it small.")
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	if res.Workspace != ws || res.Pane != "w1/p9" || res.Item != "r-11" || res.Reused || res.Mode != Fresh {
		t.Errorf("result %+v", res)
	}
	if got := f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "root", "--name", "issue-11"); !same(t, strings.TrimSpace(got), ws) {
		t.Errorf("workspace issue-11 at %s, want %s", got, ws)
	}
	prompt := "Follow the `implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\nhttps://github.com/o/r/issues/11\n\n" +
		"When the work is committed, publish it: create the bookmark `issue-11` on its commit, push it with `jj git push -b issue-11`, " +
		"open a pull request from `issue-11` on the default branch whose body carries a line `Fixes #11`, " +
		"then move the work item to IN_REVIEW with the pull request's link as its summary.\n\nKeep it small.\n\nWhen this is done, update the worklog with the " +
		"worklog skill: work item r-11 in " + f.path("r-11") + ". Record the outcome and refresh Next."
	if got, want := f.rex.Writes(), freshCalls(ws, 11, prompt); got != want {
		t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
	}
	if r := f.rec(t, "r-11"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws || r.Summary != freshSummary || r.Phase != record.PhaseWorking {
		t.Errorf("record %+v", r)
	}
}

// TestFreshWithFlags: an unsandboxed fresh or session dispatch with ClosingFlags closes with
// `<exe> note` carrying those flags (shell-quoted), while a sandboxed fresh dispatch keeps
// ClosingSandboxed unchanged.
func TestFreshWithFlags(t *testing.T) {
	t.Parallel()
	const exe = "/bin/worklog"
	flags := config.Flags{Config: "/my cfg/worklog.toml", Vault: "/my vault/repo"}

	t.Run("unsandboxed fresh", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.d.Exe, f.d.ClosingFlags = exe, flags
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		want := send.Closing(send.Item("r-11"), f.path("r-11"), exe, flags)
		if w := f.rex.Writes(); !strings.Contains(w, want) ||
			!strings.Contains(w, "`/bin/worklog note --config '/my cfg/worklog.toml' --vault '/my vault/repo'`") {
			t.Errorf("rex writes lack closing with flags %q:\n%s", want, w)
		}
	})

	t.Run("unsandboxed session", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.d.Exe, f.d.ClosingFlags = exe, flags
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Session, ""); err != nil {
			t.Fatal(err)
		}
		want := send.Closing(send.Item("r-11"), f.path("r-11"), exe, flags)
		if w := f.rex.Writes(); !strings.Contains(w, want) {
			t.Errorf("rex writes lack closing with flags %q:\n%s", want, w)
		}
	})

	t.Run("sandboxed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.sandboxed(t)
		f.d.Exe, f.d.ClosingFlags = exe, flags
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		w := f.rex.Writes()
		if !strings.Contains(w, send.ClosingSandboxed()) {
			t.Errorf("rex writes lack ClosingSandboxed:\n%s", w)
		}
		for _, bad := range []string{"worklog note", "/my cfg/worklog.toml", "/my vault/repo"} {
			if strings.Contains(w, bad) {
				t.Errorf("sandboxed closing leaked %q:\n%s", bad, w)
			}
		}
	})
}

// TestFreshLinear dispatches a Linear ref: the checkout, jj workspace and agent are named after
// its lowercased identifier, in the project whose section holds its item, and the prompt is
// /implement with its URL. Dispatched by item id, it is the same dispatch.
func TestFreshLinear(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"ref", "item"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var res Result
			var err error
			if by == "ref" {
				res, err = f.d.Dispatch(context.Background(), date, ref(t, "acme/ENG-412"), Fresh, "")
			} else {
				res, err = f.d.DispatchItem(context.Background(), date, "acme-eng-412", Fresh, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			ws := filepath.Join(f.root, "o", "r", "eng-412")
			if res.Workspace != ws || res.Pane != "w1/p9" || res.Item != "acme-eng-412" || res.Ref != "acme/ENG-412" {
				t.Errorf("result %+v", res)
			}
			if got := f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "root", "--name", "eng-412"); !same(t, strings.TrimSpace(got), ws) {
				t.Errorf("workspace eng-412 at %s, want %s", got, ws)
			}
			prompt := "Follow the `implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\nhttps://linear.app/acme/issue/ENG-412\n\n" +
				"When the work is committed, publish it: create the bookmark `eng-412` on its commit, push it with `jj git push -b eng-412`, " +
				"open a pull request from `eng-412` on the default branch whose body carries the Linear issue eng-412 (https://linear.app/acme/issue/ENG-412), " +
				"then move the work item to IN_REVIEW with the pull request's link as its summary.\n\nWhen this is done, update the worklog with the " +
				"worklog skill: work item acme-eng-412 in " + f.path("acme-eng-412") + ". Record the outcome and refresh Next."
			if got, want := f.rex.Writes(), freshCallsNamed("r-eng-412", ws, prompt); got != want {
				t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
			}
			if r := f.rec(t, "acme-eng-412"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws {
				t.Errorf("record %+v", r)
			}
			// The tab-close guard knows the agent by that name.
			if !IsFreshAgent("r-eng-412", ws) || !IsFreshAgent("r-eng-412-2", ws) || IsFreshAgent("r-412", ws) {
				t.Error("IsFreshAgent does not recognise a Linear dispatch's agent")
			}
		})
	}
}

// TestFreshBeadwork dispatches a private task: the checkout, jj workspace and agent are named
// after its lowercased id, and the prompt carries its title, description and comments, and the
// instruction never to quote them. Dispatched by item id, it is the same dispatch.
func TestFreshBeadwork(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"ref", "item"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bw := trackertest.New(t)
			bw.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, Title: "Make the thing fast",
				Body: "Profile it first.\nThen cache.", Labels: []string{tracker.Label},
				Comments: []tracker.Comment{{Author: "bob", Text: "Try the hash map."}, {Text: "No author."}}})
			f.d.Beadwork = bw
			var res Result
			var err error
			if by == "ref" {
				res, err = f.d.Dispatch(context.Background(), date, ref(t, "beadwork:o/r/bw-a1b2"), Fresh, "Keep it small.")
			} else {
				res, err = f.d.DispatchItem(context.Background(), date, "beadwork-bw-a1b2", Fresh, "Keep it small.")
			}
			if err != nil {
				t.Fatal(err)
			}
			ws := filepath.Join(f.root, "o", "r", "bw-a1b2")
			if res.Workspace != ws || res.Pane != "w1/p9" || res.Item != "beadwork-bw-a1b2" || res.Ref != "beadwork:o/r/bw-a1b2" {
				t.Errorf("result %+v", res)
			}
			if got := f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "root", "--name", "bw-a1b2"); !same(t, strings.TrimSpace(got), ws) {
				t.Errorf("workspace bw-a1b2 at %s, want %s", got, ws)
			}
			w := f.rex.Writes()
			for _, want := range []string{
				"window new w1 r-bw-a1b2 " + ws + "\n",
				"Title: Make the thing fast", "Description:\nProfile it first.\nThen cache.",
				"bob:\nTry the hash map.", "(unknown):\nNo author.", "on its branch `bw-a1b2`",
				"Never quote the task", "from the diff",
				"create the bookmark `bw-a1b2` on its commit, push it with `jj git push -b bw-a1b2`",
				"open a pull request from `bw-a1b2` on the default branch, with none of the task in it",
				"move the work item to IN_REVIEW", "Keep it small.", "work item beadwork-bw-a1b2 in " + f.path("beadwork-bw-a1b2"),
			} {
				if !strings.Contains(w, want) {
					t.Errorf("rex writes lack %q:\n%s", want, w)
				}
			}
			if strings.Contains(w, "/implement") || strings.Contains(w, "/skill:implement") || strings.Contains(w, "Follow the `implement` skill:") {
				t.Errorf("a private task has no URL to implement:\n%s", w)
			}
			if r := f.rec(t, "beadwork-bw-a1b2"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws {
				t.Errorf("record %+v", r)
			}
			// The tab-close guard knows the agent by that name.
			if !IsFreshAgent("r-bw-a1b2", ws) || !IsFreshAgent("r-bw-a1b2-2", ws) || IsFreshAgent("r-a1b2", ws) {
				t.Error("IsFreshAgent does not recognise a private task's agent")
			}
		})
	}
}

func TestFreshBeadworkRefuses(t *testing.T) {
	t.Parallel()
	task := tracker.Issue{Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, Title: "T", Labels: []string{tracker.Label}}
	for _, c := range []struct {
		name string
		bw   func(t *testing.T) tracker.Tracker
		ref  string
		want string
	}{
		{"no private tracker", func(*testing.T) tracker.Tracker { return nil }, "beadwork:o/r/bw-a1b2", "no private tracker"},
		{"task unknown", func(t *testing.T) tracker.Tracker { return trackertest.New(t) }, "beadwork:o/r/bw-a1b2", "reading the task"},
		{"task closed", func(t *testing.T) tracker.Tracker {
			f := trackertest.New(t)
			c := task
			c.State = tracker.Closed
			f.Add(c)
			return f
		}, "beadwork:o/r/bw-a1b2", "is closed"},
		{"record in another project", func(t *testing.T) tracker.Tracker {
			f := trackertest.New(t)
			c := task
			c.Ref.Repo, c.Ref.Task = "o/g", "bw-c3d4"
			f.Add(c)
			return f
		}, "beadwork:o/g/bw-c3d4", "is in the project"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.d.Beadwork = c.bw(t)
			_, err := f.d.Dispatch(context.Background(), date, ref(t, c.ref), Fresh, "")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if f.started() {
				t.Errorf("rex was written to: %s", f.rex.Writes())
			}
			if _, err := os.Stat(filepath.Join(f.root, "o", "r", "bw-a1b2")); err == nil {
				t.Error("a checkout was made")
			}
		})
	}
}

// TestFreshReuses dispatches the same ref again, once its worker stopped and its record is
// WAITING (an escalation's re-dispatch): the workspace is reused, and the record, claimed again,
// gets the new marker.
func TestFreshReuses(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws, "work.txt"), "in flight")
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "IN_PROGRESS") {
		t.Fatalf("a record whose worker runs is dispatched again: %v", err)
	}
	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: needs a bigger model" })
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reused || res.Workspace != ws {
		t.Errorf("result %+v", res)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "work.txt")); err != nil || string(b) != "in flight" {
		t.Errorf("the workspace was clobbered: %q %v", b, err)
	}
	if r := f.rec(t, "r-11"); r.State != note.InProgress || r.WS != ws || r.Pane != "w1/p10" || r.Summary != freshSummary {
		t.Errorf("record %+v", r)
	}
}

func TestFreshRefusesAnotherWorkspace(t *testing.T) {
	t.Parallel()
	t.Run("the ref's jj workspace name elsewhere", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		elsewhere := filepath.Join(t.TempDir(), "mine")
		f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "add", "--name", "issue-11", elsewhere)
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), filepath.Base(elsewhere)) {
			t.Fatalf("err %v, want the other workspace's path", err)
		}
		if f.started() || f.records(t) != f.initial {
			t.Error("dispatch went on")
		}
	})
	t.Run("the ref's jj workspace, its directory gone", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ws := filepath.Join(f.root, "o", "r", "issue-11")
		if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
			t.Fatal(err)
		}
		f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "add", "--name", "issue-11", ws)
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), "jj workspace forget issue-11") {
			t.Fatalf("err %v, want the way out", err)
		}
		if f.started() {
			t.Error("dispatch went on")
		}
	})
	t.Run("something else at the path", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ws := filepath.Join(f.root, "o", "r", "issue-11")
		write(t, filepath.Join(ws, "x"), "")
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), ws) {
			t.Fatalf("err %v, want the path", err)
		}
		if f.started() {
			t.Error("dispatch went on")
		}
	})
	t.Run("the ref's git branch in another worktree", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		elsewhere := filepath.Join(t.TempDir(), "mine")
		f.run(t, f.gitBin, "-C", f.gitRepo, "worktree", "add", "-b", "issue-5", elsewhere)
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), filepath.Base(elsewhere)) {
			t.Fatalf("err %v, want the other worktree's path", err)
		}
		if f.started() {
			t.Error("dispatch went on")
		}
	})
}

func TestFreshGit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := filepath.Join(f.root, "o", "g", "issue-5")
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reused || res.Workspace != ws {
		t.Errorf("result %+v", res)
	}
	if b := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "branch", "--show-current")); b != "issue-5" {
		t.Errorf("branch %q", b)
	}
	if r := f.rec(t, "g-5"); r.WS != ws {
		t.Errorf("record %+v", r)
	}
	// Reused as it is, its worker stopped; then, its directory gone, pruned and added again on
	// its branch.
	waiting := func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" }
	f.set(t, "g-5", waiting)
	if res, err = f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, ""); err != nil || !res.Reused {
		t.Fatalf("again: %+v %v", res, err)
	}
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	f.set(t, "g-5", waiting)
	if res, err = f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, ""); err != nil || res.Reused {
		t.Fatalf("after removal: %+v %v", res, err)
	}
	if b := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "branch", "--show-current")); b != "issue-5" {
		t.Errorf("branch %q", b)
	}
}

// TestFreshRexFails leaves the workspace and the item as they were, and says so.
func TestFreshRexFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"start": ""} })
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "rex api call block.event: start failed") || !strings.Contains(err.Error(), ws) || !strings.Contains(err.Error(), "w1/p9") {
		t.Fatalf("err %v, want rex's reason, the workspace and the pane", err)
	}
	if _, err := os.Stat(ws); err != nil {
		t.Errorf("workspace: %v", err)
	}
	if f.records(t) != f.initial {
		t.Errorf("the records changed:\n%s", f.records(t))
	}
}

// TestFreshPromptFails names a failed prompt by rex's call, not by the prompt, and leaves the
// item where it was. rex's tests cover a prompt not taken, which fails the same way.
func TestFreshPromptFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} })
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "Today.")
	if err == nil || !strings.Contains(err.Error(), "rex api call block.event: prompt failed") || !strings.Contains(err.Error(), ws) || !strings.Contains(err.Error(), "w1/p9") {
		t.Fatalf("err %v, want rex's reason, the workspace and the pane", err)
	}
	if strings.Contains(err.Error(), "Today.") {
		t.Errorf("err %v holds the prompt", err)
	}
	if !strings.Contains(err.Error(), "is not moved") {
		t.Errorf("err %v does not say the record stays", err)
	}
	if f.records(t) != f.initial {
		t.Errorf("the claim stayed after the prompt failed:\n%s", f.records(t))
	}
}

// TestFreshClaimFails reports the started agent's pane when the record cannot be claimed, and
// never prompts it.
func TestFreshClaimFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.rex.Edit(func(s *rextest.State) {
		s.OnStart = &rextest.File{Path: f.path("r-11"), Text: "not a record"}
	})
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "w1/p9") || !strings.Contains(err.Error(), "not claimed") {
		t.Fatalf("err %v, want the pane", err)
	}
	if strings.Contains(f.rex.Writes(), "Follow the `implement` skill:") || strings.Contains(f.rex.Writes(), "https://github.com/o/r/issues/11") {
		t.Errorf("the agent was prompted:\n%s", f.rex.Writes())
	}
}

// TestFreshClaimsBeforePrompt: when rex is told to type the prompt, the record already reads
// IN_PROGRESS with the agent's pane and the workspace (ADR 0021): the order is the claim, then
// the work.
func TestFreshClaimsBeforePrompt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	seen := filepath.Join(t.TempDir(), "at-prompt.md")
	f.rex.Edit(func(s *rextest.State) { s.OnPrompt = &rextest.Copy{From: f.path("r-11"), To: seen} })
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("rex was never prompted: %v", err)
	}
	r, err := record.Parse("r-11", b)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != res.Workspace {
		t.Errorf("when rex was prompted the record was %s, pane %q, ws %q: want IN_PROGRESS in w1/p9 at %s", r.State, r.Pane, r.WS, res.Workspace)
	}
}

// TestClaimed refuses a record that is claimed, naming its state, in both modes, before anything
// is made or sent; WAITING and IN_REVIEW, which a stopped worker leaves, are dispatched again.
func TestClaimed(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{Fresh, Session} {
		for _, state := range []note.State{note.InProgress, note.Done, note.Dropped} {
			t.Run(mode+"/"+state.String(), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary, r.Closed = state, "x", "2026-10-01" })
				before := f.records(t)
				for _, run := range []func() error{
					func() error {
						_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), mode, "")
						return err
					},
					func() error { _, err := f.d.DispatchItem(context.Background(), date, "r-11", mode, ""); return err },
				} {
					if err := run(); err == nil || !strings.Contains(err.Error(), state.String()) {
						t.Errorf("err %v does not name %s", err, state)
					}
				}
				if f.started() || f.records(t) != before {
					t.Errorf("a refused dispatch acted")
				}
				if _, err := os.Stat(f.root); !os.IsNotExist(err) {
					t.Errorf("workspace root: %v", err)
				}
			})
		}
	}
	for _, state := range []note.State{note.Waiting, note.InReview} {
		t.Run("again/"+state.String(), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = state, "stuck: x" })
			if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			if r := f.rec(t, "r-11"); r.State != note.InProgress || r.Summary != freshSummary {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestSession sends to an available agent of the item's harness, as `worklog send` does, and
// records its pane on the item.
func TestSession(t *testing.T) {
	t.Parallel()
	t.Run("the item's prompt, to its workspace", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#13"), Session, "Today.")
		if err != nil {
			t.Fatal(err)
		}
		if res.Pane != "w2/p1" || res.To != "iac" || res.Item != "r-13" || !res.Note.Changed {
			t.Errorf("result %+v", res)
		}
		want := "paste w2/p1 Please do it.\n\nToday.\n\nWhen this is done, update the " +
			"worklog with the worklog skill: work item r-13 in " + f.path("r-13") + ". Record the outcome and refresh Next.\nsend-key w2/p1 enter\n"
		if got := f.rex.Writes(); got != want {
			t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
		}
		if r := f.rec(t, "r-13"); r.Pane != "w2/p1" || r.WS != "" || r.State != note.InProgress || r.Summary != sessionSummary || r.Phase != record.PhaseWorking {
			t.Errorf("record %+v", r)
		}
	})
	t.Run("a Linear ref, to the project of its item", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "acme/ENG-412"), Session, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.Pane != "w1/p1" || res.To != "r" || res.Item != "acme-eng-412" {
			t.Errorf("result %+v", res)
		}
		want := "paste w1/p1 /skill:implement https://linear.app/acme/issue/ENG-412" +
			"\n\nWhen this is done, update the worklog with the worklog skill: work item acme-eng-412 in " + f.path("acme-eng-412") +
			". Record the outcome and refresh Next.\nsend-key w1/p1 enter\n"
		if got := f.rex.Writes(); got != want {
			t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("/implement, to the project's session", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		for _, c := range []struct{ ref, what, path string }{{"o/r#11", "work item r-11", f.path("r-11")}, {"o/r#40", "o/r#40", filepath.Join(f.vault, record.Dir)}} {
			f.rex.ClearCalls()
			res, err := f.d.Dispatch(context.Background(), date, ref(t, c.ref), "", "")
			if err != nil {
				t.Fatal(err)
			}
			if res.Pane != "w1/p1" || res.To != "r" || res.Mode != Session {
				t.Errorf("result %+v", res)
			}
			n := strings.TrimPrefix(c.ref, "o/r#")
			want := "paste w1/p1 /skill:implement https://github.com/o/r/issues/" + n +
				"\n\nWhen this is done, update the worklog with the worklog skill: " + c.what + " in " + c.path +
				". Record the outcome and refresh Next.\nsend-key w1/p1 enter\n"
			if got := f.rex.Writes(); got != want {
				t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
			}
		}
		if r := f.rec(t, "r-11"); r.Pane != "w1/p1" || r.State != note.InProgress {
			t.Errorf("record %+v", r)
		}
	})
	t.Run("no available agent spawns one", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.agents(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: f.jjRepo, Status: rex.Idle},
			rex.Agent{Kind: "omp", Name: "r-glm-glm-5", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Cwd: f.jjRepo, Status: rex.Working},
			rex.Agent{Kind: "omp", Workspace: "w1", Tab: "w1/t3", Pane: "w1/p3", Cwd: f.root + "/o/r/issue-9", Status: rex.Idle})
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Session, "")
		if err != nil || res.Pane != "w1/p9" {
			t.Fatalf("%+v, %v", res, err)
		}
		if want := "window new w1 r-glm-glm-5-2 " + f.jjRepo + "\nlabel w1/p9 r-glm-glm-5-2\n" +
			"paste w1/p9 omp --model glm-5\nsend-key w1/p9 enter\npaste w1/p9 "; !strings.Contains(f.rex.Writes(), want) {
			t.Errorf("rex writes:\n%s\nwant:\n%s", f.rex.Writes(), want)
		}
		if r := f.rec(t, "r-11"); r.Pane != "w1/p9" {
			t.Errorf("record %+v", r)
		}
	})
}

func TestRefuses(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []struct {
		ref, mode, want string
	}{
		{"o/r#12", Fresh, "DONE"},
		{"o/r#12", Session, "DONE"},
		{"o/r#40", Fresh, "no record"},
		{"x/y#1", Fresh, "x/y"},
		{"o/r#11", "later", "mode"},
		{"acme/ENG-999", Fresh, "item_upsert"},
		{"acme/ENG-999", Session, "item_upsert"},
	} {
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, c.ref), c.mode, ""); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v, want %q", c.ref, c.mode, err, c.want)
		}
	}
	if _, err := f.d.Dispatch(context.Background(), "2026-02-30", ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "not a date") {
		t.Errorf("a bad date: %v", err)
	}
	if _, err := f.d.DispatchItem(context.Background(), date, "missing", Fresh, ""); err == nil || !strings.Contains(err.Error(), "no record missing") {
		t.Errorf("no record: %v", err)
	}
	g := f.d
	g.Config.TierMinimum = nil
	if _, err := g.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "tier_minimum") {
		t.Errorf("no harness: %v", err)
	}
	// A workspace the marker cannot record is refused before it is made.
	g = f.d
	g.Config.Dispatch.WorkspaceRoot = filepath.Join(f.root, "Application Support")
	if _, err := g.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "whitespace") {
		t.Errorf("a root with a space: %v", err)
	}
	if len(f.rex.Calls()) != 0 || f.records(t) != f.initial {
		t.Error("a refused dispatch acted")
	}
	if _, err := os.Stat(f.root); !os.IsNotExist(err) {
		t.Errorf("workspace root: %v", err)
	}
}

// TestProjectWorkspace resolves a project's workspace: the override, else the one workspace
// with a pane in the checkout, else the one labelled with the repo's name, else none, and it has
// no checkout to create one at. The tools tests cover creation.
func TestProjectWorkspace(t *testing.T) {
	t.Parallel()
	type pane struct{ ws, cwd string }
	for _, c := range []struct {
		name     string
		repo     string
		override config.Project
		panes    []pane
		want     string   // the workspace id; "" for an error
		errs     []string // what the error names
		calls    []string // every call made, when set
	}{
		{
			name:     "the override wins over a pane and the label",
			repo:     "o/r",
			override: config.Project{Workspace: "iac"},
			panes:    []pane{{"w3", "/src/o/r"}},
			want:     "w2",
			calls:    []string{"session.list"},
		},
		{
			name:     "an override labelling no workspace",
			repo:     "o/r",
			override: config.Project{Workspace: "gone"},
			errs:     []string{"no checkout of it at /src/o/r", `projects."o/r".path`},
		},
		{
			name:  "a pane in the checkout wins over the label",
			repo:  "o/r",
			panes: []pane{{"w2", "/src/o/other"}, {"w3", "/src/o/r"}},
			want:  "w3",
		},
		{
			name:  "a pane under the checkout, its path uncleaned",
			repo:  "o/r",
			panes: []pane{{"w3", "/src/o/r/./sub/../sub/"}},
			want:  "w3",
		},
		{
			name:  "panes of one workspace are one match",
			repo:  "o/r",
			panes: []pane{{"w3", "/src/o/r"}, {"w3", "/src/o/r/a"}},
			want:  "w3",
		},
		{
			name:  "a sibling sharing the checkout's prefix is not under it",
			repo:  "o/r",
			panes: []pane{{"w3", "/src/o/rc"}, {"w2", "/src/o"}, {"w2", "relative/src/o/r"}},
			want:  "w1",
		},
		{
			name:  "panes of two workspaces in the checkout",
			repo:  "o/r",
			panes: []pane{{"w2", "/src/o/r"}, {"w3", "/src/o/r/x"}},
			errs:  []string{`"iac" (w2)`, `"misc" (w3)`, "/src/o/r", `projects."o/r".workspace`},
		},
		{
			name:     "a path override is where panes are looked for",
			repo:     "o/r",
			override: config.Project{Path: "/elsewhere/r"},
			panes:    []pane{{"w3", "/src/o/r"}, {"w2", "/elsewhere/r"}},
			want:     "w2",
		},
		{
			name:  "no pane and no label",
			repo:  "o/nothing",
			panes: []pane{{"w3", "/src/o/r"}},
			errs:  []string{"no workspace for o/nothing", "no checkout of it at /src/o/nothing", "nothing is cloned"},
		},
		{
			name: "two workspaces labelled with the repo's name",
			repo: "o/dup",
			errs: []string{`2 workspaces labelled "dup"`, `projects."o/dup".workspace`},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := rextest.New(t)
			f.Edit(func(s *rextest.State) {
				for _, w := range [][2]string{{"w1", "r"}, {"w2", "iac"}, {"w3", "misc"}, {"w4", "dup"}, {"w5", "dup"}} {
					s.Workspace(w[0], w[1])
				}
				for i, p := range c.panes {
					n := strconv.Itoa(i + 1)
					s.Pane(rex.Pane{ID: p.ws + "/p" + n, Workspace: p.ws, Tab: p.ws + "/t" + n, Cwd: p.cwd})
				}
			})
			projects := config.Projects{Root: "/src", Repos: map[string]config.Project{c.repo: c.override}}
			got, err := send.ProjectWorkspace(context.Background(), f.Client(), projects, c.repo)
			if c.want == "" {
				if err == nil {
					t.Fatalf("got %+v, want an error", got)
				}
				for _, e := range c.errs {
					if !strings.Contains(err.Error(), e) {
						t.Errorf("error %q lacks %q", err, e)
					}
				}
				return
			}
			if err != nil || got.ID != c.want {
				t.Fatalf("got %+v %v, want %s", got, err, c.want)
			}
			if w := f.Writes(); w != "" {
				t.Errorf("rex written to:\n%s", w)
			}
			if c.calls != nil && !slices.Equal(f.Calls(), c.calls) {
				t.Errorf("rex calls %q, want %q", f.Calls(), c.calls)
			}
		})
	}
}

// TestFreshByConvention dispatches a ref of a project with no entry: its checkout is under
// projects.root, and its workspace the one with a pane there.
func TestFreshByConvention(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	root := t.TempDir()
	f.d.Config.Projects = config.Projects{Root: root}
	checkout := filepath.Join(root, "o", "r")
	if err := os.MkdirAll(filepath.Dir(checkout), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.jjRepo, checkout); err != nil {
		t.Fatal(err)
	}
	f.rex.Edit(func(s *rextest.State) {
		s.Pane(rex.Pane{ID: "w2/p5", Workspace: "w2", Tab: "w2/t5", Cwd: filepath.Join(checkout, "sub")})
	})
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.To != "iac" || !strings.Contains(f.rex.Writes(), "window new w2 ") {
		t.Errorf("result %+v, rex writes:\n%s", res, f.rex.Writes())
	}

	// A project with no checkout under the root is refused before rex is asked.
	f.rex.ClearCalls()
	_, err = f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), filepath.Join(root, "o", "g")) {
		t.Fatalf("err %v, want the conventional path", err)
	}
	if calls := f.rex.Calls(); len(calls) != 0 {
		t.Errorf("rex was asked: %q", calls)
	}
}

// TestFreshFindsAgentByName covers an item with no marker, as one carried over from an earlier
// day has: its previous worker is found in rex by the name the dispatch is about to use.
func TestFreshFindsAgentByName(t *testing.T) {
	t.Parallel()
	ws := func(f *fixture, n string) string { return filepath.Join(f.root, "o", "r", n) }
	for _, status := range []string{rex.Working, rex.Blocked} {
		t.Run("refuses while "+status, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.agents(rex.Agent{Kind: "omp", Name: "r-11-2", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: ws(f, "issue-11"), Status: status})
			_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			want := "r-11: its worker is still running, by the name this dispatch uses: r-11-2 in pane w1/p4 is " + status
			if err == nil || !strings.Contains(err.Error(), want[1:]) {
				t.Fatalf("err %v, want %q", err, want)
			}
			if f.started() || f.records(t) != f.initial {
				t.Errorf("dispatch went on; rex writes:\n%s", f.rex.Writes())
			}
			if _, err := os.Stat(ws(f, "issue-11")); err == nil {
				t.Error("the checkout was made")
			}
		})
	}
	t.Run("closes a finished agent's tab and goes on", func(t *testing.T) {
		t.Parallel()
		for _, status := range []string{rex.Idle, rex.Done} {
			f := newFixture(t)
			f.agents(rex.Agent{Kind: "omp", Name: "r-11", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: ws(f, "issue-11"), Status: status})
			res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatal(err)
			}
			if res.Closed != "w1/t4" || !strings.HasPrefix(f.rex.Writes(), "close w1/t4\n") {
				t.Errorf("%s: closed %q, rex writes:\n%s", status, res.Closed, f.rex.Writes())
			}
			if !strings.Contains(f.rex.Writes(), "label w1/p9 r-11\n") {
				t.Errorf("%s: the name is not free again:\n%s", status, f.rex.Writes())
			}
		}
	})
	t.Run("keeps a renamed agent's tab", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.agents(rex.Agent{Kind: "omp", Name: "mine", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Status: rex.Working})
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil || res.Closed != "" || strings.Contains(f.rex.Writes(), "close ") {
			t.Fatalf("res %+v, err %v, rex writes:\n%s", res, err, f.rex.Writes())
		}
	})
	t.Run("leaves a same-named agent of another cwd alone", func(t *testing.T) {
		t.Parallel()
		for _, cwd := range []string{filepath.Join(t.TempDir(), "x", "r", "issue-11"), ""} {
			f := newFixture(t)
			f.agents(rex.Agent{Kind: "omp", Name: "r-11", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: cwd, Status: rex.Working})
			if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatalf("cwd %q: %v", cwd, err)
			}
			calls := f.rex.Writes()
			if strings.Contains(calls, "close ") || !strings.Contains(calls, "label w1/p9 r-11-2\n") {
				t.Errorf("cwd %q: rex writes:\n%s\nwant no close and the agent named r-11-2", cwd, calls)
			}
		}
	})
	t.Run("leaves another issue's agent alone", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.agents(rex.Agent{Kind: "omp", Name: "r-12", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Status: rex.Working})
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a marker's worker and another of the name both close", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.agents(rex.Agent{Kind: "omp", Name: "r-11", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: ws(f, "issue-11"), Status: rex.Idle},
			rex.Agent{Kind: "omp", Name: "r-11-2", Workspace: "w1", Tab: "w1/t5", Pane: "w1/p5", Cwd: filepath.Join(ws(f, "issue-11"), "sub"), Status: rex.Done})
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil || res.Closed != "w1/t4, w1/t5" {
			t.Fatalf("res %+v, err %v", res, err)
		}
	})
}

// TestPublishBranchIsCheckoutName pins that the branch a fresh dispatch's worker is told to push
// is the name of the checkout's directory, the head branch bosun's passes look the PR up by.
func TestPublishBranchIsCheckoutName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, dir := SplitCheckout(res.Workspace)
	if want := "jj git push -b " + dir + "`"; !strings.Contains(f.rex.Writes(), want) {
		t.Errorf("the prompt does not push the branch %q, the checkout's directory name:\n%s", dir, f.rex.Writes())
	}
}

// failingJJ is a jj that fails `workspace add` partway, as a signing error does: it makes the
// directory and the git worktree record of the colocated project, then exits 1. Anything else
// goes to the real jj.
func (f *fixture) failingJJ(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "jj")
	script := "for a; do [ \"$a\" = add ] && add=1; last=$a; done\n" +
		"if [ -n \"$add\" ]; then\n" +
		"  " + f.gitBin + " -C \"$QM_PROJECT\" worktree add --detach \"$last\" >/dev/null 2>&1\n" +
		"  echo 'Error: signing failed' >&2\n  exit 1\nfi\n" +
		"exec " + f.jjBin + " \"$@\"\n"
	if err := exectest.WriteScript(bin, script); err != nil {
		t.Fatal(err)
	}
	return bin
}

// TestFreshCheckoutFails leaves no checkout when `jj workspace add` fails after it made the
// directory and the git worktree record, so the next attempt is not in its way; a directory
// that was there before is left alone.
func TestFreshCheckoutFails(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*fixture, string, string) {
		f := newFixture(t)
		project := filepath.Join(t.TempDir(), "colocated")
		f.run(t, f.jjBin, "git", "init", "--colocate", project)
		f.run(t, f.jjBin, "-R", project, "new", "-m", "base")
		f.d.Config.Projects.Repos["o/r"] = config.Project{Path: project}
		env := append(slices.Clone(f.toolchain), "QM_PROJECT="+project)
		f.d.Host = f.host(env)
		f.d.Host.JJ = hosttools.Program(f.failingJJ(t), env)
		return f, project, filepath.Join(f.root, "o", "r", "issue-11")
	}
	t.Run("what it made is removed", func(t *testing.T) {
		t.Parallel()
		f, project, ws := setup(t)
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), "signing failed") {
			t.Fatalf("err %v, want jj's reason", err)
		}
		if _, err := os.Lstat(ws); err == nil {
			t.Error("the half-made checkout is still there")
		}
		if got := f.run(t, f.gitBin, "-C", project, "worktree", "list", "--porcelain"); strings.Contains(got, "issue-11") {
			t.Errorf("the worktree record is still there:\n%s", got)
		}
		if f.started() || f.records(t) != f.initial {
			t.Error("dispatch went on")
		}
	})
	t.Run("a directory that was there is left alone", func(t *testing.T) {
		t.Parallel()
		f, _, ws := setup(t)
		write(t, filepath.Join(ws, "mine.txt"), "keep")
		_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), "exists and is not the ref's workspace") {
			t.Fatalf("err %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(ws, "mine.txt")); err != nil || string(b) != "keep" {
			t.Errorf("the directory was touched: %q %v", b, err)
		}
	})
}

// TestFreshGitCheckoutFails removes the directory a failed `git worktree add` left.
func TestFreshGitCheckoutFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bin := filepath.Join(t.TempDir(), "git")
	script := "for a; do [ \"$a\" = add ] && add=1; last=$a; done\n" +
		"if [ -n \"$add\" ]; then mkdir -p \"$last\"; echo 'fatal: no' >&2; exit 128; fi\n" +
		"exec " + f.gitBin + " \"$@\"\n"
	if err := exectest.WriteScript(bin, script); err != nil {
		t.Fatal(err)
	}
	f.d.Host.Git = hosttools.Program(bin, f.toolchain)
	ws := filepath.Join(f.root, "o", "g", "issue-5")
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/g#5"), Fresh, ""); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the half-made checkout is still there")
	}
}

// TestFreshBatch dispatches a record with no ref by its id: its workspace, jj workspace and
// agent are named after it, the prompt is the record's own, and the record is claimed.
func TestFreshBatch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	res, err := f.d.DispatchItem(context.Background(), date, "batch", Fresh, "Skip #2.")
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(f.root, "o", "r", "batch")
	if res.Workspace != ws || res.Item != "batch" || res.Ref != "" || res.Path != f.path("batch") {
		t.Errorf("result %+v", res)
	}
	prompt := "Follow the `mass-implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\n" +
		"o/r #1 #2\n\nSkip #2.\n\nWhen this is done, update the worklog with the worklog skill: work item batch in " +
		f.path("batch") + ". Record the outcome and refresh Next."
	if got, want := f.rex.Writes(), freshCallsNamed("r-batch", ws, prompt); got != want {
		t.Errorf("rex writes:\n%s\nwant:\n%s", got, want)
	}
	if r := f.rec(t, "batch"); r.State != note.InProgress || r.Pane != "w1/p9" || r.WS != ws {
		t.Errorf("record %+v", r)
	}
}

// TestFreshTrusts adds the checkout to an antigravity harness's trust_file, once however often
// it is dispatched, and keeps the rest of the file.
func TestFreshTrusts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	file := f.antigravity(t, `{"model": "m", "trustedWorkspaces": ["/other"]}`)
	for range 2 {
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Model             string
			TrustedWorkspaces []string
		}
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(f.root, "o", "r", "issue-11")
		if got.Model != "m" || !slices.Equal(got.TrustedWorkspaces, []string{"/other", ws}) {
			t.Errorf("trust file %s", b)
		}
		f.agents() // its worker is gone, and the record waits
		f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" })
	}
}

// TestFreshTrustsBeforeStart: what rex writes over the trust file as the agent starts is what
// stays, so the checkout was added before.
func TestFreshTrustsBeforeStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	file := f.antigravity(t, "{}")
	f.rex.Edit(func(s *rextest.State) { s.OnStart = &rextest.File{Path: file, Text: "started"} })
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "started" {
		t.Errorf("trust file %q, %v: written after the agent started", b, err)
	}
}

// TestFreshTrustFails starts no agent and leaves the record when the trust file does not parse.
func TestFreshTrustFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	file := f.antigravity(t, "{not json")
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), filepath.Base(file)) || !strings.Contains(err.Error(), "is not moved") {
		t.Fatalf("err %v, want one naming the file", err)
	}
	if f.started() {
		t.Errorf("rex was written to: %s", f.rex.Writes())
	}
	if f.records(t) != f.initial {
		t.Errorf("the records changed:\n%s", f.records(t))
	}
}

// antigravity makes the default harness an antigravity one whose trust file holds body, and
// returns the file.
func (f *fixture) antigravity(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "settings.json")
	write(t, file, body)
	f.d.Config.Harness = map[string]config.Harness{"glm": {Kind: "antigravity", Command: "agy", TrustFile: file}}
	return file
}

// members makes o/r#1 and o/r#2 members of the record batch, now of kind batch.
func (f *fixture) members(t *testing.T) {
	t.Helper()
	f.set(t, "batch", func(r *record.Record) { r.Kind = record.KindBatch })
	for _, n := range []string{"1", "2"} {
		write(t, f.path("r-"+n), "---\nstate: TODO\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#"+n+"\nbatch: batch\n---\n")
	}
	f.initial = f.records(t)
}

// TestBatchClaimsMembers moves a batch's members to IN_PROGRESS with it, with no marker of their
// own, in either mode; dispatched again, the batch keeps them.
func TestBatchClaimsMembers(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{Fresh, Session} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.members(t)
			for range 2 {
				if _, err := f.d.DispatchItem(context.Background(), date, "batch", mode, ""); err != nil {
					t.Fatal(err)
				}
				if r := f.rec(t, "batch"); r.State != note.InProgress || r.Pane == "" {
					t.Errorf("batch %+v", r)
				}
				for _, id := range []string{"r-1", "r-2"} {
					if r := f.rec(t, id); r.State != note.InProgress || r.Pane != "" || r.WS != "" || r.Summary != "dispatched in batch batch" {
						t.Errorf("member %+v", r)
					}
				}
				if mode == Fresh {
					f.agents() // its worker is gone
				}
				f.set(t, "batch", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" })
			}
		})
	}
}

// TestBatchRefusesAClaimedMember starts nothing and writes nothing when someone else has a
// member.
func TestBatchRefusesAClaimedMember(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{Fresh, Session} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.members(t)
			f.set(t, "r-2", func(r *record.Record) { r.State = note.InProgress })
			before := f.records(t)
			_, err := f.d.DispatchItem(context.Background(), date, "batch", mode, "")
			if !errors.Is(err, record.ErrClaimed) || !strings.Contains(err.Error(), "r-2, a member of batch, is IN_PROGRESS") {
				t.Errorf("err %v, want ErrClaimed naming r-2", err)
			}
			if f.started() || f.records(t) != before {
				t.Errorf("rex writes %q, records:\n%s", f.rex.Writes(), f.records(t))
			}
			if _, err := os.Lstat(filepath.Join(f.root, "o", "r", "batch")); err == nil {
				t.Error("a checkout was made")
			}
		})
	}
}

// TestBatchPromptFails puts the batch and its members back when the prompt is not taken.
func TestBatchPromptFails(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{Fresh, Session} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.members(t)
			f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} })
			if _, err := f.d.DispatchItem(context.Background(), date, "batch", mode, ""); err == nil {
				t.Fatal("no error")
			}
			if got := f.records(t); got != f.initial {
				t.Errorf("records:\n%s\nwant:\n%s", got, f.initial)
			}
		})
	}
}

// TestFreshPerimeter: a fresh dispatch respects the project's perimeter and skips outside
// accounts even when they are listed first.
func TestFreshPerimeter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.d.Config.Harness = map[string]config.Harness{
		"claude":      {Kind: "claude"},
		"claude-work": {Kind: "claude", Command: "claude-work", Account: "work"},
	}
	f.d.Config.Account = map[string]config.Account{"work": {Reserved: true}}
	f.d.Config.Models = []config.Model{
		{Name: "opus", Channels: []config.Channel{{Harness: "claude"}, {Harness: "claude-work"}}},
	}
	f.d.Config.TierMinimum = map[string]string{config.DefaultTier: "opus"}
	f.d.Config.Projects.Wildcards = map[string]config.Project{"o": {Accounts: []string{"work"}}}

	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Harness != "claude-work" || res.Model != "opus" {
		t.Fatalf("dispatched on %s/%s, want opus/claude-work", res.Model, res.Harness)
	}
	if w := f.rex.Writes(); !strings.Contains(w, "claude-work") {
		t.Errorf("rex writes did not start claude-work:\n%s", w)
	}
}

// box is playpen's environment for the fixture's configuration as it is at each call, which a test
// may change after sandboxed.
type box struct {
	d    *Dispatcher
	host hosttools.Tools
	at   sandbox.Paths
}

func (b *box) now() environment.Environments {
	return sandbox.Environments(b.d.Config, b.host, func(command string) sandbox.Paths {
		at := b.at
		at.Exe = command
		return at
	}, b.d.Machines, b.d.TempDir)
}

func (b *box) For(c environment.Placed) (environment.Environment, error) {
	return b.now().For(c)
}
func (b *box) Reviewer(c environment.Placed) (environment.Environment, error) {
	return b.now().Reviewer(c)
}
func (b *box) Named(name string) (environment.Environment, error) { return b.now().Named(name) }
func (b *box) Collect(c environment.Placed) environment.Collected { return b.now().Collect(c) }
func (b *box) Remove(c environment.Placed) []string               { return b.now().Remove(c) }
func (b *box) Sweep(ctx context.Context, runs func() ([]environment.Checkout, error)) []string {
	return b.now().Sweep(ctx, runs)
}
func (b *box) Missing(c environment.Placed) error { return b.now().Missing(c) }
func (b *box) Rest(ctx context.Context, c environment.Placed, read environment.Reading) error {
	return b.now().Rest(ctx, c, read)
}

// inEnvironment makes the fixture's harness a claude one that runs in a fake environment, with
// nothing of playpen: o/r has a trunk and an origin to clone.
func (f *fixture) inEnvironment(t *testing.T) *environmenttest.Fake {
	t.Helper()
	write(t, filepath.Join(f.jjRepo, "a.txt"), "a\n")
	f.run(t, f.jjBin, "-R", f.jjRepo, "commit", "-m", "a")
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "main", "-r", "@-")
	f.bare = f.withOrigin(t, f.jjRepo, "o/r")
	jjCfg := filepath.Join(t.TempDir(), "jj.toml")
	write(t, jjCfg, "[user]\nname = \"Dev\"\nemail = \"dev@example.com\"\n[revset-aliases]\n\"trunk()\" = \"main\"\n"+exectest.JJGit(t))
	f.d.Host = f.host(append(slices.Clone(f.toolchain), "JJ_CONFIG="+jjCfg))
	env := environmenttest.New(t)
	f.d.Environment = environment.Set{Default: env}
	f.d.Config.Harness = map[string]config.Harness{"glm": {Kind: "claude", Sandbox: config.SandboxPlaypen, Args: []string{"--model", "opus"}}}
	return env
}

// sandboxed makes the fixture's harness a claude one that runs in playpen (ADR 0025): o/r's
// trunk, its main bookmark, holds a flake, nix and playpen are fakes, and claude is found on
// the sandbox's PATH. It returns playpen's path, claude's and the sandbox's state directory.
// That PATH also holds the host's /usr/bin and /bin, and so any nix, gh or docker installed there: a test of
// a program that is missing sets a PATH of its own, as TestReviewPreflight does.
func (f *fixture) sandboxed(t *testing.T) (playpen, claude, dir string) {
	t.Helper()
	write(t, filepath.Join(f.jjRepo, "flake.nix"), "{ outputs = _: {}; }\n")
	write(t, filepath.Join(f.jjRepo, "flake.lock"), "{}\n")
	f.run(t, f.jjBin, "-R", f.jjRepo, "commit", "-m", "flake")
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "main", "-r", "@-")
	f.bare = f.withOrigin(t, f.jjRepo, "o/r")
	jjCfg := filepath.Join(t.TempDir(), "jj.toml")
	write(t, jjCfg, "[user]\nname = \"Dev\"\nemail = \"dev@example.com\"\n[revset-aliases]\n\"trunk()\" = \"main\"\n"+exectest.JJGit(t))
	bin := t.TempDir()
	playpen, claude, nix := filepath.Join(bin, "playpen"), filepath.Join(bin, "claude"), filepath.Join(bin, "nix")
	// The devshell's PATH holds the VCS tools a run is refused without.
	f.shellBin = t.TempDir()
	for path, body := range map[string]string{
		filepath.Join(f.shellBin, "jj"):  "exit 0\n",
		filepath.Join(f.shellBin, "git"): "exit 0\n",
		playpen:                          "exit 0\n",
		nix: `case "$1" in
build) case "$*" in *--print-out-paths*) echo /nix/store/aaa-shell-env ;; esac ;;
path-info) last=; for a in "$@"; do last=$a; done; echo "${last:-/nix/store/aaa-shell-env}" ;;
print-dev-env) echo '{"variables":{"PATH":{"value":"` + f.shellBin + `"}}}' ;;
esac
`,
	} {
		if err := exectest.WriteScript(path, body); err != nil {
			t.Fatal(err)
		}
	}
	// The preflight refuses a script as the harness's program.
	binary(t, claude)
	binary(t, filepath.Join(bin, "mint"))
	f.d.Config.Playpen.Command = playpen
	env := append(slices.Clone(f.toolchain), "JJ_CONFIG="+jjCfg, "PATH="+bin+":"+exectest.Path())
	dir = t.TempDir()
	f.box = &box{d: &f.d, host: f.host(env), at: sandbox.Paths{Exe: playpen, Nix: nix, Dir: dir, Agents: t.TempDir(), System: "x86_64-linux"}}
	f.d.Environment = f.box
	f.d.Config.Harness = map[string]config.Harness{"glm": {Kind: "claude", Sandbox: config.SandboxPlaypen, Args: []string{"--model", "opus"}}}
	f.d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint", "model"}, GitHubMinter: []string{"mint", "gh"}}}
	return playpen, claude, dir
}

// binary writes a stand-in for a compiled program at path: an executable that is no script.
func binary(t *testing.T, path string) {
	t.Helper()
	if err := exectest.WriteExecutable(path, []byte("\x7fELF")); err != nil {
		t.Fatal(err)
	}
}

// A dispatch by hand on a harness whose preflight fails is refused before any checkout exists,
// and nothing starts; a preflight that only warns holds nothing back.
func TestFreshSandboxPreflight(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	env.Lack("glm", []string{"harness glm: no such tool"}, nil)
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "harness glm: no such tool") {
		t.Fatalf("err %v, want the preflight's line", err)
	}
	if !missing(filepath.Join(f.root, "o", "r", "issue-11")) {
		t.Error("a checkout exists")
	}
	if len(env.Prepared()) != 0 || strings.Contains(f.rex.Writes(), "paste") || f.records(t) != f.initial {
		t.Errorf("started:\n%s", f.rex.Writes())
	}
	env.Lack("glm", nil, []string{"harness glm: an old tool"})
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Errorf("refused on a warning: %v", err)
	}
}

// A sandboxed harness's fresh agent is typed as playpen's run of the harness's program, by its
// absolute path, with the generated policy and the project's profile.
// It is the same line whether the harness's sandbox key says so or the project's environment does.
func TestFreshSandboxed(t *testing.T) {
	t.Parallel()
	for name, by := range playpenBy {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFreshSandboxed(t, by)
		})
	}
}

// playpenBy is the ways o/r's runs come to be in playpen.
var playpenBy = map[string]func(*fixture){
	"by the sandbox key": func(*fixture) {},
	"by the project's environment": func(f *fixture) {
		f.names(config.Environment{Kind: config.KindPlaypen})
	},
	"by an environment with a playpen of its own": func(f *fixture) {
		f.names(config.Environment{Kind: config.KindPlaypen, Command: f.d.Config.Playpen.Command})
		f.d.Config.Playpen.Command = "/no/playpen"
	},
}

// names has o/r's owner name an environment, box, as env, and drops the harness's sandbox key.
func (f *fixture) names(env config.Environment) {
	h := f.d.Config.Harness["glm"]
	h.Sandbox = ""
	f.d.Config.Harness["glm"] = h
	f.d.Config.Environment = map[string]config.Environment{"box": env}
	f.d.Config.Projects.Wildcards = map[string]config.Project{"o": {Environment: config.EnvironmentNames{"box"}}}
}

func testFreshSandboxed(t *testing.T, by func(*fixture)) {
	f := newFixture(t)
	playpen, claude, dir := f.sandboxed(t)
	by(f)
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(dir, "runs", "o", "r", "issue-11", "policy.yaml")
	want := "paste w1/p9 " + playpen + " run --policy " + policy + " --profile qm-o-r --agent claude -- " + claude + " --model opus --session-id " + f.rec(t, "r-11").Session + "\n"
	if !strings.Contains(f.rex.Writes(), want) {
		t.Errorf("rex writes:\n%s\nwant the line:\n%s", f.rex.Writes(), want)
	}
	// The prompt ends with the report closing line, which names no worklog tool.
	closing := send.ClosingSandboxed()
	if w := f.rex.Writes(); !strings.Contains(w, closing) || strings.Contains(w, send.ClosingLead) || strings.Contains(closing, "worklog") ||
		!strings.Contains(closing, send.NoPush+"Once your report is written, your work is published from outside. Then write your report") {
		t.Errorf("rex writes:\n%s\nwant the sandboxed closing line %q, not the worklog's", w, closing)
	}
	b, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	for _, w := range []string{"path: " + ws + "\n        mode: readwrite", "path: /nix/store/aaa-shell-env\n", "PATH: " + f.shellBin + ":/usr/bin"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("policy lacks %q:\n%s", w, b)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "runs", "o", "r", "issue-11", "jj.toml")); err != nil || !strings.Contains(string(b), `name = "Dev"`) || !strings.Contains(string(b), `behavior = "drop"`) {
		t.Errorf("jj config %s, %v", b, err)
	}
	if r := f.rec(t, "r-11"); r.State != note.InProgress {
		t.Errorf("record %+v", r)
	}
}

// A sandboxed worker's prompt, up to its closing line, says to publish nothing and names the
// bookmark its report gives the publisher; a batch's holds the skill's line and no more.
func TestFreshSandboxedPublishesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ item, bookmark string }{
		{"r-11", "issue-11"},
		{"acme-eng-412", "eng-412"},
		{"beadwork-bw-a1b2", "bw-a1b2"},
		{"batch", ""}, // one bookmark per ticket, which the skill names
	} {
		t.Run(c.item, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.inEnvironment(t)
			bw := trackertest.New(t)
			bw.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, Title: "T", Labels: []string{tracker.Label}})
			f.d.Beadwork = bw
			if _, err := f.d.DispatchItem(context.Background(), date, c.item, Fresh, ""); err != nil {
				t.Fatal(err)
			}
			prompt, _, ok := strings.Cut(f.rex.Writes(), send.ClosingSandboxed())
			_, prompt, pasted := strings.Cut(prompt, "paste w1/p9 /") // the launch line
			_, prompt, prompted := strings.Cut(prompt, "w1/p9 ")
			if !ok || !pasted || !prompted {
				t.Fatalf("no sandboxed prompt in:\n%s", f.rex.Writes())
			}
			for _, not := range []string{"push", "open a pull request", "IN_REVIEW", "publish it"} {
				if strings.Contains(prompt, not) {
					t.Errorf("the prompt says %q:\n%s", not, prompt)
				}
			}
			if c.bookmark != "" && !strings.Contains(prompt, "create the bookmark `"+c.bookmark+"` on its commit") {
				t.Errorf("the prompt does not name the bookmark %q:\n%s", c.bookmark, prompt)
			}
			if c.item == "beadwork-bw-a1b2" && !strings.Contains(prompt, "Never quote the task") {
				t.Errorf("a private task's prompt may quote it:\n%s", prompt)
			}
		})
	}
}

// A launch playpen refuses fails the dispatch with playpen's line, read from the pane while the
// start still waits, and the record stays TODO.
func TestFreshSandboxRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	playpen, _, _ := f.sandboxed(t)
	line := "playpen: refusal.cwd.ungranted: cwd /x is outside every granted root — run 01J9"
	f.rex.Edit(func(s *rextest.State) { s.Exits = map[string]string{playpen: line + "\n"} })
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "playpen refused the run: "+line) || strings.Contains(err.Error(), "did not start") {
		t.Fatalf("err %v, want playpen's line", err)
	}
	// The wait ended within two looks at the new pane, not at its patience.
	looks := 0
	for _, c := range f.rex.Calls() {
		if c == "process w1/p9" {
			looks++
		}
	}
	if looks < 1 || looks > 2 {
		t.Errorf("%d looks at the pane, want one or two", looks)
	}
	if f.records(t) != f.initial {
		t.Errorf("the records changed:\n%s", f.records(t))
	}
}

// A resumed launch playpen refuses is not retried with a new session: its tab stays.
func TestFreshSandboxedResumeRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	line := "playpen: refusal.cwd.ungranted: cwd /x is outside every granted root — run 01J9"
	f.rex.Edit(func(s *rextest.State) { s.Exits = map[string]string{"--resume": line + "\n"} })
	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: more" })
	f.rex.ClearCalls()
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "playpen refused the run: "+line) {
		t.Fatalf("err %v, want playpen's line", err)
	}
	if writes := f.rex.Writes(); strings.Contains(writes, "--session-id") {
		t.Errorf("a new session was started:\n%s", writes)
	}
}

// A project with no flake at trunk is a sandboxed dispatch's failure that says so, before any
// agent starts.
func TestFreshSandboxNoFlake(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "set", "main", "-r", "root()", "--allow-backwards")
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "no flake.nix at trunk") {
		t.Fatalf("err %v, want no flake", err)
	}
	if strings.Contains(f.rex.Writes(), "paste") || f.records(t) != f.initial {
		t.Errorf("started:\n%s", f.rex.Writes())
	}
}

// A devshell with no jj is a jj project's dispatch refused: nothing starts and the record stays.
func TestFreshSandboxNoVCS(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	if err := os.Remove(filepath.Join(f.shellBin, "jj")); err != nil {
		t.Fatal(err)
	}
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "no jj in the run's devshells") {
		t.Fatalf("err %v, want no jj", err)
	}
	if strings.Contains(f.rex.Writes(), "paste") || f.records(t) != f.initial {
		t.Errorf("started:\n%s", f.rex.Writes())
	}
}

// withOrigin gives project, whose main bookmark is its trunk, an origin: a bare repository it
// pushes main to. The origin is named by the SSH URL of repo, as a developer's checkout has, and
// git's insteadOf sends the HTTPS URL a sandboxed run clones from to the bare repository, so the
// tests stay offline. It returns the bare repository's path.
func (f *fixture) withOrigin(t *testing.T, project, repo string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	f.run(t, f.gitBin, "init", "--bare", "-b", "main", bare)
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	write(t, cfg, exectest.GitConfig()+"[url \""+bare+"\"]\n\tinsteadOf = https://github.com/"+repo+".git\n")
	f.toolchain = slices.DeleteFunc(f.toolchain, func(e string) bool { return strings.HasPrefix(e, "GIT_CONFIG_GLOBAL=") })
	f.toolchain = append(f.toolchain, "GIT_CONFIG_GLOBAL="+cfg)
	f.d.Host = f.host(f.toolchain)
	ssh := "git@github.com:" + repo + ".git"
	if _, err := os.Stat(filepath.Join(project, ".jj")); err == nil {
		f.run(t, f.jjBin, "-R", project, "git", "remote", "add", "origin", bare)
		f.run(t, f.jjBin, "-R", project, "git", "push", "--remote", "origin", "-b", "main")
		f.run(t, f.jjBin, "-R", project, "git", "remote", "set-url", "origin", ssh)
	} else {
		f.run(t, f.gitBin, "-C", project, "remote", "add", "origin", bare)
		f.run(t, f.gitBin, "-C", project, "push", "origin", "HEAD:refs/heads/main")
		f.run(t, f.gitBin, "-C", project, "remote", "set-url", "origin", ssh)
	}
	return bare
}

// A reviewer (the review stage) starts through playpen under the review profile, in its own
// directory holding the diff and design documents, with the run's checkout read-only and no
// GitHub route; what an earlier review left is gone, and no record changes.
// It is the same line and directory however the project's runs come to be in playpen.
func TestReviewSandboxed(t *testing.T) {
	t.Parallel()
	for name, by := range playpenBy {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testReviewSandboxed(t, by)
		})
	}
}

func testReviewSandboxed(t *testing.T, by func(*fixture)) {
	f := newFixture(t)
	playpen, claude, dir := f.sandboxed(t)
	by(f)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	review := sandbox.ReviewDir(dir, "o/r", "issue-11")
	write(t, filepath.Join(review, publish.RecommendationsFile), `{"items":[]}`)
	write(t, filepath.Join(review, DocsDir, "OLD.md"), "old\n")
	records := f.records(t)

	pane, err := f.d.Review(context.Background(), ReviewRun{Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it.", Diff: []byte("the diff\n"),
		Docs: []Doc{{Path: "docs/adr/0001-x.md", Data: []byte("decided\n")}}, Answered: []byte("answers\n")})
	if err != nil {
		t.Fatal(err)
	}
	if pane == "" {
		t.Error("no pane")
	}
	policy := filepath.Join(dir, "runs", "o", "r", "issue-11", "review", "policy.yaml")
	// The worker's tab closes first; the reviewer starts in its own directory.
	want := "close w1/t9\nwindow new w1 r-11 " + review + "\nlabel " + pane + " r-11\npaste " + pane + " " + playpen + " run --policy " + policy +
		" --profile qm-o-r-review --agent claude -- " + claude + " --model opus\n"
	closing := ClosingReviewer(true) // it is given answers: the final review
	if w := f.rex.Writes(); !strings.Contains(w, want) || !strings.Contains(w, "Judge it.\n\n"+closing) || !strings.Contains(closing, send.NoPush) {
		t.Errorf("rex writes:\n%s\nwant the line:\n%s", w, want)
	}
	b, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"path: " + res.Workspace + "\n        mode: read\n", "path: " + review + "\n        mode: readwrite\n"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("policy lacks %q:\n%s", w, b)
		}
	}
	for _, no := range []string{"api.github.com", "GH_TOKEN", "github:", "path: " + res.Workspace + "\n        mode: readwrite"} {
		if strings.Contains(string(b), no) {
			t.Errorf("policy holds %q:\n%s", no, b)
		}
	}
	if got, err := os.ReadFile(filepath.Join(review, DiffFile)); err != nil || string(got) != "the diff\n" {
		t.Errorf("diff %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(review, AnsweredFile)); err != nil || string(got) != "answers\n" {
		t.Errorf("answers %q, %v", got, err)
	}
	for _, old := range []string{publish.RecommendationsFile, filepath.Join(DocsDir, "OLD.md")} {
		if _, err := os.Stat(filepath.Join(review, old)); err == nil {
			t.Errorf("the earlier %s is left", old)
		}
	}
	if got, err := os.ReadFile(filepath.Join(review, DocsDir, "docs", "adr", "0001-x.md")); err != nil || string(got) != "decided\n" {
		t.Errorf("design document %q, %v", got, err)
	}
	if f.records(t) != records {
		t.Errorf("the records changed:\n%s", f.records(t))
	}
}

// What a stage asks of its run's environment: the harness by name with its arguments, the checkout,
// what the agent may only read, and its files; its launch line and directory are the environment's,
// and it is told that the agent started. A launch it refuses fails as its refusal, and one it
// cannot prepare starts nothing.
func TestStagesAskTheirEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	ctx := context.Background()
	res, err := f.d.Dispatch(ctx, date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	first := environment.Checkout{Repo: "o/r", Name: "issue-11", Path: res.Workspace}
	pane, err := f.d.Review(ctx, ReviewRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it.", Diff: []byte("the diff\n"),
		Docs: []Doc{{Path: "docs/adr/0001-x.md", Data: []byte("decided\n")}}, Answered: []byte("answers\n")})
	if err != nil {
		t.Fatal(err)
	}
	line := environmenttest.Program + " glm --model opus"
	want := "window new w1 r-11 " + env.ReviewDir(first) + "\nlabel " + pane + " r-11\npaste " + pane + " " + line + "\n"
	if w := f.rex.Writes(); !strings.Contains(w, "paste "+res.Pane+" "+line+" --session-id ") || !strings.Contains(w, want) {
		t.Errorf("rex writes:\n%s\nwant the review's:\n%s", w, want)
	}
	files := map[string][]byte{publish.ReportDir + "/x.json": []byte("x")}
	rec := f.rec(t, "r-11")
	rec.Pane = pane
	again, err := f.d.Rework(ctx, ReworkRun{Record: rec, Repo: "o/r", Files: files, About: about})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--model", "opus"}
	second := CheckoutAt(again.Workspace)
	runs := []environment.Run{
		{Checkout: first, Harness: "glm", Args: args, Past: environment.PastNone},
		{Checkout: first, Harness: "glm", Args: args, Review: true, Past: environment.PastNone, Files: map[string][]byte{
			DiffFile: []byte("the diff\n"), AnsweredFile: []byte("answers\n"), DocsDir + "/docs/adr/0001-x.md": []byte("decided\n")}},
		{Checkout: second, Harness: "glm", Args: args, Past: environment.PastNone, ReadOnly: []string{first.Path}, Files: files},
	}
	if got := env.Prepared(); !reflect.DeepEqual(got, runs) {
		t.Errorf("prepared %+v\nwant %+v", got, runs)
	}
	if n := env.Starting(); n != 0 {
		t.Errorf("%d launches never said to have started", n)
	}

	stage := StageRun{ID: "r-11", Repo: "o/r", WS: again.Workspace, Pane: again.Pane, Prompt: "Answer."}
	env.Fail(errors.New("no room"))
	before := strings.Count(f.rex.Writes(), "paste ")
	if _, err := f.d.Stage(ctx, stage); err == nil || !strings.Contains(err.Error(), "no room") || strings.Count(f.rex.Writes(), "paste ") != before {
		t.Errorf("err %v, rex writes:\n%s\nwant nothing started", err, f.rex.Writes())
	}
	env.Fail(nil)
	f.rex.Edit(func(s *rextest.State) {
		s.Exits = map[string]string{environmenttest.Program: environmenttest.Refusal("too many") + "\n"}
	})
	if _, err := f.d.Stage(ctx, stage); !errors.Is(err, environment.ErrRefused) || !strings.Contains(err.Error(), "too many") {
		t.Errorf("err %v, want the refusal", err)
	}
	if n := env.Starting(); n != 0 {
		t.Errorf("%d launches never given up", n)
	}
}

// A reviewer is prepared for the checkout as its path names it, whatever the case of the
// record's repo: its recommendations are collected by that path.
func TestReviewIsPreparedWhereItIsCollected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Review(context.Background(), ReviewRun{ID: "r-11", Repo: "O/R", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it."}); err != nil {
		t.Fatal(err)
	}
	runs := env.Prepared()
	if got, want := runs[len(runs)-1].Checkout, CheckoutAt(res.Workspace); got != want {
		t.Errorf("prepared for %+v, collected from %+v", got, want)
	}
}

// Nobody chooses a review, so its tab is labelled and its prompt worded as an unattended
// dispatch's, whoever ran the refresh; the pane keeps the agent's name.
func TestReviewIsUnattended(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	f.d.Config.Dispatch = config.Defaults().Dispatch
	f.d.Config.Dispatch.WorkspaceRoot = f.root
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	pane, err := f.d.Review(context.Background(), ReviewRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "/judge it"})
	if err != nil {
		t.Fatal(err)
	}
	f.rex.Edit(func(s *rextest.State) {
		b := s.Block(pane)
		if tab := s.TabLabel("w1/" + b.Window); tab != "🔍 r-11" || b.Label != "r-11" {
			t.Errorf("tab label %q, pane label %q", tab, b.Label)
		}
	})
	want := "Follow the `judge` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. " +
		"What it is given follows.\n\nit\n\n" + ClosingReviewer(false)
	if w := f.rex.Writes(); !strings.Contains(w, "paste "+pane+" "+want) {
		t.Errorf("rex writes:\n%s\nwant the prompt:\n%s", w, want)
	}
}

// A failing preflight holds a reviewer before anything is closed or made.
func TestReviewPreflight(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	playpen, _, dir := f.sandboxed(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(playpen), "nix")); err != nil {
		t.Fatal(err)
	}
	f.d.Environment.(*box).at.Dir = "" // nowhere for a reviewer
	// The fake programs alone: this host may have a nix in /usr/bin.
	f.box.host.Env = append(slices.Clone(f.box.host.Env), "PATH="+filepath.Dir(playpen))
	before := f.rex.Writes()
	_, err = f.d.Review(context.Background(), ReviewRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it."})
	if err == nil || !strings.Contains(err.Error(), "harness glm: tool nix not found on PATH (1 entries)") ||
		!strings.Contains(err.Error(), "harness glm: no state directory for the sandbox's policy") {
		t.Fatalf("err %v, want the preflight's lines", err)
	}
	if w := f.rex.Writes(); w != before {
		t.Errorf("rex was written to:\n%s", strings.TrimPrefix(w, before))
	}
	if _, err := os.Stat(sandbox.ReviewDir(dir, "o/r", "issue-11")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the reviewer's directory was made: %v", err)
	}
}

// An agent still at work in the run's checkout refuses a review and a rework, as a *Kept, and a
// second checkout that is not this try's stays.
func TestLaterStagesWaitForTheAgentBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	f.rex.Edit(func(s *rextest.State) { s.Block(res.Pane).Status = rex.Working })
	mine := filepath.Join(res.Workspace+"+rework", "mine")
	write(t, mine, "x")
	before := f.rex.Writes()
	_, review := f.d.Review(context.Background(), ReviewRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it."})
	_, rework := f.d.Rework(context.Background(), ReworkRun{Record: f.rec(t, "r-11"), Repo: "o/r", About: about})
	_, stage := f.d.Stage(context.Background(), StageRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Answer."})
	for name, err := range map[string]error{"review": review, "rework": rework, "respond": stage} {
		var kept *Kept
		if !errors.As(err, &kept) || !kept.Running() {
			t.Errorf("%s: err %v, want the running agent", name, err)
		}
	}
	if w := f.rex.Writes(); w != before {
		t.Errorf("rex was written to:\n%s", strings.TrimPrefix(w, before))
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("the second checkout is gone: %v", err)
	}
}

// A later stage's agent is a new one, though the implementer's pane is still open: its tab
// closes first, the files are in the checkout, and the run stays sandboxed, with no record
// written.
// A rework gets a second checkout, a clone, that it may write, the first granted read-only; its
// prompt is the issue's, then what it is told of the first, then its closing. A dispatch again
// of the record works in the second.
func TestRework(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, _, dir := f.sandboxed(t)
	f.d.Config.Projects.Repos["o/r"] = config.Project{Path: f.jjRepo, Stages: &config.Stages{Rework: &config.ReworkStage{}},
		SandboxCheckout: config.CheckoutClone}
	f.d.Config.Dispatch = config.Defaults().Dispatch
	f.d.Config.Dispatch.WorkspaceRoot = f.root
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if w := f.rex.Writes(); !strings.Contains(w, publish.LessonsFormat()) {
		t.Errorf("the worker is not asked for lessons:\n%s", w)
	}
	f.rex.Edit(func(s *rextest.State) {
		for _, sess := range s.Sessions {
			for i := range sess.Blocks {
				sess.Blocks[i].Status = rex.Idle
			}
		}
	})
	rec := f.rec(t, "r-11")
	before := len(f.rex.Writes())
	got, err := f.d.Rework(context.Background(), ReworkRun{Record: rec, Repo: "o/r", Tier: rec.Tier, About: func(string) string { return "About the first." },
		Files: map[string][]byte{publish.LessonsFile: []byte("lessons\n")}})
	if err != nil {
		t.Fatal(err)
	}
	if tab := f.tabLabel(got.Pane); tab != "♻️ r-11" {
		t.Errorf("tab label %q", tab)
	}
	second := res.Workspace + "+rework"
	if got.Workspace != second || got.Pane == res.Pane || !checkout.IsClone(second) {
		t.Fatalf("started %+v", got)
	}
	if b, err := os.ReadFile(filepath.Join(second, publish.LessonsFile)); err != nil || string(b) != "lessons\n" {
		t.Errorf("lessons %q, %v", b, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "runs", "o", "r", "issue-11+rework", "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"path: " + second + "\n        mode: readwrite", "path: " + res.Workspace + "\n        mode: read\n"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("policy lacks %q:\n%s", w, b)
		}
	}
	prompt := f.rex.Writes()[before:]
	for _, w := range []string{"https://github.com/o/r/issues/11", "create the bookmark `issue-11`", "About the first.", ClosingRework()} {
		if !strings.Contains(prompt, w) {
			t.Errorf("the prompt lacks %q:\n%s", w, prompt)
		}
	}
	if !IsFreshAgent("r-11", second) || !IsFreshAgent("r-11", res.Workspace) {
		t.Error("the agents of the two checkouts are named apart")
	}

	// A dispatch again, as after a question, goes on in the second checkout.
	f.rex.Edit(func(s *rextest.State) {
		for _, sess := range s.Sessions {
			for i := range sess.Blocks {
				sess.Blocks[i].Status = rex.Idle
			}
		}
	})
	if _, err := f.d.store().Mutate(context.Background(), date, "test", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("r-11")
		if err != nil {
			return "", err
		}
		r.SpareWS, r.WS, r.Pane = r.WS, second, got.Pane
		if err := r.Move(note.Waiting, "question: which?", date); err != nil {
			return "", err
		}
		return "moved", tx.Update(r)
	}); err != nil {
		t.Fatal(err)
	}
	again, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); again.Workspace != second || r.WS != second || r.SpareWS != res.Workspace {
		t.Errorf("dispatched in %s, record %+v", again.Workspace, r)
	}
}

// The worker is asked for lessons when its run will be reworked, by the rule the rework itself goes
// by: its issue's labels as they are now, not the record's, and what the claim leaves on the record.
func TestLessonsAreAskedOfARunToBeReworked(t *testing.T) {
	t.Parallel()
	optOut := []string{"No-Stages"}
	for _, tc := range []struct {
		name         string
		issue        []string // its labels now; nil with gone
		gone         bool     // the issue cannot be read
		set          func(*record.Record)
		stages, want bool
	}{
		{name: "a first run", stages: true, want: true},
		{name: "no rework stage"},
		{name: "opted out since the record was written", issue: optOut, stages: true},
		{name: "opted in since", set: func(r *record.Record) { r.Labels = optOut }, stages: true, want: true},
		{name: "an issue that cannot be read", gone: true, stages: true, want: true},
		{name: "published before", set: func(r *record.Record) { r.Branches = []string{"issue-11"} }, stages: true},
		{name: "reworked before", stages: true, set: func(r *record.Record) {
			r.State, r.Summary, r.Rework = note.Waiting, "stuck: x", &publish.Rework{Outcome: publish.ReworkKept}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.sandboxed(t)
			project := config.Project{Path: f.jjRepo, SandboxCheckout: config.CheckoutClone}
			if tc.stages {
				project.Stages = &config.Stages{Rework: &config.ReworkStage{}}
			}
			f.d.Config.Projects.Repos["o/r"] = project
			f.d.Config.Stages.OptOutLabel = config.DefaultOptOutLabel
			trk := trackertest.New(t)
			if !tc.gone {
				trk.Add(tracker.Issue{Ref: ref(t, "o/r#11"), Labels: tc.issue})
			}
			f.d.Tracker = trk
			if tc.set != nil {
				if _, err := f.d.store().Mutate(context.Background(), date, "test", func(tx *record.Tx) (string, error) {
					r, err := tx.Get("r-11")
					if err != nil {
						return "", err
					}
					tc.set(r)
					return "set", tx.Update(r)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(f.rex.Writes(), publish.LessonsFormat()); got != tc.want {
				t.Errorf("asked for lessons: %v, want %v", got, tc.want)
			}
		})
	}
}

// hookedTracker calls before ahead of each issue it reads.
type hookedTracker struct {
	tracker.Tracker
	before func()
}

func (h hookedTracker) Issue(ctx context.Context, ref tracker.Ref) (tracker.Issue, error) {
	h.before()
	return h.Tracker.Issue(ctx, ref)
}

// The opt-out is read before the launch: a claimed record whose agent is not prompted yet, while the
// network answers, is one refresh takes for a stalled worker.
func TestOptOutIsReadBeforeTheClaim(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.d.Config.Projects.Repos["o/r"] = config.Project{Path: f.jjRepo, SandboxCheckout: config.CheckoutClone,
		Stages: &config.Stages{Rework: &config.ReworkStage{}}}
	f.d.Config.Stages.OptOutLabel = config.DefaultOptOutLabel
	trk := trackertest.New(t)
	trk.Add(tracker.Issue{Ref: ref(t, "o/r#11")})
	reads := 0
	f.d.Tracker = hookedTracker{Tracker: trk, before: func() {
		reads++
		if r := f.rec(t, "r-11"); r.State == note.InProgress || r.Pane != "" {
			t.Errorf("read with the record claimed: %s, pane %q", r.State, r.Pane)
		}
	}}
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Errorf("the issue was read %d times, want 1", reads)
	}
}

// A rework that fails once its checkout is made leaves neither that nor an agent behind.
func TestReworkFailureLeavesNoCheckout(t *testing.T) {
	t.Parallel()
	line := "playpen: refusal.cwd.ungranted: cwd /x is outside every granted root — run 01J9"
	for _, tc := range []struct {
		name string
		fail func(s *rextest.State, playpen string)
		want string // in the error
	}{
		{"refused start", func(s *rextest.State, playpen string) { s.Exits = map[string]string{playpen: line + "\n"} }, line},
		{"prompt not taken", func(s *rextest.State, _ string) { s.Fail = map[string]string{"prompt": ""} }, "prompt failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			playpen, _, _ := f.sandboxed(t)
			res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatal(err)
			}
			second := res.Workspace + "+rework"
			f.rex.Edit(func(s *rextest.State) {
				s.Block(res.Pane).Status = rex.Idle
				tc.fail(s, playpen)
			})
			before := len(f.rex.Writes())
			_, err = f.d.Rework(context.Background(), ReworkRun{Record: f.rec(t, "r-11"), Repo: "o/r", About: about})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			// The tab opens in the second checkout, so it was made.
			_, after, opened := strings.Cut(f.rex.Writes()[before:], "window new w1 r-11 "+second+"\n")
			if !opened {
				t.Fatalf("no tab opened in the second checkout:\n%s", f.rex.Writes()[before:])
			}
			if !strings.Contains(after, "close w1/") {
				t.Errorf("the second agent's tab stays:\n%s", after)
			}
			if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the checkout stays: %v", err)
			}
			if _, err := os.Stat(res.Workspace); err != nil {
				t.Errorf("the first is gone: %v", err)
			}
		})
	}
}

// A git project's rework starts on the branch its prompt names, as the first did, not on one
// named after its checkout.
func TestReworkOfAGitProjectKeepsTheBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	write(t, filepath.Join(f.gitRepo, "flake.nix"), "{ outputs = _: {}; }\n")
	write(t, filepath.Join(f.gitRepo, "flake.lock"), "{}\n")
	f.run(t, f.gitBin, "-C", f.gitRepo, "add", ".")
	f.run(t, f.gitBin, "-C", f.gitRepo, "commit", "-m", "flake")
	f.withOrigin(t, f.gitRepo, "o/g")
	head := strings.TrimSpace(f.run(t, f.gitBin, "-C", f.gitRepo, "branch", "--show-current"))
	f.run(t, f.gitBin, "-C", f.gitRepo, "update-ref", "refs/remotes/origin/"+head, "HEAD")
	f.run(t, f.gitBin, "-C", f.gitRepo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+head)
	rec, err := record.Parse("g-5", []byte("---\nstate: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/g\nref: o/g#5\nws: "+t.TempDir()+"\n---\n"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.d.Rework(context.Background(), ReworkRun{Record: rec, Repo: "o/g", About: about})
	if err != nil {
		t.Fatal(err)
	}
	if b := strings.TrimSpace(f.run(t, f.gitBin, "-C", got.Workspace, "branch", "--show-current")); b != "issue-5" {
		t.Errorf("on branch %q", b)
	}
}

func TestStageStartsANewAgent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	playpen, claude, dir := f.sandboxed(t)
	f.d.Config.Dispatch = config.Defaults().Dispatch
	f.d.Config.Dispatch.WorkspaceRoot = f.root
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	records := f.records(t)
	// The implementer left its recommendations file as a link out of the checkout.
	outside := filepath.Join(t.TempDir(), "victim")
	write(t, outside, "kept")
	at := filepath.Join(res.Workspace, publish.AskedFile)
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, at); err != nil {
		t.Fatal(err)
	}
	// And a directory where a second file goes.
	second := publish.ReportDir + "/second"
	write(t, filepath.Join(res.Workspace, second, "in-the-way"), "x")

	got, err := f.d.Stage(context.Background(), StageRun{ID: "r-11", Repo: "o/r", WS: res.Workspace,
		Prompt: "Answer them.", Files: map[string][]byte{publish.AskedFile: []byte("asked\n"), second: []byte("2\n")}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Pane == "" || got.Pane == res.Pane || got.Harness == "" || got.Model == "" || got.Session == "" {
		t.Errorf("started %+v, implementer in %s", got, res.Pane)
	}
	if tab := f.tabLabel(got.Pane); tab != "💬 r-11" {
		t.Errorf("tab label %q", tab)
	}
	policy := filepath.Join(dir, "runs", "o", "r", "issue-11", "policy.yaml")
	start := "paste " + got.Pane + " " + playpen + " run --policy " + policy + " --profile qm-o-r --agent claude -- " + claude
	if w := f.rex.Writes(); !strings.Contains(w, "close w1/t9\n") || !strings.Contains(w, start) || !strings.Contains(w, "Answer them.") {
		t.Errorf("rex writes:\n%s\nwant the start:\n%s", w, start)
	}
	if b, err := os.ReadFile(at); err != nil || string(b) != "asked\n" {
		t.Errorf("file %q, %v", b, err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "kept" {
		t.Errorf("written through the link: %q, %v", b, err)
	}
	if f.records(t) != records {
		t.Errorf("the records changed:\n%s", f.records(t))
	}
}

// A reviewer never runs unsandboxed: with no sandboxed channel for its tier, nothing starts.
func TestReviewNeedsASandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.d.Environment = environment.Set{Default: environmenttest.New(t)}
	_, err := f.d.Review(context.Background(), ReviewRun{Repo: "o/r", WS: filepath.Join(f.root, "o", "r", "issue-11"), Prompt: "Judge it."})
	if err == nil || !strings.Contains(err.Error(), "sandboxed") {
		t.Fatalf("err %v", err)
	}
	if f.started() {
		t.Errorf("started:\n%s", f.rex.Writes())
	}
}

// sandboxedAgy makes the fixture's sandboxed harness an antigravity one, with the host's
// trust_file host and its program on the sandbox's PATH, and leaves the login the removed `worklog sandbox login` kept for its account.
// It returns that login's profile directory.
func (f *fixture) sandboxedAgy(t *testing.T, host string) (old string) {
	t.Helper()
	h := f.d.Config.Harness["glm"]
	h.Kind, h.TrustFile, h.Account = "antigravity", host, "pro"
	f.d.Config.Harness["glm"] = h
	f.d.Config.Account = map[string]config.Account{"pro": f.d.Config.Account["claude"]}
	binary(t, filepath.Join(filepath.Dir(f.box.at.Exe), "antigravity"))
	old = filepath.Join(f.box.at.Agents, "qm-login-pro")
	write(t, filepath.Join(old, "agy", ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"), "SECRET-TOKEN")
	return old
}

// A sandboxed antigravity harness starts playpen's run of its generated wrapper under agy's
// profile; the account's old kept login is gone, and the host's trust_file is never edited: a
// sandboxed agy trusts its checkout in its profile's own file.
func TestFreshSandboxedAgy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	playpen, _, dir := f.sandboxed(t)
	host := filepath.Join(t.TempDir(), "settings.json")
	old := f.sandboxedAgy(t, host)
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(dir, "runs", "o", "r", "issue-11")
	want := "paste w1/p9 " + playpen + " run --policy " + filepath.Join(run, "policy.yaml") + " --profile qm-o-r-agy --agent agy -- " +
		filepath.Join(run, "bin", "agy-phantom") + " --model opus\n"
	if !strings.Contains(f.rex.Writes(), want) {
		t.Errorf("rex writes:\n%s\nwant the line:\n%s", f.rex.Writes(), want)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old kept login is left: %v", err)
	}
	if _, err := os.Stat(host); !os.IsNotExist(err) {
		t.Errorf("the host's trust_file was written: %v", err)
	}
	if r := f.rec(t, "r-11"); r.State != note.InProgress {
		t.Errorf("record %+v", r)
	}
}

// A sandboxed agy launch waits for its profile's launch lock, so two never overlap between the
// launch and the first status, and lets it go once the agent has started, or failed to.
func TestFreshSandboxedAgyWaitsForTheProfile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	playpen, _, _ := f.sandboxed(t)
	f.sandboxedAgy(t, "")
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"start": "did not start"} })
	ctx := context.Background()
	// Another run of the project, whose agent has not reported yet.
	other := environment.Run{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-12", Path: t.TempDir()}, Harness: "glm"}
	env, err := f.box.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/r"}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := env.Prepare(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		_, err := f.d.Dispatch(ctx, date, ref(t, "o/r#11"), Fresh, "")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the dispatch ran while another launch held the profile: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if strings.Contains(f.rex.Writes(), playpen) {
		t.Errorf("launched while another launch held the profile:\n%s", f.rex.Writes())
	}
	before.Started()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("err %v, want the failed start", err)
	}
	// Bounds a wait for a lock that was kept; long, as it covers all of Prepare on a busy machine.
	short, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	again, err := env.Prepare(short, other)
	if err != nil {
		t.Fatalf("the failed dispatch kept the profile's lock: %v", err)
	}
	again.Started()
}

// A sandboxed launch — a claude worker, an agy worker or a reviewer — passes the harness's args,
// then its sandbox_args, then the channel's args; claude seeding reads the same full args, so a
// bypass flag in sandbox_args only writes skipDangerousModePermissionPrompt.
func TestSandboxArgs(t *testing.T) {
	t.Parallel()

	t.Run("claude worker and reviewer", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		playpen, claude, dir := f.sandboxed(t)
		h := f.d.Config.Harness["glm"]
		h.Args = []string{"--verbose"}
		h.SandboxArgs = []string{"--dangerously-skip-permissions"}
		f.d.Config.Harness["glm"] = h
		f.d.Config.Models[0].Channels[0].Args = []string{"--model", "opus"}

		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		policy := filepath.Join(dir, "runs", "o", "r", "issue-11", "policy.yaml")
		want := "paste w1/p9 " + playpen + " run --policy " + policy + " --profile qm-o-r --agent claude -- " +
			claude + " --verbose --dangerously-skip-permissions --model opus --session-id " + f.rec(t, "r-11").Session + "\n"
		if !strings.Contains(f.rex.Writes(), want) {
			t.Errorf("worker rex writes:\n%s\nwant the line:\n%s", f.rex.Writes(), want)
		}
		assertBypassSeeded(t, filepath.Join(f.box.at.Agents, "qm-o-r", "claude", "settings.json"))

		pane, err := f.d.Review(context.Background(), ReviewRun{Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it.", Diff: []byte("diff\n")})
		if err != nil {
			t.Fatal(err)
		}
		reviewPolicy := filepath.Join(dir, "runs", "o", "r", "issue-11", "review", "policy.yaml")
		wantReview := "paste " + pane + " " + playpen + " run --policy " + reviewPolicy + " --profile qm-o-r-review --agent claude -- " +
			claude + " --verbose --dangerously-skip-permissions --model opus\n"
		if !strings.Contains(f.rex.Writes(), wantReview) {
			t.Errorf("reviewer rex writes:\n%s\nwant the line:\n%s", f.rex.Writes(), wantReview)
		}
		assertBypassSeeded(t, filepath.Join(f.box.at.Agents, "qm-o-r-review", "claude", "settings.json"))
	})

	t.Run("agy worker", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		playpen, _, dir := f.sandboxed(t)
		f.sandboxedAgy(t, "")
		h := f.d.Config.Harness["glm"]
		h.Args = []string{"--verbose"}
		h.SandboxArgs = []string{"--boxed"}
		f.d.Config.Harness["glm"] = h
		f.d.Config.Models[0].Channels[0].Args = []string{"--model", "gemini"}

		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		run := filepath.Join(dir, "runs", "o", "r", "issue-11")
		line := playpen + " run --policy " + filepath.Join(run, "policy.yaml") + " --profile qm-o-r-agy --agent agy -- " +
			filepath.Join(run, "bin", "agy-phantom") + " --verbose --boxed --model gemini"
		if want := "paste w1/p9 " + line + "\n"; !strings.Contains(f.rex.Writes(), want) {
			t.Errorf("agy rex writes:\n%s\nwant the line:\n%s", f.rex.Writes(), want)
		}

		// The reviewer starts outside the checkout, so --continue there never finds its conversation.
		f.rex.ClearCalls()
		if _, err := f.d.Review(context.Background(), ReviewRun{Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it.", Diff: []byte("diff\n")}); err != nil {
			t.Fatal(err)
		}
		review := sandbox.ReviewDir(dir, "o/r", "issue-11")
		if w := f.rex.Writes(); !strings.Contains(w, "window new w1 r-11 "+review+"\n") || send.Within(res.Workspace, review) {
			t.Errorf("the reviewer's directory %s, checkout %s, rex writes:\n%s", review, res.Workspace, w)
		}

		if w := f.again(t, ""); !strings.Contains(w, line+" --continue\n") {
			t.Errorf("agy resume rex writes:\n%s\nwant the line:\n%s --continue", w, line)
		}
	})
}

// sandbox_command is the program of a sandboxed launch alone: command stays what every
// unsandboxed one runs, and serves both when sandbox_command is absent.
func TestSandboxCommand(t *testing.T) {
	t.Parallel()

	for _, both := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox_command set %v", both), func(t *testing.T) {
			t.Parallel()
			for _, mode := range []string{Fresh, Session} {
				f := newFixture(t)
				playpen, claude, _ := f.sandboxed(t)
				h := f.d.Config.Harness["glm"]
				h.Command = claude
				if both {
					h.Command, h.SandboxCommand = "claude-wrapped", claude
				}
				f.d.Config.Harness["glm"] = h

				res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), mode, "")
				if err != nil {
					t.Fatal(err)
				}
				want := "paste w1/p9 " + h.Command + " --model "
				if mode == Fresh {
					want = " --agent claude -- " + claude + " --model opus --session-id "
				}
				if w := f.rex.Writes(); !strings.Contains(w, want) {
					t.Errorf("%v rex writes:\n%s\nwant: %s", mode, w, want)
				}
				if mode != Fresh {
					continue
				}
				pane, err := f.d.Review(context.Background(), ReviewRun{Repo: "o/r", WS: res.Workspace, Pane: res.Pane, Prompt: "Judge it.", Diff: []byte("diff\n")})
				if err != nil {
					t.Fatal(err)
				}
				w := f.rex.Writes()
				if !strings.Contains(w, "paste "+pane+" "+playpen+" run ") || !strings.Contains(w, "-review --agent claude -- "+claude+" --model opus\n") {
					t.Errorf("reviewer rex writes:\n%s\nwant it to launch %s", w, claude)
				}
			}
		})
	}
}

func assertBypassSeeded(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["skipDangerousModePermissionPrompt"] != true {
		t.Errorf("%s = %v, want skipDangerousModePermissionPrompt: true", path, got)
	}
}

// Nothing unsandboxed ever receives sandbox_args: not a session dispatch of a sandboxed harness,
// nor a fresh dispatch of an unsandboxed harness in a config that sets sandbox_args elsewhere.
func TestUnsandboxedNeverGetsSandboxArgs(t *testing.T) {
	t.Parallel()

	t.Run("session dispatch on a sandboxed harness", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.d.Config.Harness = map[string]config.Harness{
			"glm": {Kind: "claude", Sandbox: config.SandboxPlaypen, Args: []string{"--verbose"}, SandboxArgs: []string{"--dangerously-skip-permissions"}},
		}
		f.d.Config.Models[0].Channels[0].Args = []string{"--model", "opus"}
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Session, ""); err != nil {
			t.Fatal(err)
		}
		w := f.rex.Writes()
		if !strings.Contains(w, "paste w1/p9 claude --verbose --model opus\n") {
			t.Errorf("session rex writes:\n%s\nwant harness args then channel args only", w)
		}
		if strings.Contains(w, "--dangerously-skip-permissions") {
			t.Errorf("session dispatch carried sandbox_args:\n%s", w)
		}
	})

	t.Run("fresh dispatch on an unsandboxed harness", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.d.Config.Harness["boxed"] = config.Harness{
			Kind: "claude", Sandbox: config.SandboxPlaypen,
			Args: []string{"--verbose"}, SandboxArgs: []string{"--dangerously-skip-permissions"},
		}
		f.d.Config.Models[0].Channels[0].Args = []string{"--effort", "high"}
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		w := f.rex.Writes()
		if !strings.Contains(w, "paste w1/p9 omp --model glm-5 --effort high\n") {
			t.Errorf("unsandboxed fresh rex writes:\n%s\nwant harness args then channel args only", w)
		}
		if strings.Contains(w, "--dangerously-skip-permissions") {
			t.Errorf("unsandboxed fresh dispatch carried sandbox_args:\n%s", w)
		}
	})
}

// A fresh dispatch sends its prompt through Harness.UnattendedPrompt, whether started by bosun or
// by hand: on claude, a leading /<skill> becomes the sentence naming the skill (never starting
// with /), while a prompt starting with no command is sent as written, and antigravity keeps the
// slash command as written.
func TestFreshNamesTheSkill(t *testing.T) {
	t.Parallel()

	pastedPrompt := func(t *testing.T, writes string) string {
		t.Helper()
		// The first paste starts the agent; the second is its prompt.
		_, rest, ok := strings.Cut(writes, "send-key w1/p9 enter\npaste w1/p9 ")
		if !ok {
			t.Fatalf("no prompt paste in rex writes:\n%s", writes)
		}
		got, _, ok := strings.Cut(rest, "\nsend-key w1/p9 enter")
		if !ok {
			t.Fatalf("unterminated prompt paste in rex writes:\n%s", writes)
		}
		return got
	}

	t.Run("github ref on claude, attended and unattended", func(t *testing.T) {
		t.Parallel()
		for _, unattended := range []bool{false, true} {
			f := newFixture(t)
			f.claude()
			f.d.Unattended = unattended
			if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "Keep it small."); err != nil {
				t.Fatal(err)
			}
			got := pastedPrompt(t, f.rex.Writes())
			wantLead := "Follow the `implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\nhttps://github.com/o/r/issues/11\n\n"
			if strings.HasPrefix(got, "/") || !strings.HasPrefix(got, wantLead) {
				t.Errorf("unattended=%v: prompt:\n%s\nwant prefix:\n%s", unattended, got, wantLead)
			}
			if !strings.Contains(got, "\n\nKeep it small.\n\nWhen this is done, update the worklog") {
				t.Errorf("unattended=%v: prompt lacks instruction or closing:\n%s", unattended, got)
			}
		}
	})

	t.Run("batch starting with /mass-implement on claude", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.claude()
		if _, err := f.d.DispatchItem(context.Background(), date, "batch", Fresh, "Skip #2."); err != nil {
			t.Fatal(err)
		}
		got := pastedPrompt(t, f.rex.Writes())
		want := "Follow the `mass-implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\n" +
			"o/r #1 #2\n\nSkip #2.\n\nWhen this is done, update the worklog with the worklog skill: work item batch in " +
			f.path("batch") + ". Record the outcome and refresh Next."
		if got != want {
			t.Errorf("prompt:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("batch starting with a bare /<skill> keeps closing separate", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.claude()
		f.set(t, "batch", func(r *record.Record) {
			if err := r.SetPrompt("r", "/mass-implement"); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := f.d.DispatchItem(context.Background(), date, "batch", Fresh, ""); err != nil {
			t.Fatal(err)
		}
		got := pastedPrompt(t, f.rex.Writes())
		want := "Follow the `mass-implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written.\n\n" +
			"When this is done, update the worklog with the worklog skill: work item batch in " +
			f.path("batch") + ". Record the outcome and refresh Next."
		if got != want {
			t.Errorf("prompt:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("batch starting with no command is sent as written", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.claude()
		f.set(t, "batch", func(r *record.Record) {
			if err := r.SetPrompt("r", "Implement #1 and #2 in order."); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := f.d.DispatchItem(context.Background(), date, "batch", Fresh, ""); err != nil {
			t.Fatal(err)
		}
		got := pastedPrompt(t, f.rex.Writes())
		want := "Implement #1 and #2 in order.\n\nWhen this is done, update the worklog with the worklog skill: work item batch in " +
			f.path("batch") + ". Record the outcome and refresh Next."
		if got != want {
			t.Errorf("prompt:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("antigravity keeps /implement as written", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.antigravity(t, "{}")
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		got := pastedPrompt(t, f.rex.Writes())
		if !strings.HasPrefix(got, "/implement https://github.com/o/r/issues/11\n\n") {
			t.Errorf("antigravity prompt:\n%s", got)
		}
	})
}

// TestUnattendedPrefixesTabLabel checks that dispatch.unattended_label_prefix prefixes the
// spawned tab's label on unattended dispatches (fresh unsandboxed, fresh sandboxed, and
// session), leaves dispatches by hand and configs with no prefix unchanged, and never alters
// the agent's pane label.
func TestUnattendedPrefixesTabLabel(t *testing.T) {
	t.Parallel()
	readLabels := func(f *fixture, pane string) (tabLabel, paneLabel string) {
		f.rex.Edit(func(st *rextest.State) {
			b := st.Block(pane)
			paneLabel = b.Label
			tabLabel = st.TabLabel("w1/" + b.Window)
		})
		return tabLabel, paneLabel
	}

	for _, tc := range []struct {
		name       string
		prefix     string
		unattended bool
		wantTab    string
	}{
		{"fresh default prefix unattended", config.Defaults().Dispatch.UnattendedLabelPrefix, true, "🤖 r-11"},
		{"fresh default prefix by hand", config.Defaults().Dispatch.UnattendedLabelPrefix, false, "r-11"},
		{"fresh empty prefix unattended", "", true, "r-11"},
		{"fresh empty prefix by hand", "", false, "r-11"},
		{"fresh custom prefix unattended", "[bot]", true, "[bot] r-11"},
		{"fresh custom prefix by hand", "[bot]", false, "r-11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.d.Config.Dispatch.UnattendedLabelPrefix = tc.prefix
			f.d.Unattended = tc.unattended
			res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatal(err)
			}
			tabLabel, paneLabel := readLabels(f, res.Pane)
			if tabLabel != tc.wantTab {
				t.Errorf("tab label = %q, want %q", tabLabel, tc.wantTab)
			}
			if paneLabel != "r-11" {
				t.Errorf("pane label = %q, want r-11", paneLabel)
			}
			if got := f.rec(t, "r-11").Unattended; got != tc.unattended {
				t.Errorf("record.Unattended = %v, want %v", got, tc.unattended)
			}
		})
	}

	t.Run("fresh sandboxed unattended", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.sandboxed(t)
		f.d.Config.Dispatch.UnattendedLabelPrefix = config.Defaults().Dispatch.UnattendedLabelPrefix
		f.d.Unattended = true
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		tabLabel, paneLabel := readLabels(f, res.Pane)
		if tabLabel != "🤖 r-11" {
			t.Errorf("sandboxed tab label = %q, want %q", tabLabel, "🤖 r-11")
		}
		if paneLabel != "r-11" {
			t.Errorf("sandboxed pane label = %q, want r-11", paneLabel)
		}
		if got := f.rec(t, "r-11").Unattended; !got {
			t.Errorf("sandboxed record.Unattended = %v, want true", got)
		}
	})

	t.Run("session unattended vs by hand", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			unattended bool
			wantTab    string
		}{
			{"unattended", true, "🤖 r-11 dispatch"},
			{"by hand", false, "r-11 dispatch"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				f.agents() // no idle agents so both modes spawn a tab
				f.d.Config.Dispatch.UnattendedLabelPrefix = config.Defaults().Dispatch.UnattendedLabelPrefix
				f.d.Unattended = tc.unattended
				res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Session, "")
				if err != nil {
					t.Fatal(err)
				}
				tabLabel, paneLabel := readLabels(f, res.Pane)
				if tabLabel != tc.wantTab {
					t.Errorf("session tab label = %q, want %q", tabLabel, tc.wantTab)
				}
				if paneLabel != "r-glm-glm-5" {
					t.Errorf("session pane label = %q, want r-glm-glm-5", paneLabel)
				}
				if got := f.rec(t, "r-11").Unattended; got != tc.unattended {
					t.Errorf("session record.Unattended = %v, want %v", got, tc.unattended)
				}
			})
		}
	})
}

// TestRoleLabelPrefixes verifies that every unattended agent role gets its configured prefix
// (implement — issue and batch, rework, review, respond, triage), setting a role's prefix to ""
// turns off only that role, and unattended_label_prefix = "X" alone changes only implementers.
func TestRoleLabelPrefixes(t *testing.T) {
	t.Parallel()
	loadDispatch := func(t *testing.T, tomlBody, wsRoot string) config.Dispatch {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Options{Home: t.TempDir(), Config: path, NoCheckouts: true})
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		cfg.Dispatch.WorkspaceRoot = wsRoot
		return cfg.Dispatch
	}
	setIdle := func(f *fixture) {
		f.rex.Edit(func(s *rextest.State) {
			for _, sess := range s.Sessions {
				for i := range sess.Blocks {
					sess.Blocks[i].Status = rex.Idle
				}
			}
		})
	}
	tabOf := func(f *fixture, ws, pane string) (tabLabel, paneLabel string) {
		f.rex.Edit(func(s *rextest.State) {
			b := s.Block(pane)
			paneLabel = b.Label
			tabLabel = s.TabLabel(ws + "/" + b.Window)
		})
		return tabLabel, paneLabel
	}

	for _, tc := range []struct {
		name      string
		toml      string
		wantImpl  string
		wantBatch string
		wantRewk  string
		wantRev   string
		wantResp  string
		wantTri   string
	}{
		{
			name:      "defaults for every role",
			toml:      "\n",
			wantImpl:  "🤖 r-11",
			wantBatch: "🤖 r-batch",
			wantRewk:  "♻️ r-11",
			wantRev:   "🔍 r-11",
			wantResp:  "💬 r-11",
			wantTri:   "🏷️ r-13 dispatch",
		},
		{
			name:      "review off leaves other roles intact",
			toml:      "[dispatch.unattended_label_prefixes]\nreview = \"\"\n",
			wantImpl:  "🤖 r-11",
			wantBatch: "🤖 r-batch",
			wantRewk:  "♻️ r-11",
			wantRev:   "r-11",
			wantResp:  "💬 r-11",
			wantTri:   "🏷️ r-13 dispatch",
		},
		{
			name:      "unattended_label_prefix alone sets implement and keeps other defaults",
			toml:      "[dispatch]\nunattended_label_prefix = \"X\"\n",
			wantImpl:  "X r-11",
			wantBatch: "X r-batch",
			wantRewk:  "♻️ r-11",
			wantRev:   "🔍 r-11",
			wantResp:  "💬 r-11",
			wantTri:   "🏷️ r-13 dispatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.sandboxed(t)
			f.d.Config.Dispatch = loadDispatch(t, tc.toml, f.root)
			f.d.Unattended = true

			// implement (fresh issue)
			implRes, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatalf("implement: %v", err)
			}
			if tab, pane := tabOf(f, "w1", implRes.Pane); tab != tc.wantImpl || pane != "r-11" {
				t.Errorf("implement: tab=%q pane=%q, want %q / r-11", tab, pane, tc.wantImpl)
			}

			// implement (fresh batch)
			batchRes, err := f.d.DispatchItem(context.Background(), date, "batch", Fresh, "")
			if err != nil {
				t.Fatalf("batch: %v", err)
			}
			if tab, pane := tabOf(f, "w1", batchRes.Pane); tab != tc.wantBatch || pane != "r-batch" {
				t.Errorf("batch: tab=%q pane=%q, want %q / r-batch", tab, pane, tc.wantBatch)
			}

			// rework (reconcile-started: Unattended=false on Dispatcher must still be unattended)
			setIdle(f)
			stageD := f.d
			stageD.Unattended = false
			rewk, err := stageD.Rework(context.Background(), ReworkRun{Record: f.rec(t, "r-11"), Repo: "o/r", Tier: f.rec(t, "r-11").Tier, About: about})
			if err != nil {
				t.Fatalf("rework: %v", err)
			}
			if tab, pane := tabOf(f, "w1", rewk.Pane); tab != tc.wantRewk || pane != "r-11" {
				t.Errorf("rework: tab=%q pane=%q, want %q / r-11", tab, pane, tc.wantRewk)
			}

			// review
			setIdle(f)
			revPane, err := stageD.Review(context.Background(), ReviewRun{ID: "r-11", Repo: "o/r", WS: rewk.Workspace, Pane: rewk.Pane, Prompt: "Judge."})
			if err != nil {
				t.Fatalf("review: %v", err)
			}
			if tab, pane := tabOf(f, "w1", revPane); tab != tc.wantRev || pane != "r-11" {
				t.Errorf("review: tab=%q pane=%q, want %q / r-11", tab, pane, tc.wantRev)
			}

			// respond
			setIdle(f)
			resp, err := stageD.Stage(context.Background(), StageRun{ID: "r-11", Repo: "o/r", WS: rewk.Workspace, Pane: revPane, Prompt: "Answer."})
			if err != nil {
				t.Fatalf("respond: %v", err)
			}
			if tab, pane := tabOf(f, "w1", resp.Pane); tab != tc.wantResp || pane != "r-11" {
				t.Errorf("respond: tab=%q pane=%q, want %q / r-11", tab, pane, tc.wantResp)
			}

			// triage (session dispatch of KindTriage)
			f.set(t, "r-13", func(r *record.Record) {
				r.Kind = record.KindTriage
				r.Title = "dispatch"
			})
			triRes, err := f.d.DispatchItem(context.Background(), date, "r-13", Session, "")
			if err != nil {
				t.Fatalf("triage: %v", err)
			}
			if tab, pane := tabOf(f, "w2", triRes.Pane); tab != tc.wantTri || pane != "iac-triage-glm-glm-5" {
				t.Errorf("triage: tab=%q pane=%q, want %q / iac-triage-glm-glm-5", tab, pane, tc.wantTri)
			}
		})
	}
}

// A project whose identity has no gh login is not dispatched, and its record is left as it was.
func TestFreshRefusesAnIdentityWithNoLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	host := f.d.Host
	f.d.Host.ForProject = func(repo string) hosttools.Tools {
		h := host
		h.Identity = identity.Identity{Name: "work", GHConfigDir: filepath.Join(t.TempDir(), "gone")}
		return h
	}
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "identity work: its gh_config_dir") {
		t.Errorf("error = %v, want the identity named", err)
	}
	if got := f.records(t); got != f.initial {
		t.Errorf("records changed: %s", got)
	}
}

// identified has o/r's work done under identity work, in the configuration and in the programs it runs with.
func (f *fixture) identified(t *testing.T) {
	t.Helper()
	host, who := f.d.Host, identitytest.LoggedIn(t, "work")
	f.d.Host.ForProject = func(string) hosttools.Tools {
		h := host
		h.Identity = who
		return h
	}
	f.d.Config.Identity = map[string]identity.Identity{"work": who}
	p := f.d.Config.Projects.Repos["o/r"]
	p.Identity = new("work")
	f.d.Config.Projects.Repos["o/r"] = p
}

// refusesUnsandboxed checks that a fresh dispatch of o/r#11 is refused as its agent would be unsandboxed, and
// leaves no tab, checkout or claim.
func (f *fixture) refusesUnsandboxed(t *testing.T) {
	t.Helper()
	before := f.records(t)
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "the work of o/r is identity work's, and an unsandboxed agent") ||
		!strings.Contains(err.Error(), "have its runs sandboxed") || errors.Is(err, ErrBusy) {
		t.Errorf("error = %v, want the project, the identity and the way out", err)
	}
	if f.started() || f.records(t) != before || !missing(filepath.Join(f.root, "o", "r", "issue-11")) {
		t.Errorf("a tab, a claim or a checkout was made: %s", f.rex.Writes())
	}
}

// An unsandboxed agent would work as the default login, so a project with an identity is refused one, before
// anything is made: whatever says it is unsandboxed, and on another machine too.
func TestFreshRefusesAnIdentityUnsandboxed(t *testing.T) {
	t.Parallel()
	for name, unsandboxed := range map[string]func(*testing.T, *fixture){
		"by its harness":     func(*testing.T, *fixture) {},
		"by its environment": func(_ *testing.T, f *fixture) { f.names(config.Environment{Kind: config.KindHost}) },
		"by its isolation":   func(t *testing.T, f *fixture) { f.pooled(t) },
		"by its harness, on a machine with a name": func(t *testing.T, f *fixture) {
			f.pooled(t)
			f.isolated([]string{"ash"})
		},
		"by the one harness its machine declares": func(t *testing.T, f *fixture) {
			f.pooled(t)
			f.isolated([]string{"ash"})
			boxed := f.d.Config.Harness["glm"]
			boxed.Sandbox = config.SandboxPlaypen
			f.d.Config.Harness["boxed"] = boxed
			f.d.Config.Models[0].Channels = append(f.d.Config.Models[0].Channels, config.Channel{Harness: "boxed"})
			f.machine("ash", func(m *config.Machine) { m.Capabilities = append(m.Capabilities, "glm") })
		},
		"elsewhere": func(t *testing.T, f *fixture) {
			f.pooled(t)
			f.isolated([]string{"shirka"}, config.KindHost)
		},
		"as no machine offers a sandbox": func(t *testing.T, f *fixture) {
			f.pooled(t)
			f.isolated([]string{"shirka"}, config.KindPlaypen, config.KindHost)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			unsandboxed(t, f)
			f.identified(t)
			f.refusesUnsandboxed(t)
		})
	}
}

// A sandboxed channel of the tier is taken over an unsandboxed one before it.
func TestFreshIdentityTakesTheSandboxedChannel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	boxed := f.d.Config.Harness["glm"]
	bare := boxed
	bare.Sandbox = ""
	f.d.Config.Harness = map[string]config.Harness{"bare": bare, "boxed": boxed}
	f.d.Config.Models = []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "bare"}, {Harness: "boxed"}}}}
	f.d.Config.TierMinimum = map[string]string{config.DefaultTier: "m"}
	f.identified(t)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Harness != "boxed" || r.Environment != environment.BySandbox {
		t.Errorf("on harness %q in %q", r.Harness, r.Environment)
	}
}

// A project whose identity's own github_minter is not there is refused before its checkout and its claim.
func TestFreshRefusesAnIdentityWithNoMinter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	host, who := f.d.Host, identitytest.LoggedIn(t, "work")
	who.GitHubMinter = []string{"mint-tpyo"}
	f.d.Host.ForProject = func(string) hosttools.Tools {
		h := host
		h.Identity = who
		return h
	}
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "identity work: github_minter mint-tpyo not found on PATH") {
		t.Errorf("error = %v, want the minter named", err)
	}
	if got := f.records(t); got != f.initial || !missing(filepath.Join(f.root, "o", "r", "issue-11")) {
		t.Errorf("records changed, or a checkout was made: %s", got)
	}
}
