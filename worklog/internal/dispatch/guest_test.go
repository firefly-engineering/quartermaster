package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// guests is o/r's environment box, a vm on fake programs whose guests run for real what they are told,
// with its template ready, and the default playpen, a fake, which reviews its runs.
type guests struct {
	*fixture
	tart     *vmtest.Fake
	vm       vm.VM
	reviewer *environmenttest.Fake
	home     string            // the developer's
	before   func(line string) // when not nil, called before each call of the vm's programs, with its last argument
}

const foreignVM = "ash-devbox"

// inGuests is o/r in guests; before, when given, is guests.before from the template's making on.
func (f *fixture) inGuests(t *testing.T, before ...func(line string)) *guests {
	t.Helper()
	write(t, filepath.Join(f.jjRepo, "flake.lock"), "{}\n")
	g := &guests{fixture: f, reviewer: f.inEnvironment(t), tart: vmtest.New(t, foreignVM), home: t.TempDir()}
	if len(before) > 0 {
		g.before = before[0]
	}
	g.tart.Real(t, []string{"PATH=" + os.Getenv("PATH")})
	write(t, filepath.Join(g.home, ".claude", "CLAUDE.md"), "the developer's rules\n")
	write(t, filepath.Join(g.home, ".claude", "skills", "implement", "SKILL.md"), "the skill\n")
	key := filepath.Join(t.TempDir(), "key")
	write(t, key+".pub", "ssh-ed25519 AAAA\n")
	f.names(config.Environment{Kind: config.KindVM, Base: "path:/guests#agent", SSHKey: key, SSHUser: "devbox", MemoryGB: 8})
	f.d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{vmtest.Mint}, GitHubMinter: []string{vmtest.Mint}}}
	var err error
	// Long bounds: with Real the fake runs a guest's real commands while holding its one mutex,
	// so concurrent calls (such as tart list during a sweep) wait behind them on a loaded machine.
	if g.vm, err = vm.New(f.d.Config, "box", vm.Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Host: f.d.Host,
		Dir: t.TempDir(), Home: g.home, Run: g.call, Start: g.tart.Start,
		Bounds: vm.Bounds{List: 5 * time.Minute, Boot: 5 * time.Minute, Mint: 5 * time.Minute, Ask: 5 * time.Minute, Poll: time.Millisecond}}); err != nil {
		t.Fatal(err)
	}
	if err := g.vm.Build(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	f.d.TempDir = t.TempDir()
	f.d.Environment = environment.Set{Default: g.reviewer, ByName: map[string]environment.Environment{"box": g.vm},
		Name: func(repo, claimed string) string { return f.d.Config.Place(repo, claimed).Name }, Reviews: f.d.Config.ReviewEnvironment}
	f.rex.Edit(func(s *rextest.State) {
		s.Execs = map[string]string{vmtest.SSH: "ssh"}
		s.Apps = map[string]string{vmtest.SSH: "claude-code"}
	})
	g.tart.Forget()
	return g
}

// call is vm.Paths.Run.
func (g *guests) call(ctx context.Context, c command.Call) ([]byte, error) {
	if g.before != nil && len(c.Args) > 0 {
		g.before(c.Args[len(c.Args)-1])
	}
	return g.tart.Run(ctx, c)
}

// guest is the one guest there is, whose home is a directory of the test's.
func (g *guests) guest(t *testing.T) vmtest.Machine {
	t.Helper()
	all := g.all()
	if len(all) != 1 {
		t.Fatalf("guests %q, want one", all)
	}
	return g.tart.Machine(all[0])
}

func (g *guests) all() []string {
	return slices.DeleteFunc(g.tart.Machines(), func(m string) bool { return !strings.HasPrefix(m, "qm-vm-run-") })
}

// typed is the words of the last command line typed into a shell.
func (g *guests) typed(t *testing.T) []string {
	t.Helper()
	var line string
	for _, c := range g.rex.Calls() {
		if _, text, ok := strings.Cut(c, " "+vmtest.SSH+" "); ok && strings.HasPrefix(c, "paste ") {
			line = vmtest.SSH + " " + text
		}
	}
	out, err := exec.Command("/bin/sh", "-c", "printf '%s\\0' "+line).Output()
	if err != nil || line == "" {
		t.Fatalf("no launch line was typed: %q, %v", line, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// harness runs what the last tab typed, as its shell does, and returns what the harness printed.
func (g *guests) harness(t *testing.T) (string, error) {
	t.Helper()
	words := g.typed(t)
	out, err := g.tart.Run(t.Context(), command.Call{Path: words[0], Args: words[1:]})
	return string(out), err
}

// noToken checks that no command line and nothing typed holds a token.
func (g *guests) noToken(t *testing.T) {
	t.Helper()
	for _, l := range append(g.tart.Calls(), g.rex.Calls()...) {
		if strings.Contains(l, "SECRET") {
			t.Errorf("a token is in %s", l)
		}
	}
	if m := g.tart.Machine(foreignVM); m.State != "stopped" || m.MemoryMB != "" {
		t.Errorf("the developer's machine is now %+v", m)
	}
}

func (g *guests) fresh(t *testing.T) Result {
	t.Helper()
	res, err := g.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// idle has the agent end its turn, so that its tab may close.
func (g *guests) idle(pane string) {
	g.rex.Edit(func(s *rextest.State) { s.Block(pane).Status = rex.Idle })
}

// work commits a file in the guest, as its worker does, and leaves a report.
func (g *guests) work(t *testing.T, name string) (commit string) {
	t.Helper()
	at := filepath.Join(g.guest(t).Home, "project")
	write(t, filepath.Join(at, name), name+"\n")
	g.run(t, g.jjBin, "-R", at, "commit", "-m", name)
	g.run(t, g.jjBin, "-R", at, "bookmark", "set", "--allow-backwards", "feat", "-r", "@-")
	write(t, filepath.Join(at, publish.ReportFile), "{}")
	return strings.TrimSpace(g.run(t, g.gitBin, "-C", at, "rev-parse", "feat"))
}

// A fresh dispatch starts one guest from the template, whose checkout is the run's at its fork point, a
// commit the template has never seen, and opens one tab, whose line is an ssh to it. The harness starts
// with both tokens, in no command line, once their file is gone.
func TestFreshInAGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	// Trunk moves on, with the same flake.lock.
	write(t, filepath.Join(f.jjRepo, "b.txt"), "b\n")
	f.run(t, f.jjBin, "-R", f.jjRepo, "commit", "-m", "b")
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "set", "main", "-r", "@-")
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "export")
	trunk := strings.TrimSpace(f.run(t, f.jjBin, "-R", f.jjRepo, "log", "--no-graph", "-r", "main", "-T", "commit_id"))
	res := g.fresh(t)

	m := g.guest(t)
	at := filepath.Join(m.Home, "project")
	if r := f.rec(t, "r-11"); r.State != note.InProgress || r.WS != res.Workspace || r.Environment != "box" || r.Pane != res.Pane {
		t.Errorf("record %+v", r)
	}
	if got := strings.TrimSpace(f.run(t, f.gitBin, "-C", at, "rev-parse", "HEAD")); got != trunk {
		t.Errorf("the guest's checkout is at %s, want %s", got, trunk)
	}
	for file, want := range map[string]string{"b.txt": "b\n", "../.claude/CLAUDE.md": "the developer's rules\n", "../.claude/skills/implement/SKILL.md": "the skill\n"} {
		if b, err := os.ReadFile(filepath.Join(at, file)); string(b) != want {
			t.Errorf("%s in the guest is %q, %v", file, b, err)
		}
	}
	claudeFile := filepath.Join(m.Home, ".claude.json")
	if fi, err := os.Stat(claudeFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf(".claude.json: %v, %v", fi, err)
	}
	var claudeState struct {
		HasCompletedOnboarding bool `json:"hasCompletedOnboarding"`
		Projects               map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if b, err := os.ReadFile(claudeFile); err != nil || json.Unmarshal(b, &claudeState) != nil ||
		!claudeState.HasCompletedOnboarding || !claudeState.Projects[at].HasTrustDialogAccepted {
		t.Errorf(".claude.json = %q, %v (want onboarding and trust for %q)", b, err, at)
	}
	if got := strings.TrimSpace(f.run(t, f.gitBin, "-C", at, "config", "--get", "remote.origin.url")); got != "https://github.com/o/r.git" {
		t.Errorf("origin is %q", got)
	}
	if !IsJJ(at) {
		t.Error("the guest's checkout of a jj project has no jj")
	}
	who := exec.Command(f.jjBin, "-R", at, "log", "--no-graph", "-r", "@", "-T", "author.email()")
	who.Env = append(slices.Clone(f.toolchain), "JJ_CONFIG="+filepath.Join(m.Home, "run", "jj.toml"))
	if out, err := who.Output(); err != nil || string(out) != "dev@example.com" {
		t.Errorf("the worker commits as %q, %v", out, err)
	}

	words := g.typed(t)
	if words[0] != vmtest.SSH || !slices.Contains(words, "devbox@"+m.Name) || !slices.Contains(words, "-t") || !slices.Contains(words, "run/launch") {
		t.Errorf("typed %q", words)
	}
	file := filepath.Join(m.Home, "run", "tokens")
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the token file: %v, %v", fi, err)
	}
	out, err := g.harness(t)
	if err != nil {
		t.Fatal(err)
	}
	if want := "model=SECRET-model github=SECRET-github\nin project\nargs --model opus --session-id "; !strings.HasPrefix(out, want) {
		t.Errorf("the harness printed %q, want %q", out, want)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the token file is left: %v", err)
	}
	if _, err := g.harness(t); err == nil {
		t.Error("the wrapper started the harness again, with no token")
	}
	runs := 0
	for _, c := range g.tart.Calls() {
		if strings.HasPrefix(c, "tart run") {
			runs++
		}
	}
	if runs != 1 || strings.Count(g.rex.Writes(), "window new") != 1 {
		t.Errorf("%d guests started; rex writes:\n%s", runs, g.rex.Writes())
	}
	g.noToken(t)
}

// A guest evaluates the flake of a project with `devenv = true` impurely, in its template and at the run's
// commit, and any other project's purely. The saved devshell is entered the same way for both.
func TestDevenvInAGuest(t *testing.T) {
	t.Parallel()
	for _, devenv := range []bool{false, true} {
		t.Run(strconv.FormatBool(devenv), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.d.Config.Projects.Repos["o/r"]
			p.Devenv = &devenv
			f.d.Config.Projects.Repos["o/r"] = p
			var evaluations, impure []string
			g := f.inGuests(t, func(line string) {
				if strings.Contains(line, "--profile \"$HOME/devshell\" -c true") {
					evaluations = append(evaluations, line)
				}
				if strings.Contains(line, "--no-pure-eval") {
					impure = append(impure, line)
				}
			})
			if len(evaluations) != 1 {
				t.Fatalf("the template evaluated the flake in %q, want once", evaluations)
			}
			g.fresh(t)
			if len(evaluations) != 2 {
				t.Fatalf("the flake was evaluated in %q, want in the template and at the run's commit", evaluations)
			}
			var want []string
			if devenv {
				want = evaluations
			}
			if !slices.Equal(impure, want) {
				t.Errorf("impure: %q, want %q", impure, want)
			}
		})
	}
}

// A session that cannot be resumed starts again with its tokens, which the first start used up.
func TestLostSessionInAGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	g.idle(g.fresh(t).Pane)
	file := filepath.Join(g.guest(t).Home, "run", "tokens")
	gone := false
	client := f.d.Host.Rex
	f.d.Host.Rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "--resume") { // the wrapper took them
			gone = os.Remove(file) == nil
			return nil, errors.New("no such session")
		}
		return client.Run(ctx, args...)
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	g.fresh(t)
	if out, err := g.harness(t); !gone || err != nil || !strings.HasPrefix(out, "model=SECRET-model") {
		t.Errorf("gone %v; the harness printed %q, %v", gone, out, err)
	}
}

// A later agent goes to the same guest, started again from its own disk when it was found stopped, with
// the checkout as the worker left it: a response, a run sent back, whose report is set aside, and a
// dispatch again.
func TestLaterAgentsGoToTheSameGuest(t *testing.T) {
	t.Parallel()
	for name, again := range map[string]func(*testing.T, *guests, Result) error{
		"response": func(t *testing.T, g *guests, res Result) error {
			_, err := g.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Environment: "box", Pane: res.Pane, Prompt: "Answer.",
				Files: map[string][]byte{publish.AskedFile: []byte("asked")}})
			if b, _ := os.ReadFile(filepath.Join(g.guest(t).Home, "project", publish.AskedFile)); string(b) != "asked" {
				t.Errorf("the file it was given is %q", b)
			}
			return err
		},
		"sent back": func(t *testing.T, g *guests, _ Result) error {
			g.set(t, "r-11", func(r *record.Record) { r.Phase, r.Report = record.PhaseAwaiting, "beef" })
			_, err := g.d.SendBackConflict(t.Context(), date, conflictRun("abc"))
			if _, serr := os.Stat(filepath.Join(g.guest(t).Home, "project", OriginBundle)); serr != nil {
				t.Errorf("origin's branches did not come: %v", serr)
			}
			return err
		},
		"dispatched again": func(t *testing.T, g *guests, _ Result) error {
			g.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
			res, err := g.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if !res.Reused || len(res.Warnings) != 0 {
				t.Errorf("result %+v", res)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			g := f.inGuests(t)
			res := g.fresh(t)
			g.idle(res.Pane)
			g.work(t, "done.txt")
			m := g.guest(t)
			write(t, filepath.Join(m.Home, "project", "unsaved"), "x")
			const kept = `{"hasCompletedOnboarding":true,"kept":"by-claude"}`
			write(t, filepath.Join(m.Home, ".claude.json"), kept)
			if _, err := g.tart.Run(t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", m.Name}}); err != nil { // the host restarted
				t.Fatal(err)
			}
			if err := again(t, g, res); err != nil {
				t.Fatal(err)
			}
			now := g.guest(t)
			if now.Name != m.Name || now.State != "running" {
				t.Errorf("the guest is %+v, was %+v", now, m)
			}
			at := filepath.Join(now.Home, "project")
			if missing(filepath.Join(at, "done.txt")) || missing(filepath.Join(at, "unsaved")) {
				t.Error("the worker's checkout is not as it left it")
			}
			if b, err := os.ReadFile(filepath.Join(now.Home, ".claude.json")); string(b) != kept || err != nil {
				t.Errorf(".claude.json = %q, %v, want %q kept", b, err, kept)
			}
			if gone := missing(filepath.Join(at, publish.ReportFile)); gone != (name != "response") {
				t.Errorf("the report before is gone: %v", gone)
			}
			if out, err := g.harness(t); err != nil || !strings.HasPrefix(out, "model=SECRET-model") {
				t.Errorf("the harness printed %q, %v", out, err)
			}
			g.noToken(t)
		})
	}
}

// A run sent back whose worker takes no prompt has its report back, and its guest.
func TestSentBackToAGuestThatIsNotPrompted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	g.idle(g.fresh(t).Pane)
	g.work(t, "done.txt")
	f.set(t, "r-11", func(r *record.Record) { r.Phase, r.Report = record.PhaseAwaiting, "beef" })
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} })
	if _, err := f.d.SendBackConflict(t.Context(), date, conflictRun("abc")); err == nil {
		t.Fatal("it was prompted")
	}
	if missing(filepath.Join(g.guest(t).Home, "project", publish.ReportFile)) {
		t.Error("the report is gone")
	}
}

// A dispatch that starts no agent leaves no guest, no checkout and no claim, whichever step failed, and
// the next one starts afresh. So does one after a worklog that was killed in between.
func TestFreshInAGuestFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(*guests)
		want string
	}{
		"no ssh":      {func(g *guests) { g.tart.Edit(func(s *vmtest.State) { s.Silent = true }) }, "did not answer over ssh within"},
		"no checkout": {func(g *guests) { g.tart.Edit(func(s *vmtest.State) { s.Exits["bundle unbundle"] = 1 }) }, "failed with status 1"},
		"no token":    {func(g *guests) { g.tart.Edit(func(s *vmtest.State) { s.Fail["mint "] = "revoked" }) }, "the model_minter of account claude: it exited with status 0: revoked"},
		"no agent":    {func(g *guests) { g.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"start": ""} }) }, "start failed"},
		"no status": {func(g *guests) {
			g.d.Host.Rex.Patience = 20 * time.Millisecond
			g.rex.Edit(func(s *rextest.State) { s.Apps = nil })
		}, "is closed; the guest's harness may report no status (OSC 7501)"},
		"no prompt":  {func(g *guests) { g.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} }) }, "prompt failed"},
		"ssh breaks": {func(g *guests) { g.tart.Edit(func(s *vmtest.State) { s.Exits["tar -xf"] = 255 }) }, "ssh did not reach qm-vm-run-"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			g := f.inGuests(t)
			if name == "no ssh" {
				g.shortBoot(t)
			}
			tc.set(g)
			_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "\x1b") {
				t.Errorf("err %v, want %q", err, tc.want)
			}
			if left := g.all(); len(left) != 0 || !missing(filepath.Join(f.root, "o", "r", "issue-11")) || f.rec(t, "r-11").WS != "" || f.rec(t, "r-11").State != note.Todo {
				t.Errorf("left guests %q, record %+v", left, f.rec(t, "r-11"))
			}
			g.tart.Edit(func(s *vmtest.State) { s.Silent, s.Exits, s.Fail = false, map[string]int{}, map[string]string{} })
			f.d.Host.Rex.Patience = 0
			f.rex.Edit(func(s *rextest.State) { s.Fail, s.Apps = nil, map[string]string{vmtest.SSH: "claude-code"} })
			if _, err := g.vm.StartGuest(t.Context(), "o/r", "issue-11"); err != nil { // the killed worklog's
				t.Fatal(err)
			}
			g.fresh(t)
			g.guest(t)
		})
	}
}

// Outside a guest, an agent that rex does not see start fails with rex's words alone.
func TestUnseenAgentOutsideAGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	f.d.Host.Rex.Patience = 20 * time.Millisecond
	f.rex.Edit(func(s *rextest.State) { s.Execs = map[string]string{environmenttest.Program: "playpen"} })
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "did not start in pane") || !strings.Contains(err.Error(), "is closed; workspace ") || strings.Contains(err.Error(), "OSC 7501") {
		t.Errorf("err %v, want rex's alone", err)
	}
}

// shortBoot has the guests given up on soon.
func (g *guests) shortBoot(t *testing.T) {
	t.Helper()
	key := g.d.Config.Environment["box"].SSHKey
	v, err := vm.New(g.d.Config, "box", vm.Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Host: g.d.Host,
		Dir: filepath.Dir(key), Run: g.tart.Run, Start: g.tart.Start, Bounds: vm.Bounds{Boot: 50 * time.Millisecond, Poll: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Build(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	set := g.d.Environment.(environment.Set)
	set.ByName = map[string]environment.Environment{"box": v}
	g.d.Environment, g.vm = set, v
}

// The review of a run in a guest is started in the default playpen, over the commits collected, which its
// checkout on the host is brought to: no guest is started or asked for it.
func TestReviewOfAGuestStartsNone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	top := g.work(t, "done.txt")
	collected := t.TempDir()
	f.run(t, f.gitBin, "init", "-q", "--bare", collected)
	write(t, filepath.Join(collected, "objects", "info", "alternates"), filepath.Join(res.Workspace, ".git", "objects")+"\n")
	if err := g.vm.Collect(CheckoutAt(res.Workspace)).Fetch(t.Context(), collected, "+refs/heads/*:refs/heads/*"); err != nil {
		t.Fatal(err)
	}
	g.tart.Forget()
	if _, err := f.d.Review(t.Context(), ReviewRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Environment: "box", Pane: res.Pane,
		GitDir: collected, Top: top, Prompt: "Judge it."}); err != nil {
		t.Fatal(err)
	}
	if calls := g.tart.Calls(); len(calls) != 0 {
		t.Errorf("the review asked the vm: %q", calls)
	}
	if p := g.reviewer.Prepared(); len(p) != 1 || !p[0].Review || p[0].Path != res.Workspace {
		t.Errorf("prepared %+v", p)
	}
	if missing(filepath.Join(res.Workspace, "done.txt")) {
		t.Error("the reviewer's checkout is not at the run's commits")
	}
}

// A rework has a guest of its own, with a copy of the first implementation that its prompt names and that
// it cannot write. One that fails leaves the first's guest alone.
func TestReworkInAGuestOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	top := g.work(t, "done.txt")
	first := g.guest(t)
	run := ReworkRun{Record: f.rec(t, "r-11"), Repo: "o/r", About: func(at string) string { return "The first is at " + at + "." },
		GitDir: filepath.Join(first.Home, "project", ".git"), Top: top}
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} })
	if _, err := f.d.Rework(t.Context(), run); err == nil {
		t.Fatal("it was prompted")
	}
	if left := g.guest(t); left.Name != first.Name {
		t.Errorf("left %q, want the first's %q", left.Name, first.Name)
	}
	f.rex.Edit(func(s *rextest.State) { s.Fail = nil })
	if _, err := f.d.Rework(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	all := g.all()
	if len(all) != 2 {
		t.Fatalf("guests %q", all)
	}
	second := g.tart.Machine(all[slices.IndexFunc(all, func(m string) bool { return m != first.Name })])
	const at = "read-only/0-issue-11"
	if !strings.Contains(g.rex.Writes(), "The first is at ~/"+at+".") {
		t.Errorf("the prompt does not name the copy:\n%s", g.rex.Writes())
	}
	if fi, err := os.Stat(filepath.Join(second.Home, at, "done.txt")); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Errorf("the copy: %v, %v", fi, err)
	}
	if !missing(filepath.Join(second.Home, "project", "done.txt")) {
		t.Error("the rework starts from the first implementation")
	}
	g.noToken(t)
}

// A run whose project moves to another environment is dispatched there with the commits of its guest,
// which is then deleted. One that comes from elsewhere is refused while its checkout is there.
func TestMovedOutOfAGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	top := g.work(t, "done.txt")
	f.d.Config.Environment["to"] = config.Environment{Kind: config.KindPlaypen}
	f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"to"}}
	set := f.d.Environment.(environment.Set)
	set.ByName["to"] = environmenttest.New(t)
	set.Name = func(repo, claimed string) string { return f.d.Config.Place(repo, claimed).Name }
	f.d.Environment = set
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	if res = g.fresh(t); len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "uncommitted there is gone") {
		t.Errorf("warnings %q", res.Warnings)
	}
	if r := f.rec(t, "r-11"); r.Environment != "to" || len(g.all()) != 0 {
		t.Errorf("claimed in %q, guests %q", r.Environment, g.all())
	}
	if got := strings.TrimSpace(f.run(t, f.gitBin, "-C", res.Workspace, "rev-parse", "refs/heads/feat")); got != top {
		t.Errorf("the checkout has %s, want %s", got, top)
	}

	f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"box"}}
	g.idle(res.Pane)
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), `was not made for environment "box"`) || len(g.all()) != 0 {
		t.Errorf("err %v, guests %q", err, g.all())
	}
}

// The cap of an environment of guests counts its runs, and a guest whose run is gone is no run.
func TestGuestsAtTheCap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	env := f.d.Config.Environment["box"]
	env.Max = 1
	f.d.Config.Environment["box"] = env
	g.fresh(t)
	write(t, f.path("r-12"), "---\nstate: TODO\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#12\n---\n")
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#12"), Fresh, ""); !errors.Is(err, ErrFull) {
		t.Errorf("err %v, want it full", err)
	}
	g.guest(t)
}

// A guest that has the run's work is the run's, even when its checkout on the host is gone.
func TestGuestOutlivesTheCheckoutOnTheHost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	g.work(t, "done.txt")
	m := g.guest(t)
	if err := os.RemoveAll(res.Workspace); err != nil {
		t.Fatal(err)
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	g.fresh(t)
	if now := g.guest(t); now.Name != m.Name || missing(filepath.Join(now.Home, "project", "done.txt")) {
		t.Errorf("the work is gone: guest %q, was %q", now.Name, m.Name)
	}
}

// What a dispatch killed before its claim left, a checkout and a guest, is made anew by the next one. While
// that dispatch lives, the next is refused and removes nothing.
func TestKilledDispatchIntoAGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	done, err := making(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws, "half"), "x")
	if _, err := g.vm.StartGuest(t.Context(), "o/r", "issue-11"); err != nil {
		t.Fatal(err)
	}
	left := g.guest(t)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "another dispatch is making it") || missing(filepath.Join(ws, "half")) {
		t.Errorf("err %v", err)
	}
	g.guest(t)
	done(false) // the lock goes with its process, and the file stays with the checkout
	g.fresh(t)
	if now := g.guest(t); now.Home == left.Home || !missing(filepath.Join(ws, "half")) || !missing(makingFile(ws)) {
		t.Errorf("what was left is still there: %+v", now)
	}
}

// A sweep leaves alone the guest of a dispatch whose agent has started and whose claim is not written yet,
// though no record accounts for it, and once it is claimed, whatever becomes of the record. One that was to be
// removed, and could not be, it deletes.
func TestNoSweepBeforeTheClaim(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	none := func() ([]environment.Checkout, error) { return nil, nil }
	release, err := filelock.Lock(t.Context(), filepath.Join(f.d.Engine.Repo, f.d.Engine.Dir, ".quartermaster", "worklog", "locks", "vault.lock"))
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	ctx, cancel := context.WithCancel(t.Context())
	dispatched := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := f.d.Dispatch(ctx, date, ref(t, "o/r#11"), Fresh, "")
		dispatched <- err
	})
	defer func() {
		cancel()
		release()
		wg.Wait()
	}()
	var started time.Time // when the agent was first seen: the claim waits for the vault from then on
	for wait := time.Duration(0); started.IsZero() || time.Since(started) < 500*time.Millisecond; wait = 5 * time.Millisecond {
		select {
		case err := <-dispatched:
			t.Fatalf("dispatch ended before the claim: %v", err)
		case <-time.After(wait):
		}
		if deleted, err := g.vm.Sweep(t.Context(), none); err != nil || len(deleted) != 0 {
			t.Fatalf("deleted %q, err %v", deleted, err)
		}
		agents, err := f.d.Host.Rex.AgentList(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if started.IsZero() && slices.ContainsFunc(agents, func(a rex.Agent) bool { return a.Name == "r-11" }) {
			started = time.Now()
		}
	}
	if r := f.rec(t, "r-11"); r.WS != "" {
		t.Errorf("claimed already: %+v", r)
	}
	release()
	if err := <-dispatched; err != nil {
		t.Fatal(err)
	}
	g.guest(t)
	at := CheckoutAt(f.rec(t, "r-11").WS)
	if deleted, err := g.vm.Sweep(t.Context(), none); err != nil || len(deleted) != 0 { // reopened, or another vault's
		t.Errorf("deleted %q once claimed, err %v", deleted, err)
	}
	g.tart.Edit(func(s *vmtest.State) { s.Fail = map[string]string{"tart delete": "busy"} })
	if left := g.vm.Remove(at); len(left) != 1 {
		t.Errorf("left %q", left)
	}
	g.guest(t)
	g.tart.Edit(func(s *vmtest.State) { s.Fail = nil })
	if deleted, err := g.vm.Sweep(t.Context(), none); err != nil || len(deleted) != 1 || len(g.all()) != 0 {
		t.Errorf("deleted %q once it was to be removed, err %v", deleted, err)
	}
}

// A guest that stays marked disposable once its run is claimed is told of by the dispatch, which goes on.
func TestClaimedGuestStillMarked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var g *guests
	g = f.inGuests(t, func(string) {
		if g == nil {
			return
		}
		// A directory that is not empty, in the mark's place, cannot be removed as the mark is.
		marks, _ := filepath.Glob(filepath.Join(g.vm.Sweeps(), "disposable", "*"))
		for _, m := range marks {
			if info, err := os.Stat(m); err == nil && info.Mode().IsRegular() {
				if err := errors.Join(os.Remove(m), os.MkdirAll(filepath.Join(m, "kept"), 0o755)); err != nil {
					t.Error(err)
				}
			}
		}
	})
	res, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.Contains(w, g.guest(t).Name+" is still marked disposable")
	}) {
		t.Errorf("warnings %q", res.Warnings)
	}
	if r := f.rec(t, "r-11"); r.WS == "" {
		t.Errorf("not claimed: %+v", r)
	}
}

// A checkout that could not be made leaves nothing locked: the next dispatch of the item, by the same
// process, makes it.
func TestFreshInAGuestAfterAFailedClone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	git, failed := f.d.Host.Git, false
	f.d.Host.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if !failed && slices.Contains(args, "clone") {
			failed = true
			return nil, errors.New("no space left")
		}
		return git(ctx, dir, args...)
	}
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), "no space left") || !missing(ws) || !missing(makingFile(ws)) {
		t.Fatalf("err %v", err)
	}
	g.fresh(t)
	g.guest(t)
}

// A guest rests once no agent is in it, and the next agent finds it as it was. One that an agent is in, or
// is about to be, is left running.
func TestRestingGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	c := CheckoutAt(res.Workspace)
	g.tart.Edit(func(s *vmtest.State) { // the developer uses theirs
		i := slices.IndexFunc(s.Machines, func(m vmtest.Machine) bool { return m.Name == foreignVM })
		s.Machines[i].State = "running"
	})
	rest := func(want string) {
		t.Helper()
		if err := g.vm.Rest(t.Context(), c, environment.Unread); err != nil {
			t.Fatal(err)
		}
		if m := g.guest(t); m.State != want {
			t.Errorf("the guest is %s, want %s", m.State, want)
		}
	}
	rest("running") // its tokens wait for the wrapper
	if _, err := g.harness(t); err != nil {
		t.Fatal(err)
	}
	pid := filepath.Join(g.guest(t).Home, "run", "pid")
	if b, err := os.ReadFile(pid); err != nil || strings.TrimSpace(string(b)) == "" {
		t.Errorf("the wrapper left the pid %q, %v", b, err)
	}
	write(t, pid, strconv.Itoa(os.Getpid())+"\n") // a harness at work
	rest("running")
	if err := os.Remove(pid); err != nil {
		t.Fatal(err)
	}
	g.work(t, "done.txt")
	asked := false
	g.before = func(line string) { // a rest neither cuts a collection's command short nor waits for it
		if strings.Contains(line, "for-each-ref") {
			asked = true
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := g.vm.Rest(ctx, c, environment.Unread); err != nil {
				t.Errorf("rest during a collection: %v", err)
			}
			if m := g.guest(t); m.State != "running" {
				t.Errorf("the guest is %s during a collection", m.State)
			}
		}
	}
	if _, err := g.vm.Collect(c).Branches(t.Context()); err != nil || !asked {
		t.Errorf("asked %v, err %v", asked, err)
	}
	g.before = nil
	rest("stopped")
	rest("stopped")
	work := g.vm.Collect(c)
	if _, err := work.File(t.Context(), environment.Report, publish.MaxReportSize); err != nil {
		t.Fatal(err)
	}
	if err := g.vm.Rest(t.Context(), c, environment.AllRead); err != nil {
		t.Fatal(err)
	}
	if rested, err := work.Rested(t.Context()); !rested || err != nil {
		t.Errorf("rested %v, %v", rested, err)
	}
	if m := g.tart.Machine(foreignVM); m.State != "running" {
		t.Errorf("the developer's machine is %s", m.State)
	}
	g.idle(res.Pane)
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	g.fresh(t)
	if m := g.guest(t); m.State != "running" || missing(filepath.Join(m.Home, "project", "done.txt")) {
		t.Errorf("the next agent found %+v", m)
	}
	if _, err := g.tart.Run(t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", g.guest(t).Name}}); err != nil { // the host restarted
		t.Fatal(err)
	}
	if rested, err := work.Rested(t.Context()); rested || err != nil {
		t.Errorf("after another agent: rested %v, %v", rested, err)
	}
}

// Rest neither stops nor waits for a guest that a dispatch is starting an agent in, when it has no tokens
// and no harness: while its files go in, and once a lost session took the tokens, before the second start.
func TestNoRestWhileAnAgentIsStarted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	tokens := filepath.Join(g.guest(t).Home, "run", "tokens")
	rest := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := g.vm.Rest(ctx, CheckoutAt(res.Workspace), environment.Unread); err != nil {
			t.Error(err)
		}
		if m := g.guest(t); m.State != want {
			t.Errorf("the guest is %s, want %s", m.State, want)
		}
	}
	if err := os.Remove(tokens); err != nil { // the first agent took them, and is gone
		t.Fatal(err)
	}
	rest("stopped")

	prepared, lost := false, false
	g.before = func(line string) {
		if !prepared && strings.Contains(line, "tar -xf -") {
			prepared = true
			rest("running")
		}
	}
	client := f.d.Host.Rex
	f.d.Host.Rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "--resume") {
			lost = os.Remove(tokens) == nil // the wrapper took them
			rest("running")
			return nil, errors.New("no such session")
		}
		return client.Run(ctx, args...)
	}
	res = g.fresh(t)
	if !prepared || !lost {
		t.Errorf("prepared %v, lost %v", prepared, lost)
	}

	// The dispatch is over, and holds the guest no more.
	if err := os.Remove(tokens); err != nil {
		t.Fatal(err)
	}
	rest("stopped")
}

// A launch that waited for another into the same guest is refused when that one left an agent there, or its
// tokens, and changes nothing. It goes on when the other was given up.
func TestLaunchAfterAnotherInTheSameGuest(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		past    environment.Past
		end     func(t *testing.T, first environment.Launch, run string) // before the first lets go
		refused bool
	}{
		"tokens wait": {environment.PastNeeded, func(*testing.T, environment.Launch, string) {}, true},
		"agent at work": {environment.PastNeeded, func(t *testing.T, _ environment.Launch, run string) {
			write(t, filepath.Join(run, "pid"), strconv.Itoa(os.Getpid())+"\n")
			if err := os.Remove(filepath.Join(run, "tokens")); err != nil {
				t.Error(err)
			}
		}, true},
		"a guest to replace": {environment.PastNone, func(*testing.T, environment.Launch, string) {}, true},
		"given up": {environment.PastNeeded, func(t *testing.T, first environment.Launch, _ string) {
			if err := first.Undo(t.Context()); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			g := f.inGuests(t)
			at := CheckoutAt(g.fresh(t).Workspace)
			prepare := func(past environment.Past) (environment.Launch, error) {
				return g.vm.Prepare(t.Context(), environment.Run{Checkout: at, Harness: "glm", Past: past})
			}
			// The tokens of the dispatch before are still there: they refuse no launch that did not wait.
			first, err := prepare(environment.PastNeeded)
			if err != nil {
				t.Fatal(err)
			}
			m := g.guest(t)
			called, second := make(chan struct{}), make(chan error, 1)
			go func() {
				close(called)
				l, err := prepare(c.past)
				if err == nil {
					l.Started()
				}
				second <- err
			}()
			<-called
			select {
			case err := <-second:
				t.Fatalf("the second launch did not wait: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			c.end(t, first, filepath.Join(m.Home, "run"))
			first.Started()
			err = <-second
			if refused := err != nil && strings.Contains(err.Error(), "another dispatch started an agent"); refused != c.refused || !refused && err != nil {
				t.Errorf("the second launch: %v", err)
			}
			if now := g.guest(t); now.Name != m.Name || now.State != "running" {
				t.Errorf("the guest is %+v, was %+v", now, m)
			}
		})
	}
}

// A login in origin's url goes to no guest.
func TestGuestGetsNoLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "remote", "set-url", "origin", "https://me:SECRET@example.com/o/r.git")
	g.fresh(t)
	if b, err := os.ReadFile(filepath.Join(g.guest(t).Home, "project", ".git", "config")); err != nil || !strings.Contains(string(b), "https://example.com/o/r.git") {
		t.Errorf("the guest's git config: %v\n%s", err, b)
	}
	g.noToken(t)
}

// A later agent that does not start leaves its guest, with no credentials in it.
func TestLaterAgentThatDoesNotStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	res := g.fresh(t)
	g.idle(res.Pane)
	f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"start": ""} })
	if _, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: res.Workspace, Environment: "box", Pane: res.Pane, Prompt: "Answer."}); err == nil {
		t.Fatal("it started")
	}
	if !missing(filepath.Join(g.guest(t).Home, "run", "tokens")) {
		t.Error("the token file is left")
	}
}

// The commits of a git run brought back are on its branch, though a reviewer's checkout had left it, and
// git runs none of the developer's filters on what a worker wrote.
func TestBringBackAGitRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ws := filepath.Join(f.root, "o", "g", "issue-1")
	f.run(t, f.gitBin, "clone", "-q", f.gitRepo, ws)
	f.run(t, f.gitBin, "-C", ws, "switch", "-q", "-c", "issue-1")
	f.run(t, f.gitBin, "-C", ws, "config", "filter.lfs.smudge", "echo filtered")
	work := filepath.Join(t.TempDir(), "work")
	f.run(t, f.gitBin, "clone", "-q", ws, work)
	commit := func(body string) string {
		write(t, filepath.Join(work, "a.bin"), body)
		write(t, filepath.Join(work, ".gitattributes"), "*.bin filter=lfs export-ignore\n")
		f.run(t, f.gitBin, "-C", work, "add", ".")
		f.run(t, f.gitBin, "-C", work, "commit", "-q", "-m", body)
		return strings.TrimSpace(f.run(t, f.gitBin, "-C", work, "rev-parse", "HEAD"))
	}
	ran := func(want string) {
		t.Helper()
		if b, err := os.ReadFile(filepath.Join(ws, "a.bin")); string(b) != want {
			t.Errorf("a.bin is %q, %v, want %q", b, err, want)
		}
	}
	if err := f.d.takeCommit(t.Context(), ws, filepath.Join(work, ".git"), commit("one")); err != nil {
		t.Fatal(err)
	}
	ran("one")
	if got := f.run(t, f.gitBin, "-C", ws, "archive", "HEAD"); !strings.Contains(got, "a.bin") {
		t.Error("an archive leaves out what the worker says")
	}
	top := commit("two")
	bundle := filepath.Join(t.TempDir(), "b")
	f.run(t, f.gitBin, "-C", work, "bundle", "create", "-q", bundle, "--branches")
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	env := environmenttest.New(t)
	run := environment.Placed{Checkout: CheckoutAt(ws)}
	env.Hold(run.Checkout, environmenttest.Work{Store: environment.Own, Bundle: data, Git: f.d.Host.Git})
	f.d.Environment = environment.Set{Default: env}
	if there, err := f.d.bringBack(t.Context(), run); err != nil || !there {
		t.Fatal(there, err)
	}
	ran("two")
	if got := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "rev-parse", "--symbolic-full-name", "HEAD")); got != "refs/heads/issue-1" ||
		strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "rev-parse", "HEAD")) != top {
		t.Errorf("HEAD is %s", got)
	}
}
