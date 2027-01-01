package dispatch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The tokens the fixture's minters give.
const (
	modelToken  = "sk-model-secret"
	githubToken = "ghs-github-secret"
)

// logged is a machine whose commands are kept.
type logged struct {
	machine.Machine
	rex rex.Client
	mu  sync.Mutex
	ran []machine.Command
}

func (l *logged) Rex() rex.Client { return l.rex }

func (l *logged) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	l.mu.Lock()
	l.ran = append(l.ran, c)
	l.mu.Unlock()
	return l.Machine.Run(ctx, c)
}

func (l *logged) Ran() []machine.Command {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ran)
}

// away has o/r's runs go to shirka, which is m, on the bare host, on a claude harness whose account has
// minters. The checkouts there are in root. It returns every command line run here.
func (f *fixture) away(t *testing.T, m machine.Machine, root string) (here func() string) {
	t.Helper()
	f.sandboxed(t)
	f.pooled(t)
	f.d.Config.Harness = map[string]config.Harness{"glm": {Kind: quota.KindClaude, Args: []string{"--model", "opus"}}}
	bin := t.TempDir()
	mint := filepath.Join(bin, "mint")
	if err := exectest.WriteScript(mint, `cat >/dev/null
case "$1" in model) t=`+modelToken+` ;; *) t=`+githubToken+` ;; esac
echo '{"token":"'$t'","expires_at":"2999-01-01T00:00:00Z"}'
`); err != nil {
		t.Fatal(err)
	}
	f.d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{mint, "model"}, GitHubMinter: []string{mint, "gh"}}}
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool = []string{"shirka"}
	f.d.Config.Projects.Repos["o/r"] = p
	f.machine("shirka", func(c *config.Machine) { c.WorkspaceRoot = root })
	f.d.Machines = map[string]machine.Machine{"shirka": m}
	f.rex.Edit(func(s *rextest.State) {
		s.Execs = map[string]string{"launch": "claude", path.Join(root, ".runs/o/r/issue-11/launch"): "claude"}
	})
	var mu sync.Mutex
	var lines []string
	git := f.d.Host.Git
	f.d.Host.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		mu.Lock()
		lines = append(lines, strings.Join(args, " "))
		mu.Unlock()
		return git(ctx, dir, args...)
	}
	f.box.host.Git = f.d.Host.Git
	return func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(lines, "\n") }
}

// holdsNoToken checks everything typed into rex, every argument given it, and every command run on the
// machine.
func (f *fixture) holdsNoToken(t *testing.T, here string, ran []machine.Command) {
	t.Helper()
	said := here + "\n" + strings.Join(f.rex.Calls(), "\n")
	for _, c := range ran {
		said += "\n" + strings.Join(slices.Concat([]string{c.Program}, c.Args, c.Env), " ") + "\n" + string(c.Stdin)
	}
	for _, token := range []string{modelToken, githubToken} {
		if strings.Contains(said, token) {
			t.Errorf("a token is said:\n%s", said)
		}
	}
}

// A dispatch to another machine makes the checkout there from a bundle, opens one tab there, whose
// command line is the wrapper's path alone, and the record names the machine. No token is in any command
// line or typed text, and the file that has them is the user's alone.
func TestFreshOnAnotherMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const root = "/work/runs"
	ws, run := root+"/o/r/issue-11", root+"/.runs/o/r/issue-11"
	var m *machinetest.Fake
	bundled, making := false, ""
	var versionBeforeStart bool
	nothing := func(context.Context, machine.Command) (_, _ []byte, _ int) { return nil, nil, 0 }
	m = machinetest.New(map[string]machinetest.Program{
		"jj": nothing,
		"claude": func(_ context.Context, c machine.Command) (_, _ []byte, _ int) {
			if slices.Equal(c.Args, []string{"--version"}) {
				versionBeforeStart = !slices.ContainsFunc(f.rex.Calls(), func(call string) bool {
					return strings.Contains(call, "window ")
				})
				return []byte("2.1.318 (Claude Code)\n"), nil, 0
			}
			return nil, nil, 1
		},
		"git": func(_ context.Context, c machine.Command) (_, _ []byte, _ int) {
			switch {
			case c.Args[0] == "init":
				making = c.Args[len(c.Args)-1]
				m.Mkdir(making + "/.git/info")
			case slices.Contains(c.Args, "fetch"):
				b, _, _ := m.File(making + "/.git/trunk.bundle")
				bundled = strings.HasPrefix(string(b), "# v2 git bundle") || strings.HasPrefix(string(b), "# v3 git bundle")
			}
			return nil, nil, 0
		}})
	m.Client = f.rex.Client().On("shirka")
	stocked(t, m, root)
	here := f.away(t, m, root)
	res, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bundled {
		t.Error("the checkout was not fetched from a bundle")
	}
	if !versionBeforeStart {
		t.Error("harness version was not read before starting the agent")
	}
	r := f.rec(t, "r-11")
	if r.Machine != "shirka" || r.Environment != environment.None || r.WS != ws || r.State != note.InProgress || r.Pane == "" || r.PaneMachine != "shirka" || r.HarnessVersion != "2.1.318" || res.HarnessVersion != "2.1.318" {
		t.Errorf("record %s on machine %q in %q, ws %s, pane %q, harness_version %q (res %q)", r.State, r.Machine, r.Environment, r.WS, r.Pane, r.HarnessVersion, res.HarnessVersion)
	}
	opened, typed := 0, ""
	for _, c := range f.rex.Calls() {
		if strings.Contains(c, "window ") {
			opened++
			if !strings.HasPrefix(c, "-S shirka window ") || !strings.HasSuffix(c, " "+ws) {
				t.Errorf("a tab opened by %q", c)
			}
		}
		if line, ok := strings.CutPrefix(c, "-S shirka paste "+r.Pane+" "); ok && typed == "" {
			typed = strings.TrimSpace(line)
		}
	}
	if opened != 1 || typed != run+"/launch" {
		t.Errorf("%d tabs opened, %q typed first:\n%s", opened, typed, f.rex.Writes())
	}
	if !strings.Contains(f.rex.Writes(), publish.ReportFile) {
		t.Error("the agent is not told to report")
	}
	f.holdsNoToken(t, here(), m.Ran())
	if b, perm, ok := m.File(run + "/tokens"); !ok || perm != 0o600 || string(b) != modelToken+"\n"+githubToken+"\n" {
		t.Errorf("tokens %q, mode %v", b, perm)
	}
	b, perm, _ := m.File(run + "/launch")
	if perm != 0o700 || strings.Contains(string(b), modelToken) || !strings.Contains(string(b), "'--model' 'opus' '--session-id' '"+r.Session+"'") {
		t.Errorf("wrapper, mode %v:\n%s", perm, b)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("made on this disk: %v", err)
	}
}

// boxedAway has o/r's runs go to a playpen on shirka, a fake machine that has what one needs, in root.
func (f *fixture) boxedAway(t *testing.T, root string) (m *machinetest.Fake, here func() string) {
	t.Helper()
	nothing := func(context.Context, machine.Command) (_, _ []byte, _ int) { return nil, nil, 0 }
	m = machinetest.New(map[string]machinetest.Program{"jj": nothing, "/bin/playpen": nothing, "/opt/there/playpen": nothing,
		"git": func(_ context.Context, c machine.Command) (_, _ []byte, _ int) {
			if c.Args[0] == "init" {
				m.Mkdir(c.Args[len(c.Args)-1] + "/.git/info")
			}
			return nil, nil, 0
		},
		"/bin/nix": func(_ context.Context, c machine.Command) (stdout, _ []byte, _ int) {
			if c.Args[0] == "print-dev-env" {
				return []byte(`{"variables":{"PATH":{"value":"/shell"}}}`), nil, 0
			}
			return []byte("/nix/store/aaa-shell-env\n"), nil, 0
		}})
	m.Client = f.rex.Client().On("shirka")
	stocked(t, m, root)
	m.Mkdir("/shell")
	m.Mkdir("/nix/store/aaa-shell-env")
	for _, path := range []string{"/bin/playpen", "/bin/claude", "/bin/antigravity", "/shell/jj", "/shell/git"} {
		if err := m.WriteFile(t.Context(), path, []byte("\x7fELF"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	here = f.away(t, m, root)
	f.d.Config.Playpen.Command = "playpen"
	f.machine("shirka", func(c *config.Machine) { c.Capabilities = append(c.Capabilities, "playpen") })
	p := f.d.Config.Projects.Repos["o/r"]
	p.Isolation = []string{config.KindPlaypen}
	f.d.Config.Projects.Repos["o/r"] = p
	f.prepare(t)
	return m, here
}

// prepare is `worklog environment prepare --machine shirka o/r`.
func (f *fixture) prepare(t *testing.T) {
	t.Helper()
	env, err := f.d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/r"}, Claimed: environment.BySandbox, Machine: "shirka"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.(environment.Preparer).PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
}

// A dispatch to a playpen on another machine that is not prepared for the project claims nothing and makes
// nothing, here or there, and names the command; once that has run, the same one starts, and nix builds nothing
// more. So it is for each later stage.
func TestPlaypenAwayNotPrepared(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const root = "/work"
	m, _ := f.boxedAway(t, root)
	const closures = root + "/.playpen/closures"
	refused := func(what string, start func() error) {
		t.Helper()
		if err := machine.Remove(t.Context(), m, closures); err != nil {
			t.Fatal(err)
		}
		records, writes, files := f.records(t), f.rex.Writes(), m.Files(root)
		err := start()
		if !isNotReady(err) || !strings.Contains(err.Error(), vocab.EnvironmentNotReady) || !strings.Contains(err.Error(), "run `worklog environment prepare --machine shirka o/r`") {
			t.Errorf("%s: %v, want it not ready", what, err)
		}
		if f.records(t) != records || f.rex.Writes() != writes || !slices.Equal(m.Files(root), files) {
			t.Errorf("%s: something changed; rex writes %q, files %q", what, strings.TrimPrefix(f.rex.Writes(), writes), m.Files(root))
		}
		f.prepare(t)
	}
	fresh := func() error {
		_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
		return err
	}
	refused("fresh", fresh)
	if there, err := machine.Exists(t.Context(), m, root+"/o/r/issue-11"); err != nil || there {
		t.Errorf("a checkout is there: %v, %v", there, err)
	}
	ran := len(m.Ran())
	if err := fresh(); err != nil {
		t.Fatal(err)
	}
	for _, c := range m.Ran()[ran:] {
		if c.Program == "/bin/nix" && (c.Args[0] != "build" || slices.Contains(c.Args, "--print-out-paths")) {
			t.Errorf("built again: nix %q", c.Args)
		}
	}
	r := f.rec(t, "r-11")
	refused("response", func() error {
		_, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: r.WS, Environment: r.Environment, Machine: "shirka",
			Pane: r.Pane, PaneMachine: r.PaneMachine, Prompt: "Answer."})
		return err
	})
	refused("rework", func() error {
		_, err := f.d.Rework(t.Context(), ReworkRun{Record: r, Repo: "o/r", About: about})
		return err
	})
}

// A dispatch to a playpen on another machine makes the checkout there and opens one tab there, on
// playpen's command line; the record names the machine. Its policy names no minter of the account, and no
// token is in any command line or typed text.
func TestFreshInAPlaypenOnAnotherMachine(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{quota.KindClaude, quota.KindAntigravity} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			const root = "/work/runs"
			ws, run := root+"/o/r/issue-11", root+"/.playpen/runs/o/r/issue-11"
			m, here := f.boxedAway(t, root)
			f.d.Config.Harness["glm"] = config.Harness{Kind: kind, Account: "claude", Args: []string{"--model", "opus"}}
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			r := f.rec(t, "r-11")
			if r.Machine != "shirka" || r.Environment != environment.BySandbox || r.WS != ws || r.State != note.InProgress || r.Pane == "" || r.PaneMachine != "shirka" {
				t.Errorf("record %s on machine %q in %q, ws %s, pane %q on %q", r.State, r.Machine, r.Environment, r.WS, r.Pane, r.PaneMachine)
			}
			opened, typed := 0, ""
			for _, c := range f.rex.Calls() {
				if strings.Contains(c, "window ") {
					opened++
					if !strings.HasPrefix(c, "-S shirka window ") || !strings.HasSuffix(c, " "+ws) {
						t.Errorf("a tab opened by %q", c)
					}
				}
				if line, ok := strings.CutPrefix(c, "-S shirka paste "+r.Pane+" "); ok && typed == "" {
					typed = strings.TrimSpace(line)
				}
			}
			if opened != 1 || !strings.HasPrefix(typed, "/bin/playpen run --policy "+run+"/policy.yaml --profile ") || !strings.Contains(typed, " --model opus") {
				t.Errorf("%d tabs opened, %q typed first:\n%s", opened, typed, f.rex.Writes())
			}
			if !strings.Contains(f.rex.Writes(), publish.ReportFile) {
				t.Error("the agent is not told to report")
			}
			f.holdsNoToken(t, here(), m.Ran())
			policy, _, ok := m.File(run + "/policy.yaml")
			if mint := f.d.Config.Account["claude"].ModelMinter[0]; !ok || strings.Contains(string(policy), mint) || !strings.Contains(string(policy), run+"/tokens/github-api-github-com") {
				t.Errorf("policy:\n%s", policy)
			}
			if b, perm, ok := m.File(run + "/tokens/github-api-github-com"); !ok || perm != 0o600 || !strings.Contains(string(b), githubToken) {
				t.Errorf("GitHub's token %q, mode %v", b, perm)
			}

			if left := f.box.Remove(PlacedOf(r, ws)); len(left) != 0 {
				t.Errorf("left: %q", left)
			}
			for _, path := range []string{run + "/tokens/github-api-github-com", run + "/policy.yaml"} {
				if _, _, ok := m.File(path); ok {
					t.Errorf("%s is still there", path)
				}
			}
		})
	}
}

// The later stages of a playpen's run there are in a playpen there: a response in the run's checkout, a rework
// in a second one, whose policy lets it read the first, each with tokens of its own.
func TestPlaypenAwayLaterStages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const root = "/work"
	m, here := f.boxedAway(t, root)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	r := f.rec(t, "r-11")
	// This machine's own programs and toolchain are never sent there: its table names others, or none.
	program, playpen := "/opt/there/claude", "/opt/there/playpen"
	f.d.Config.Playpen.Command = "/here/bin/playpen"
	h := f.d.Config.Harness["glm"]
	h.SandboxCommand, h.SandboxToolchain = "/here/bin/claude", []string{"/here/lib"}
	f.d.Config.Harness["glm"] = h
	m.Mkdir("/opt/there")
	for _, path := range []string{program, playpen} {
		if err := m.WriteFile(t.Context(), path, []byte("\x7fELF"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.machine("shirka", func(c *config.Machine) {
		c.PlaypenCommand = playpen
		c.Harness = map[string]config.MachineHarness{"glm": {SandboxCommand: program, SandboxToolchain: []string{"/opt/there"}}}
	})
	started := func(name, run string, start func() error) {
		t.Helper()
		f.rex.ClearCalls()
		if err := start(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if w := strings.Join(f.rex.Calls(), "\n"); strings.Count(w, "window new ") != strings.Count(w, "-S shirka window new ") ||
			!strings.Contains(w, " "+playpen+" run --policy "+root+"/.playpen/runs/o/r/"+run+"/policy.yaml") {
			t.Errorf("%s:\n%s", name, w)
		}
		policy, _, _ := m.File(root + "/.playpen/runs/o/r/" + run + "/policy.yaml")
		if w := f.rex.Writes(); !strings.Contains(w, " -- "+program+" ") || strings.Contains(w+string(policy), "/here/") {
			t.Errorf("%s does not run %s:\n%s\n%s", name, program, w, policy)
		}
		if files := m.Files(root + "/.playpen/runs/o/r/" + run + "/tokens"); len(files) != 2 {
			t.Errorf("%s: tokens %q", name, files)
		}
	}
	var got Started
	started("response", "issue-11", func() (err error) {
		got, err = f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: r.WS, Environment: r.Environment, Machine: "shirka",
			Pane: r.Pane, PaneMachine: r.PaneMachine, Prompt: "Answer.", Files: map[string][]byte{publish.ReportDir + "/asked.json": []byte("asked")}})
		return err
	})
	if b, _, _ := m.File(r.WS + "/" + publish.ReportDir + "/asked.json"); string(b) != "asked" {
		t.Errorf("asked %q", b)
	}
	r.Pane, r.PaneMachine = got.Pane, got.PaneMachine
	program, playpen = "/bin/claude", "/bin/playpen" // by their names
	f.machine("shirka", func(c *config.Machine) { c.Harness, c.PlaypenCommand = nil, "" })
	started("rework", "issue-11"+reworkSuffix, func() error {
		_, err := f.d.Rework(t.Context(), ReworkRun{Record: r, Repo: "o/r", About: about})
		return err
	})
	if policy, _, _ := m.File(root + "/.playpen/runs/o/r/issue-11" + reworkSuffix + "/policy.yaml"); !strings.Contains(string(policy), r.WS+"\n") {
		t.Errorf("the first checkout is not in the rework's policy:\n%s", policy)
	}
	f.holdsNoToken(t, here(), m.Ran())
}

// A token that cannot be minted refuses the dispatch, before a tab is opened.
func TestPlaypenAwayMintFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, _ := f.boxedAway(t, "/work")
	bad := filepath.Join(t.TempDir(), "mint")
	if err := exectest.WriteScript(bad, "exit 3\n"); err != nil {
		t.Fatal(err)
	}
	a := f.d.Config.Account["claude"]
	a.GitHubMinter = []string{bad}
	f.d.Config.Account["claude"] = a
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "github_minter") || f.started() || f.records(t) != f.initial {
		t.Errorf("err %v, started %v", err, f.started())
	}
	if _, _, ok := m.File("/work/.playpen/runs/o/r/issue-11/tokens/model-api-anthropic-com"); ok {
		t.Error("the other token is there")
	}
}

// studio is a machine of real files and programs, in a directory of this one.
func (f *fixture) studio(t *testing.T) (m *logged, root string, here func() string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m = &logged{rex: f.rex.Client().On("shirka")}
	here = f.away(t, m, root)
	// Its own programs, whose environment this machine's is none of.
	host := f.box.host
	host.Env = append(slices.Clone(host.Env), "PATH="+os.Getenv("PATH"))
	m.Machine = machine.Local(host)
	return m, root, here
}

// The checkout is a clone of trunk alone with the forge's HTTPS URL and no login, and its wrapper hands
// the tokens to the harness and to nothing that stays. The next dispatch goes on there; the run's
// environment removes it all.
func TestAwayCheckoutAndWrapper(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, root, here := f.studio(t)
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "remote", "set-url", "origin", "https://dev:hunter2@github.com/o/r.git")
	// Not trunk's: it stays here.
	f.run(t, f.jjBin, "-R", f.jjRepo, "commit", "-m", "unpublished")
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "private", "-r", "@-")
	harness := filepath.Join(t.TempDir(), "claude")
	if err := exectest.WriteScript(harness, `echo "$PWD $CLAUDE_CODE_OAUTH_TOKEN $GH_TOKEN key=$ANTHROPIC_API_KEY $*"`+"\n"); err != nil {
		t.Fatal(err)
	}
	h := f.d.Config.Harness["glm"]
	h.Command = harness
	f.d.Config.Harness["glm"] = h

	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	r := f.rec(t, "r-11")
	ws, run := filepath.Join(root, "o", "r", "issue-11"), filepath.Join(root, ".runs", "o", "r", "issue-11")
	if r.WS != ws {
		t.Fatalf("ws %s", r.WS)
	}
	if url := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "config", "remote.origin.url")); url != "https://github.com/o/r.git" {
		t.Errorf("origin is %s", url)
	}
	if missing(filepath.Join(ws, "flake.nix")) || missing(filepath.Join(ws, ".jj")) || !missing(filepath.Join(ws, ".git", "trunk.bundle")) {
		t.Error("the checkout is not trunk's jj clone")
	}
	if log := f.run(t, f.gitBin, "-C", ws, "log", "--all", "--format=%s"); strings.Contains(log, "unpublished") {
		t.Errorf("more than trunk went there:\n%s", log)
	}
	f.holdsNoToken(t, here(), m.Ran())

	launch := func() string {
		cmd := exec.Command(filepath.Join(run, "launch"))
		cmd.Env = append(slices.Clone(f.toolchain), "PATH=/usr/bin:/bin", "ANTHROPIC_API_KEY=mine")
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	if got, want := launch(), ws+" "+modelToken+" "+githubToken+" key= --model opus --session-id "+r.Session+"\n"; got != want {
		t.Errorf("the harness started as %q, want %q", got, want)
	}
	if !missing(filepath.Join(run, "tokens")) {
		t.Error("the tokens are left")
	}
	if got := launch(); !strings.Contains(got, "worklog: refused: its tokens cannot be read") {
		t.Errorf("started with no tokens: %q", got)
	}

	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "remote", "set-url", "origin", "git@github.com:o/r.git")
	// Again: its report goes, origin's branches come, and the session is resumed.
	write(t, filepath.Join(ws, publish.ReportFile), "{}")
	writes := f.again(t, "More.")
	if !missing(filepath.Join(ws, publish.ReportFile)) || missing(filepath.Join(ws, OriginBundle)) {
		t.Error("the checkout is not readied for another run")
	}
	if b, err := os.ReadFile(filepath.Join(run, "launch")); err != nil || !strings.Contains(string(b), "'--resume' '"+r.Session+"'") {
		t.Errorf("wrapper %s, %v", b, err)
	}
	if !strings.Contains(writes, "-S shirka close ") {
		t.Errorf("the agent before keeps its tab:\n%s", writes)
	}
	f.holdsNoToken(t, here(), m.Ran())

	if left := f.box.Remove(PlacedOf(f.rec(t, "r-11"), ws)); len(left) != 0 {
		t.Errorf("left: %q", left)
	}
	if !missing(ws) || !missing(run) {
		t.Error("the run is still there")
	}
}

// A launch that fails leaves no token there.
func TestAwayLaunchFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, root, _ := f.studio(t)
	run := filepath.Join(root, ".runs", "o", "r", "issue-11")
	f.rex.Edit(func(s *rextest.State) {
		s.Exits = map[string]string{filepath.Join(run, "launch"): "worklog: refused: its harness is not on PATH"}
	})
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !errors.Is(err, environment.ErrRefused) || !strings.Contains(err.Error(), "its harness is not on PATH") {
		t.Errorf("err %v, want the wrapper's refusal", err)
	}
	if missing(filepath.Join(run, "launch")) || !missing(filepath.Join(run, "tokens")) {
		t.Error("the tokens are left, or no launch was made")
	}
	if f.records(t) != f.initial {
		t.Error("the record is claimed")
	}
}

// What cannot go to another machine is refused with why, by name, before anything is made there.
func TestAwayRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		spoil func(*fixture)
		want  string
	}{
		"antigravity": {func(f *fixture) {
			f.d.Config.Harness["glm"] = config.Harness{Kind: quota.KindAntigravity}
		}, "harness glm cannot run on another machine's bare host: one of kind antigravity gets its token from playpen's proxy"},
		"no minter": {func(f *fixture) {
			f.d.Config.Account["claude"] = config.Account{ModelMinter: []string{"mint"}}
		}, "account.claude needs both model_minter and github_minter"},
		"no directory": {func(f *fixture) {
			f.machine("shirka", func(m *config.Machine) { m.WorkspaceRoot = "" })
		}, "set machine.shirka.workspace_root"},
		"a host nobody asked for": {func(f *fixture) {
			p := f.d.Config.Projects.Repos["o/r"]
			p.Isolation = nil
			f.d.Config.Projects.Repos["o/r"] = p
		}, ErrElsewhere.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			m := machinetest.New(nil)
			m.Client = f.rex.Client().On("shirka")
			f.away(t, m, "/work")
			c.spoil(f)
			_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err == nil || !strings.Contains(err.Error(), c.want) || f.started() || len(m.Ran()) != 0 || f.records(t) != f.initial {
				t.Errorf("err %v, started %v, ran %v", err, f.started(), m.Ran())
			}
		})
	}
}

// Whose rex knows a run's pane is what its launch recorded, whatever the run has come to since: a responder
// that ended with nothing answered is still on the machine it was started on.
func TestPaneAway(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Machine: map[string]config.Machine{"ash": {}, "shirka": {Rex: "shirka"}}}
	for name, c := range map[string]struct {
		run  record.AgentRun
		want bool
	}{
		"there":                        {record.AgentRun{Pane: "w1/p1", PaneMachine: "shirka"}, true},
		"on a machine no longer there": {record.AgentRun{Pane: "w1/p1", PaneMachine: "gone"}, true},
		"here":                         {record.AgentRun{Pane: "w1/p1"}, false},
		"no pane":                      {record.AgentRun{}, false},
		"a responder that answered nothing": {record.AgentRun{Pane: "w1/p1", PaneMachine: "shirka", Stage: record.StagePublish, ReviewRound: 1,
			Recommendations: []publish.ReviewItem{{Round: 1}}}, true},
		"a reviewer": {record.AgentRun{Pane: "w1/p1", Phase: record.PhaseReview, Stage: record.StageReview, ReviewRound: 1}, false},
	} {
		c.run.WS, c.run.Machine = "/ws/o/r/issue-1", "shirka"
		if got := PaneAway(cfg, &record.Record{AgentRun: c.run}); got != c.want {
			t.Errorf("%s: away %v", name, got)
		}
	}
}

// A project whose runs work on another machine's host alone may have a rework and a review stage: its
// configuration loads, and a run is claimed owing its review, by an agent asked for its lessons.
func TestAwayStagesFromALoadedConfig(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, root, _ := f.studio(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	write(t, file, `[harness.glm]
kind = "claude"
args = ["--model", "opus"]
[account.claude]
model_minter = ["`+f.d.Config.Account["claude"].ModelMinter[0]+`", "model"]
github_minter = ["`+f.d.Config.Account["claude"].GitHubMinter[0]+`", "gh"]
[[model]]
name = "large"
channels = [{ harness = "glm" }]
[tier_minimum]
default = "large"
[machine.ash]
capabilities = ["macos", "playpen", "host"]
[machine.shirka]
rex = "shirka"
workspace_root = "`+root+`"
capabilities = ["linux", "nix", "host"]
[projects."o/r"]
path = "`+f.jjRepo+`"
pool = ["shirka"]
isolation = ["host"]
stages = { rework = {}, review = {} }
`)
	cfg, err := config.Load(config.Options{Home: t.TempDir(), Config: file})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dispatch.WorkspaceRoot, cfg.Playpen = f.root, f.d.Config.Playpen
	f.d.Config = cfg
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	r := f.rec(t, "r-11")
	if r.Machine != "shirka" || r.PaneMachine != "shirka" || !r.ReviewOwed || !Published(cfg, r) {
		t.Errorf("record on %q, its pane on %q, review owed %v", r.Machine, r.PaneMachine, r.ReviewOwed)
	}
	if !strings.Contains(f.rex.Writes(), publish.LessonsFormat()) {
		t.Errorf("the agent is not told of the rework:\n%s", f.rex.Writes())
	}
	if len(m.Ran()) == 0 {
		t.Error("nothing was made there")
	}
}

// A record whose run is on another machine's bare host is not dispatched there again once its project has an
// identity: the refusal says how it goes on, and it does, in the same checkout, once a playpen may take it.
func TestAwayBareRunOfAnIdentity(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, _ = f.boxedAway(t, "/work/runs")
	f.isolated([]string{"shirka"}, config.KindHost)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	was := f.rec(t, "r-11")
	f.identified(t)
	f.rex.ClearCalls()
	before := f.records(t)
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), `its checkout is on machine "shirka", and it goes on there once that machine offers "playpen"`) ||
		strings.Contains(err.Error(), "dispatch it in") || f.records(t) != before || f.rex.Writes() != "" {
		t.Errorf("err %v, want the way out:\n%s", err, f.rex.Writes())
	}
	f.isolated([]string{"shirka"}, config.KindPlaypen, config.KindHost)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); was.Environment != environment.None || r.Environment != environment.BySandbox || r.WS != was.WS || r.Machine != "shirka" {
		t.Errorf("from %q to %q, in %s on %q", was.Environment, r.Environment, r.WS, r.Machine)
	}
}

// A later stage goes where the run's checkout is: a response and a send-back into it, a rework into a
// second one made on the same machine. A reviewer alone works here, on the copy it is given, once the
// worker's tab is closed there.
func TestAwayLaterStages(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, root, here := f.studio(t)
	run := filepath.Join(root, ".runs", "o", "r", "issue-11")
	f.rex.Edit(func(s *rextest.State) {
		s.Execs[filepath.Join(run+reworkSuffix, "launch")] = "claude"
		s.Apps = map[string]string{"playpen": "claude-code", f.d.Config.Playpen.Command: "claude-code"}
	})
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	rec := f.rec(t, "r-11")
	files := map[string][]byte{publish.ReportDir + "/asked.json": []byte("asked")}
	// next is what the stage start wrote into rex, of which every tab is on the machine, or none is.
	next := func(name string, there bool, start func() error) {
		t.Helper()
		f.rex.ClearCalls()
		if err := start(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		opened := 0
		for _, c := range f.rex.Calls() {
			if strings.Contains(c, "window new ") {
				opened++
				if strings.HasPrefix(c, "-S shirka ") != there {
					t.Errorf("%s: opened by %q", name, c)
				}
			}
		}
		if opened != 1 {
			t.Errorf("%s: %d tabs opened", name, opened)
		}
		f.holdsNoToken(t, here(), m.Ran())
	}

	tree := filepath.Join(t.TempDir(), "o", "r", "issue-11")
	write(t, filepath.Join(tree, "a.txt"), "a\n")
	var reviewer string
	next("review", false, func() (err error) {
		reviewer, err = f.d.Review(t.Context(), ReviewRun{ID: "r-11", Repo: "o/r", WS: rec.WS, Tree: tree, Environment: rec.Environment,
			Machine: "shirka", Pane: rec.Pane, PaneMachine: rec.PaneMachine, Prompt: "Judge it.", Diff: []byte("the diff\n")})
		return err
	})
	if !slices.ContainsFunc(f.rex.Calls(), func(c string) bool { return strings.HasPrefix(c, "-S shirka close ") }) {
		t.Errorf("the worker keeps its tab:\n%s", f.rex.Writes())
	}

	var responder Started
	next("response", true, func() (err error) {
		responder, err = f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: rec.WS, Environment: rec.Environment, Machine: "shirka",
			Pane: reviewer, Prompt: "Answer.", Files: files})
		return err
	})
	if b, err := os.ReadFile(filepath.Join(rec.WS, publish.ReportDir, "asked.json")); err != nil || string(b) != "asked" {
		t.Errorf("its file: %q, %v", b, err)
	}

	rec.SetPane(responder.Pane, responder.PaneMachine)
	var second Started
	next("rework", true, func() (err error) {
		second, err = f.d.Rework(t.Context(), ReworkRun{Record: rec, Repo: "o/r", Files: files, About: about})
		return err
	})
	if responder.PaneMachine != "shirka" || second.PaneMachine != "shirka" {
		t.Errorf("panes on %q and %q", responder.PaneMachine, second.PaneMachine)
	}
	if second.Workspace != rec.WS+reworkSuffix || missing(filepath.Join(second.Workspace, ".jj")) || missing(rec.WS) {
		t.Errorf("reworked in %s", second.Workspace)
	}

	f.set(t, "r-11", func(r *record.Record) {
		r.SetPane(responder.Pane, responder.PaneMachine)
		r.State, r.Phase, r.Gate = note.Waiting, record.PhaseRefused, publish.GateSize
		r.Summary = record.RefusedPrefix + " size: too many files"
	})
	next("send back", true, func() error { _, err := f.d.SendBack(t.Context(), date, "r-11"); return err })
	if r := f.rec(t, "r-11"); r.WS != rec.WS || r.Machine != "shirka" || r.State != note.InProgress {
		t.Errorf("sent back: %s in %s on %q", r.State, r.WS, r.Machine)
	}
}

// A later stage, which goes on where its run is, starts on no harness that its machine has lost since: another
// that it has will do, for a response, a rework and a run the publisher sends back.
func TestAwayStagesPassOverALostHarness(t *testing.T) {
	t.Parallel()
	stages := map[string]func(*fixture, *record.Record) (string, error){
		"response": func(f *fixture, r *record.Record) (string, error) {
			got, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: r.WS, Environment: r.Environment, Machine: "shirka",
				Pane: r.Pane, PaneMachine: r.PaneMachine, Prompt: "Answer."})
			return got.Harness, err
		},
		"rework": func(f *fixture, r *record.Record) (string, error) {
			got, err := f.d.Rework(t.Context(), ReworkRun{Record: r, Repo: "o/r", About: about})
			return got.Harness, err
		},
		"rebase": func(f *fixture, r *record.Record) (string, error) {
			write(t, filepath.Join(r.WS, publish.ReportFile), "{}")
			f.set(t, "r-11", func(r *record.Record) { r.Phase, r.Report = record.PhaseAwaiting, "beef" })
			got, err := f.d.SendBackConflict(t.Context(), date, conflictRun("abcdef"))
			return got.Harness, err
		},
	}
	for name, start := range stages {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			_, root, _ := f.studio(t)
			f.rex.Edit(func(s *rextest.State) {
				s.Execs[filepath.Join(root, ".runs/o/r/issue-11"+reworkSuffix, "launch")] = "claude"
			})
			lost, other := f.d.Config.Harness["glm"], f.d.Config.Harness["glm"]
			lost.Command, other.Command = filepath.Join(root, "lost"), filepath.Join(root, "other")
			for _, program := range []string{lost.Command, other.Command} {
				if err := exectest.WriteScript(program, "exit 0\n"); err != nil {
					t.Fatal(err)
				}
			}
			f.d.Config.Harness = map[string]config.Harness{"glm": lost, "other": other}
			f.d.Config.Models = []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "glm"}, {Harness: "other"}}}}
			f.d.Config.TierMinimum = map[string]string{config.DefaultTier: "m"}
			f.machine("shirka", func(m *config.Machine) { m.Capabilities = append(m.Capabilities, "glm", "other") })
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			rec := f.rec(t, "r-11")
			if rec.Harness != "glm" {
				t.Fatalf("begun on %q", rec.Harness)
			}
			if err := os.Remove(lost.Command); err != nil {
				t.Fatal(err)
			}
			if on, err := start(f, rec); err != nil || on != "other" {
				t.Errorf("on %q: %v", on, err)
			}
		})
	}
}

// A run on another machine that conflicts with trunk goes back as one here does: its report is out of the
// way there when its worker is told, and is there to try again from when it is not told.
func TestAwaySendBackConflict(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]bool{"told": false, "not told": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			m, _, here := f.studio(t)
			first, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatal(err)
			}
			// It goes on with its run, so its machine's cap, reached meanwhile, does not hold it back.
			shirka := f.d.Config.Machine["shirka"]
			shirka.Max = 1
			f.d.Config.Machine["shirka"] = shirka
			f.set(t, "r-12", func(r *record.Record) {
				r.State, r.Phase, r.Machine = note.InProgress, record.PhaseWorking, "shirka"
				r.WS, r.Pane, r.PaneMachine, r.Environment = first.Workspace+"2", "w9/p9", "shirka", environment.None
			})
			report := filepath.Join(first.Workspace, publish.ReportFile)
			write(t, report, `{"mine":1}`)
			f.set(t, "r-11", func(r *record.Record) { r.Phase, r.Report, r.ConflictRound = record.PhaseAwaiting, "beef", 1 })
			before := f.rec(t, "r-11")
			if fails {
				f.rex.Edit(func(s *rextest.State) { s.Fail = map[string]string{"prompt": ""} })
			}
			_, err = f.d.SendBackConflict(t.Context(), date, conflictRun("abcdef"))
			left, gerr := filepath.Glob(report + "*")
			if gerr != nil {
				t.Fatal(gerr)
			}
			r := f.rec(t, "r-11")
			f.holdsNoToken(t, here(), m.Ran())
			if fails {
				b, rerr := os.ReadFile(report)
				if err == nil || !slices.Equal(left, []string{report}) || rerr != nil || string(b) != `{"mine":1}` || !reflect.DeepEqual(r.AgentRun, before.AgentRun) {
					t.Errorf("err %v, reports %q, %q, record %+v", err, left, b, r)
				}
				return
			}
			if err != nil || len(left) != 0 || r.ConflictRound != 2 || r.Report != "" || r.Machine != "shirka" || r.PaneMachine != "shirka" {
				t.Errorf("err %v, reports %q, record %+v", err, left, r)
			}
			if missing(filepath.Join(first.Workspace, publish.RefusalFile)) || !strings.Contains(f.rex.Writes(), "abcdef") {
				t.Error("the worker is not told what conflicts")
			}
		})
	}
}

// cuts is a machine that, from a command stops names on, answers as fails does until it is up again.
type cuts struct {
	*logged
	stops  func(machine.Command) bool
	fails  func(context.Context) error
	sticks bool // every command after fails too

	mu   sync.Mutex
	down bool
}

func (c *cuts) Run(ctx context.Context, cmd machine.Command) ([]byte, error) {
	c.mu.Lock()
	stop := c.down || c.stops != nil && c.stops(cmd)
	c.down = stop && c.sticks
	c.mu.Unlock()
	if stop {
		return nil, c.fails(ctx)
	}
	return c.logged.Run(ctx, cmd)
}

func (c *cuts) up() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down, c.stops = false, nil
}

// says matches a command that has every one of args.
func says(args ...string) func(machine.Command) bool {
	return func(c machine.Command) bool {
		return !slices.ContainsFunc(args, func(a string) bool { return !slices.Contains(c.Args, a) })
	}
}

// A machine that goes away while the checkout is made, so that nothing can be removed there either, leaves
// none where the run's is looked for: the next dispatch makes it anew, whole.
func TestAwayCloneCutOff(t *testing.T) {
	t.Parallel()
	for name, stops := range map[string]func(machine.Command) bool{
		"before its history": says("fetch"),
		"before its files":   says("checkout"),
		"before its place":   says(machine.RenameScript),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			m, root, _ := f.studio(t)
			c := &cuts{logged: m, stops: stops, sticks: true, fails: func(context.Context) error { return machine.ErrNotReachable }}
			f.d.Machines["shirka"] = c
			ws := filepath.Join(root, "o", "r", "issue-11")
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); !errors.Is(err, machine.ErrNotReachable) {
				t.Fatalf("err %v", err)
			}
			if !missing(ws) || f.records(t) != f.initial {
				t.Error("a half-made checkout is where the run's would be, or the record is claimed")
			}
			c.up()
			res, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil || res.Reused {
				t.Fatalf("again: reused %v, %v", res.Reused, err)
			}
			if missing(filepath.Join(ws, "flake.nix")) || missing(filepath.Join(ws, ".jj")) {
				t.Error("the checkout is not whole")
			}
		})
	}
}

// A machine that hangs midway holds a later stage, which runs under the run lock, for a while and no
// longer, whatever it hangs at.
func TestAwayStageHangs(t *testing.T) {
	t.Parallel()
	hangs := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	response := func(t *testing.T, f *fixture, r *record.Record) error {
		_, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: r.WS, Environment: r.Environment, Machine: "shirka",
			Pane: r.Pane, PaneMachine: r.PaneMachine, Prompt: "Answer.", Files: map[string][]byte{publish.ReportDir + "/asked.json": nil}})
		return err
	}
	rework := func(t *testing.T, f *fixture, r *record.Record) error {
		_, err := f.d.Rework(t.Context(), ReworkRun{Record: r, Repo: "o/r", About: about})
		return err
	}
	rebase := func(t *testing.T, f *fixture, r *record.Record) error {
		write(t, filepath.Join(r.WS, publish.ReportFile), "{}")
		f.set(t, "r-11", func(r *record.Record) { r.Phase, r.Report = record.PhaseAwaiting, "beef" })
		_, err := f.d.SendBackConflict(t.Context(), date, conflictRun("abcdef"))
		return err
	}
	for name, c := range map[string]struct {
		stops func(machine.Command) bool
		rex   string // the call of its rex that hangs
		start func(*testing.T, *fixture, *record.Record) error
	}{
		"response, the look": {says(machine.LookScript), "", response},
		"response, its tab":  {nil, "window new", response},
		"rework, the clone":  {says("fetch"), "", rework},
		"rebase, origin's history": {func(c machine.Command) bool {
			return c.Program == "rm" && strings.HasSuffix(c.Args[len(c.Args)-1], OriginBundle)
		}, "", rebase},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			m, _, _ := f.studio(t)
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			rec := f.rec(t, "r-11")
			if c.stops != nil {
				f.d.Machines["shirka"] = &cuts{logged: m, stops: c.stops, fails: hangs}
			}
			if run := m.rex.Run; c.rex != "" {
				m.rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
					if strings.Contains(strings.Join(args, " "), c.rex) {
						return nil, hangs(ctx)
					}
					return run(ctx, args...)
				}
			}
			f.d.wait = 5 * time.Second // long enough for each thing before the one it hangs at
			err := c.start(t, f, rec)
			if !errors.Is(err, machine.ErrNotReachable) || !strings.Contains(err.Error(), "machine shirka: not reachable: it did not finish within 5s") {
				t.Errorf("err %v", err)
			}
		})
	}
}

// TestFirstDispatchLeavesOnlyRunTab verifies that when a run creates a project's workspace, on
// another machine or on this one, the workspace holds only the run's tab (no bare shell tab),
// closing that tab leaves no bare shell behind, and a workspace that already existed keeps all of
// its tabs untouched.
func TestFirstDispatchLeavesOnlyRunTab(t *testing.T) {
	t.Parallel()
	workspaceTabs := func(t *testing.T, f *fixture, wsID string) []string {
		t.Helper()
		panes, err := f.rex.Client().PaneList(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var tabs []string
		for _, p := range panes {
			if p.Workspace == wsID && !slices.Contains(tabs, p.Tab) {
				tabs = append(tabs, p.Tab)
			}
		}
		return tabs
	}

	for _, away := range []bool{true, false} {
		place := "this machine"
		if away {
			place = "another machine"
		}
		t.Run(place+"/no workspace yet", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if away {
				f.studio(t)
			}
			f.rex.Edit(func(s *rextest.State) { s.Sessions = nil })
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			r := f.rec(t, "r-11")
			wsID, _, _ := strings.Cut(r.Pane, "/")
			got := workspaceTabs(t, f, wsID)
			p, err := f.rex.Client().PaneGet(t.Context(), r.Pane)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, []string{p.Tab}) {
				t.Fatalf("tabs in new workspace %s = %q, want only agent tab [%s]\nwrites:\n%s", wsID, got, p.Tab, f.rex.Writes())
			}

			// Closing the run's tab leaves the workspace empty (no bare shell behind).
			c := f.rex.Client()
			if away {
				c = c.On("shirka")
			}
			closed, err := CloseTab(t.Context(), c, c.AgentList, r.Pane, r.WS)
			if err != nil || closed != p.Tab {
				t.Fatalf("CloseTab = %q, %v; want %s", closed, err, p.Tab)
			}
			if after := workspaceTabs(t, f, wsID); len(after) != 0 {
				t.Errorf("tabs after closing the only run tab = %q, want none", after)
			}
			// A subsequent dispatch reuses the empty workspace and again leaves only the run's tab.
			f.set(t, "r-11", func(rec *record.Record) { rec.State, rec.Summary = note.Waiting, "stuck: retry" })
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			r2 := f.rec(t, "r-11")
			p2, err := f.rex.Client().PaneGet(t.Context(), r2.Pane)
			if err != nil {
				t.Fatal(err)
			}
			if p2.Workspace != wsID {
				t.Errorf("second dispatch workspace = %s, want reused %s", p2.Workspace, wsID)
			}
			if got2 := workspaceTabs(t, f, wsID); !slices.Equal(got2, []string{p2.Tab}) {
				t.Errorf("tabs after second dispatch = %q, want [%s]", got2, p2.Tab)
			}
		})

		t.Run(place+"/existing workspace keeps its tabs", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if away {
				f.studio(t)
			}
			f.rex.Edit(func(s *rextest.State) {
				s.Sessions = nil
				s.Workspace("w1", "r")
				s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Cwd: "/home/dev"})
				s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2", Cwd: "/home/dev/other"})
			})
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			r := f.rec(t, "r-11")
			p, err := f.rex.Client().PaneGet(t.Context(), r.Pane)
			if err != nil {
				t.Fatal(err)
			}
			got := workspaceTabs(t, f, "w1")
			want := []string{"w1/t1", "w1/t2", p.Tab}
			if !slices.Equal(got, want) {
				t.Errorf("tabs in existing workspace = %q, want %q\nwrites:\n%s", got, want, f.rex.Writes())
			}
		})
	}
}
