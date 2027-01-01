package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// awayOn is the environment of the runs on m, their checkouts in root, with git and its environment here.
func awayOn(t *testing.T, m machine.Machine, root string) away {
	t.Helper()
	env := append(exectest.VCSEnv(t), "PATH="+os.Getenv("PATH"))
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	return away{cfg: config.Config{Machine: map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: root}}},
		name: "shirka", m: m, host: hosttools.Tools{Env: env, Git: hosttools.Program(git, env)}, temp: t.TempDir()}
}

func runAt(path string) environment.Checkout {
	return environment.Checkout{Repo: "o/r", Name: "issue-1", Path: path}
}

// Nothing is deleted but a run's own checkout and directory, by paths in the machine's directory, and
// through no link: any other is refused and the machine left as it is.
func TestAwayRemoveChecksThePath(t *testing.T) {
	t.Parallel()
	m := machinetest.New(nil)
	a := awayOn(t, m, "/work")
	for name, c := range map[string]environment.Checkout{
		"outside":              runAt("/home/dev/o/r/issue-1"),
		"beside":               runAt("/workshop/o/r/issue-1"),
		"up and out":           runAt("/work/../o/r/issue-1"),
		"the directory itself": runAt("/work"),
		"another run's":        runAt("/work/o/r/issue-2"),
		"nowhere":              runAt(""),
		"a name that goes up":  {Repo: "o/r", Name: "..", Path: "/work/o"},
		"the runs' own":        {Repo: ".runs/o", Name: "r", Path: "/work/.runs/o/r"},
		"a repo that goes up":  {Repo: "o/..", Name: "issue-1", Path: "/work/issue-1"},
		"a repo that stays":    {Repo: "o/.", Name: "issue-1", Path: "/work/o/issue-1"},
		"no repo":              {Repo: "o", Name: "issue-1", Path: "/work/o/issue-1"},
	} {
		if left := a.Remove(c); len(left) != 1 || len(m.Ran()) != 0 {
			t.Errorf("%s: left %q, ran %v", name, left, m.Ran())
		}
	}
	// Only an owner's name could be the runs' own directory: a repo's may start with a dot.
	dotted := environment.Checkout{Repo: "o/.github", Name: "issue-1", Path: "/work/o/.github/issue-1"}
	m.Mkdir(dotted.Path)
	m.Mkdir("/work/.runs/o/.github/issue-1")
	if names, err := RunNames(a.cfg, "shirka", dotted); err != nil || !slices.Equal(names, []string{".runs", "o", ".github", "issue-1"}) {
		t.Errorf("the run's directory %q, %v", names, err)
	}
	if left := a.Remove(dotted); len(left) != 0 {
		t.Errorf("a repo with a dot: left %q", left)
	}
	if found, err := machine.Look(t.Context(), m, dotted.Path, "/work/.runs/o/.github/issue-1"); err != nil || found[0].Exists() || found[1].Exists() {
		t.Errorf("a repo with a dot: %+v, %v", found, err)
	}
	m = machinetest.New(nil)
	a.m = m
	a.cfg.Machine = map[string]config.Machine{"shirka": {Rex: "shirka"}}
	if left := a.Remove(runAt("/o/r/issue-1")); len(left) != 1 || !strings.Contains(left[0], "workspace_root is not set") || len(m.Ran()) != 0 {
		t.Errorf("with no directory: left %q, ran %v", left, m.Ran())
	}

	for _, link := range []string{"o", ".runs/o/r"} {
		m, root, a := awayHere(t)
		_ = m
		home := t.TempDir()
		kept := filepath.Join(home, "r", "issue-1", "kept")
		if link != "o" {
			kept = filepath.Join(home, "issue-1", "kept")
		}
		at := filepath.Join(root, link)
		if err := errors.Join(os.MkdirAll(filepath.Dir(kept), 0o755), os.WriteFile(kept, nil, 0o644),
			os.MkdirAll(filepath.Dir(at), 0o755), os.Symlink(home, at)); err != nil {
			t.Fatal(err)
		}
		if left := a.Remove(runAt(filepath.Join(root, "o", "r", "issue-1"))); len(left) != 1 || !strings.Contains(left[0], "is a link") {
			t.Errorf("%s a link: left %q", link, left)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s a link: deleted through it: %v", link, err)
		}
	}
}

// awayHere is awayOn a machine of real files and programs, in a directory of this one.
func awayHere(t *testing.T) (m machine.Machine, root string, a away) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a = awayOn(t, nil, root)
	a.m = machine.Local(a.host)
	return a.m, root, a
}

// The run's branches come back in a bundle that leaves out what is known here, a branch at a known commit
// among them, and nothing the agent put in its repository, or in the user's git configuration, is run.
func TestAwayCollect(t *testing.T) {
	t.Parallel()
	_, root, a := awayHere(t)
	ws, ran := filepath.Join(root, "o", "r", "issue-1"), filepath.Join(t.TempDir(), "ran")
	git := func(args ...string) string {
		t.Helper()
		out, err := a.host.Git(t.Context(), "", args...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	project := filepath.Join(t.TempDir(), "project")
	git("init", "-b", "main", project)
	git("-C", project, "commit", "--allow-empty", "-m", "trunk")
	trunk := git("-C", project, "rev-parse", "HEAD")
	git("clone", project, ws)
	git("-C", ws, "update-ref", TrunkRef, trunk)
	git("-C", ws, "commit", "--allow-empty", "-m", "feat")
	git("-C", ws, "branch", "feat")
	git("-C", ws, "branch", "still", trunk)
	feat := git("-C", ws, "rev-parse", "HEAD")

	evil := filepath.Join(t.TempDir(), "evil")
	if err := exectest.WriteScript(evil, "echo $0 >>"+ran+"\nexit 1\n"); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{{"core.fsmonitor", evil}, {"core.hooksPath", filepath.Dir(evil)}, {"uploadpack.packObjectsHook", evil}, {"core.sshCommand", evil}} {
		git("-C", ws, "config", kv[0], kv[1])
	}
	for _, hook := range []string{"post-checkout", "reference-transaction", "pre-push"} {
		if err := exectest.WriteScript(filepath.Join(ws, ".git", "hooks", hook), "echo $0 >>"+ran+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	// The user's, which an agent with no boundary can write too.
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config"), []byte("[core]\n\thooksPath = "+filepath.Dir(evil)+"\n\tfsmonitor = "+evil+
		"\n[uploadpack]\n\tpackObjectsHook = "+evil+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	there := a.host
	there.Env = append(slices.DeleteFunc(slices.Clone(there.Env), func(e string) bool { return strings.HasPrefix(e, "GIT_CONFIG_GLOBAL=") }),
		"GIT_CONFIG_GLOBAL="+filepath.Join(home, "config"))
	log := &keeps{Machine: machine.Local(there)}
	a.m = log

	run := a.Collect(runAt(ws))
	if store, err := run.Store(t.Context()); err != nil || store != environment.Own {
		t.Errorf("store %v, %v", store, err)
	}
	if names, err := run.Branches(t.Context()); err != nil || !slices.Equal(names, []string{"feat", "main", "still"}) {
		t.Errorf("branches %q, %v", names, err)
	}
	if err := run.Fetch(t.Context(), filepath.Join(project, ".git"), "+refs/heads/*:refs/heads/qm/*"); err != nil {
		t.Fatal(err)
	}
	if got := git("-C", project, "rev-parse", "refs/heads/qm/feat", "refs/heads/qm/still"); got != feat+"\n"+trunk {
		t.Errorf("fetched %q", got)
	}
	if !slices.ContainsFunc(log.ran, func(c machine.Command) bool { return slices.Contains(c.Args, "^"+trunk) }) {
		t.Error("the bundle has the history known here too")
	}
	// Again, when all of it is here.
	if err := run.Fetch(t.Context(), filepath.Join(project, ".git"), "+refs/heads/*:refs/heads/qm/*"); err != nil {
		t.Error(err)
	}
	if b, err := os.ReadFile(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the agent's programs ran: %s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".runs", "o", "r", "issue-1", "*")); len(left) != 0 {
		t.Errorf("left there: %q", left)
	}
	if left, _ := os.ReadDir(a.temp); len(left) != 0 {
		t.Errorf("left here: %v", left)
	}
}

// keeps is a machine that keeps the commands run on it.
type keeps struct {
	machine.Machine
	ran []machine.Command
}

func (k *keeps) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	k.ran = append(k.ran, c)
	return k.Machine.Run(ctx, c)
}

// A report on another machine is held to the rules of one here.
func TestAwayReport(t *testing.T) {
	t.Parallel()
	dir := func(ws string) string { return filepath.Join(ws, publish.ReportDir) }
	for name, c := range map[string]struct {
		make func(ws string) error
		want error
	}{
		"none": {func(string) error { return nil }, fs.ErrNotExist},
		"a file": {func(ws string) error {
			return errors.Join(os.Mkdir(dir(ws), 0o755), os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte("{}"), 0o644))
		}, nil},
		"too large": {func(ws string) error {
			return errors.Join(os.Mkdir(dir(ws), 0o755), os.WriteFile(filepath.Join(ws, publish.ReportFile), make([]byte, 101), 0o644))
		}, environment.TooLarge},
		"a directory": {func(ws string) error { return os.MkdirAll(filepath.Join(ws, publish.ReportFile), 0o755) }, environment.NotRegular},
		"a link": {func(ws string) error {
			return errors.Join(os.Mkdir(dir(ws), 0o755), os.Symlink("/etc/hosts", filepath.Join(ws, publish.ReportFile)))
		}, environment.Symlink},
		"through a link": {func(ws string) error { return os.Symlink(t.TempDir(), dir(ws)) }, environment.Symlink},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, root, a := awayHere(t)
			ws := filepath.Join(root, "o", "r", "issue-1")
			if err := errors.Join(os.MkdirAll(ws, 0o755), c.make(ws)); err != nil {
				t.Fatal(err)
			}
			b, err := a.Collect(runAt(ws)).File(t.Context(), environment.Report, 100)
			if !errors.Is(err, c.want) || c.want == nil && string(b) != "{}" {
				t.Errorf("%q, %v; want %v", b, err, c.want)
			}
		})
	}
}

// A minter gets the route on its standard input. One that fails, or gives no token, is named, and nothing
// it wrote is said.
func TestMint(t *testing.T) {
	t.Parallel()
	const secret = "s3cret"
	for name, c := range map[string]struct{ body, want string }{
		"a token":     {`read -r in; case "$in" in *'"host":"api.example","path_prefix":"/v1"'*) echo '{"token":"` + secret + `","expires_at":"2999-01-01T00:00:00Z"}' ;; esac`, ""},
		"fails":       {"echo " + secret + "; echo " + secret + " >&2; exit 3", "it exited with status 3"},
		"no JSON":     {"echo " + secret, `it wrote no {"token", "expires_at"}`},
		"no expiry":   {`echo '{"token":"` + secret + `"}'`, `it wrote no {"token", "expires_at"}`},
		"expired":     {`echo '{"token":"` + secret + `","expires_at":"2001-01-01T00:00:00Z"}'`, "has expired"},
		"two lines":   {`printf '%s' '{"token":"` + secret + `\n` + secret + `","expires_at":"2999-01-01T00:00:00Z"}'`, "holds what no token does"},
		"no token":    {`echo '{"token":"","expires_at":"2999-01-01T00:00:00Z"}'`, "is empty"},
		"no such one": {"", "does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			at := filepath.Join(t.TempDir(), "mint")
			if c.body != "" {
				if err := exectest.WriteScript(at, c.body+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			token, err := mint(t.Context(), "model_minter", "", []string{at}, tools().Env, "api.example", "/v1")
			if c.want == "" {
				if err != nil || token.Token != secret || token.Expires.Year() != 2999 || token.Minted.IsZero() {
					t.Errorf("%q, %v", token, err)
				}
				return
			}
			if token.Token != "" || err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "model_minter") || strings.Contains(err.Error(), secret) {
				t.Errorf("%q, %v; want %q", token, err, c.want)
			}
		})
	}
}

// stuck is a machine that answers until the command stops names, and then no more.
type stuck struct {
	machine.Machine
	stops func(machine.Command) bool
}

func (s *stuck) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	if s.stops(c) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Machine.Run(ctx, c)
}

// A machine that stops answering midway holds nothing for long: each thing asked of it ends, by itself, as
// one of a machine that is not reachable. A caller that gives up first is told of that alone.
func TestAwayHangs(t *testing.T) {
	t.Parallel()
	m, root, a := awayHere(t)
	ws := filepath.Join(root, "o", "r", "issue-1")
	git := func(args ...string) {
		t.Helper()
		if _, err := a.host.Git(t.Context(), "", args...); err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
	}
	project := filepath.Join(t.TempDir(), "project")
	git("init", "-b", "main", project)
	git("-C", project, "commit", "--allow-empty", "-m", "trunk")
	git("clone", project, ws)
	git("-C", ws, "commit", "--allow-empty", "-m", "feat")

	on := func(args ...string) func(machine.Command) bool {
		return func(c machine.Command) bool {
			return !slices.ContainsFunc(args, func(arg string) bool { return !slices.Contains(c.Args, arg) })
		}
	}
	mint := filepath.Join(t.TempDir(), "mint")
	if err := exectest.WriteScript(mint, `echo '{"token":"t","expires_at":"2999-01-01T00:00:00Z"}'`+"\n"); err != nil {
		t.Fatal(err)
	}
	a.cfg.Harness = map[string]config.Harness{"h": {Kind: quota.KindClaude}}
	a.cfg.Account = map[string]config.Account{"claude": {ModelMinter: []string{mint}, GitHubMinter: []string{mint}}}
	fetch := func(ctx context.Context, a away) error {
		return a.Collect(runAt(ws)).Fetch(ctx, filepath.Join(project, ".git"), "+refs/heads/*:refs/heads/qm/*")
	}
	removal := func(_ context.Context, a away) error {
		if left := a.Remove(runAt(ws)); len(left) > 0 {
			return errors.New(left[0])
		}
		return nil
	}
	for name, c := range map[string]struct {
		stops func(machine.Command) bool
		do    func(context.Context, away) error
	}{
		"the look":            {on(), func(ctx context.Context, a away) error { _, err := a.Collect(runAt(ws)).Store(ctx); return err }},
		"the refs":            {on("ls-remote"), func(ctx context.Context, a away) error { _, err := a.Collect(runAt(ws)).Branches(ctx); return err }},
		"the refs of a fetch": {on("ls-remote"), fetch},
		"the bundle":          {on("bundle", "create"), fetch},
		"the report": {on(), func(ctx context.Context, a away) error {
			_, err := a.Collect(runAt(ws)).File(ctx, environment.Report, 100)
			return err
		}},
		"the launch": {on(runsDir), func(ctx context.Context, a away) error {
			_, err := a.Prepare(ctx, environment.Run{Checkout: runAt(ws), Harness: "h"})
			return err
		}},
		"the removal": {on(), removal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := a
			// Long enough for what comes before the command it stops at.
			a.m, a.wait = &stuck{m, c.stops}, 3*time.Second
			err := c.do(t.Context(), a)
			if err == nil || !strings.Contains(err.Error(), "machine shirka: not reachable: it did not finish within 3s") {
				t.Errorf("err %v", err)
			}
			if name == "the removal" { // its caller's context is not asked
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := c.do(ctx, a); !errors.Is(err, context.Canceled) || errors.Is(err, machine.ErrNotReachable) {
				t.Errorf("given up on: %v", err)
			}
		})
	}
	if _, err := os.Stat(ws); err != nil {
		t.Errorf("the checkout: %v", err)
	}
}

// Preflight of a bare-host launch on another machine fails when the token wrapper's interpreter
// (/bin/sh) does not resolve there, naming both the script and the path, and passes when it does.
func TestAwayPreflightShell(t *testing.T) {
	t.Parallel()
	mint := filepath.Join(t.TempDir(), "mint")
	if err := exectest.WriteScript(mint, "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	makeAway := func(m *machinetest.Fake) away {
		a := awayOn(t, m, "/work")
		a.cfg.Harness = map[string]config.Harness{"h": {Kind: quota.KindClaude}}
		a.cfg.Account = map[string]config.Account{"claude": {ModelMinter: []string{mint}, GitHubMinter: []string{mint}}}
		return a
	}

	// Missing /bin/sh fails, naming the token wrapper and /bin/sh.
	m := machinetest.New(nil)
	r := makeAway(m).Preflight(t.Context(), "h")[0]
	if len(r.Failures) != 1 || !strings.Contains(r.Failures[0], launchFile) || !strings.Contains(r.Failures[0], "/bin/sh") {
		t.Errorf("missing /bin/sh: failures %q", r.Failures)
	}

	// Dangling /bin/sh symlink also fails.
	symlinkThere(t, m, "/nix/store/bbb-bash/bin/sh", "/bin/sh")
	r = makeAway(m).Preflight(t.Context(), "h")[0]
	if len(r.Failures) != 1 || !strings.Contains(r.Failures[0], launchFile) || !strings.Contains(r.Failures[0], "/bin/sh") {
		t.Errorf("dangling /bin/sh: failures %q", r.Failures)
	}

	// Once the target exists and is executable, preflight passes.
	putThere(t, m, "/nix/store/bbb-bash/bin/sh", "\x7fELF")
	r = makeAway(m).Preflight(t.Context(), "h")[0]
	if len(r.Failures) != 0 || len(r.Warnings) != 0 {
		t.Errorf("resolved /bin/sh: %+v", r)
	}
}
