package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// Removing a run removes its directory, with its policy, its GC root and its reviewer's directory,
// and its agy profile's trust in the checkout; another run's stays. The worker's $TMPDIR is not
// among them: it is playpen's run scratch, which playpen removes (TestPolicyLeavesTMPDIRToPlaypen).
func TestEnvironmentRemove(t *testing.T) {
	t.Parallel()
	dir, agents := t.TempDir(), t.TempDir()
	env := New(config.Config{}, hosttools.Tools{}, Paths{Dir: dir, Agents: agents})
	run := environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}
	other := environment.Checkout{Repo: "o/r", Name: "issue-10", Path: "/ws/o/r/issue-10"}
	for _, c := range []environment.Checkout{run, other} {
		file := filepath.Join(ReviewDir(dir, c.Repo, c.Name), publish.RecommendationsFile)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeT(t, file, "{}")
		writeT(t, filepath.Join(RunDir(dir, c.Repo, c.Name), "policy.yaml"), "version: 1\n")
	}
	trusted := filepath.Join(agents, "qm-o-r-agy", "agy", ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(trusted), 0o755); err != nil {
		t.Fatal(err)
	}
	writeT(t, trusted, `{"trustedWorkspaces": ["`+run.Path+`", "/other"]}`)

	if left := env.Remove(run); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	if b, err := os.ReadFile(trusted); err != nil || strings.Contains(string(b), run.Path) || !strings.Contains(string(b), "/other") {
		t.Errorf("the agy profile's trusted folders: %s, %v", b, err)
	}
	if _, err := os.Stat(RunDir(dir, run.Repo, run.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run's directory: %v", err)
	}
	if _, err := env.Collect(other).File(t.Context(), environment.Recommendations, 2); err != nil {
		t.Errorf("the other run's review: %v", err)
	}

	writeT(t, trusted, "not json")
	left := env.Remove(run)
	if len(left) != 1 || !strings.HasPrefix(left[0], "still trusted by its agy profile: ") || !strings.HasSuffix(left[0], "; remove it there by hand") {
		t.Errorf("left %q, want the trust that could not be edited", left)
	}
}

// Each playpen there is called as its machine's table says, or by the name of this machine's.
func TestEnvironmentsPlaypenThere(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		Playpen:     config.Playpen{Command: "/here/bin/playpen"},
		Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen, Command: "/here/own"}},
		Machine:     map[string]config.Machine{"ash": {}, "elm": {Rex: "elm", PlaypenCommand: "/there/playpen"}, "oak": {Rex: "oak"}},
	}
	envs := Environments(cfg, hosttools.Tools{}, func(command string) Paths { return Paths{Exe: command} },
		map[string]machine.Machine{"elm": machinetest.New(nil), "oak": machinetest.New(nil)}, "")
	for name, c := range map[string]struct {
		def, box environment.Environment
		want     [2]string
	}{
		"here": {envs.Default, envs.ByName["box"], [2]string{"/here/bin/playpen", "/here/own"}},
		"elm":  {envs.Elsewhere["elm"].Playpen, envs.Elsewhere["elm"].ByName["box"], [2]string{"/there/playpen", "/there/playpen"}},
		"oak":  {envs.Elsewhere["oak"].Playpen, envs.Elsewhere["oak"].ByName["box"], [2]string{"playpen", "own"}},
	} {
		if got := [2]string{c.def.(boundary).command, c.box.(boundary).command}; got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// The configured environments are those that are built: playpen's, each with its own command, and the
// host, which bounds and prepares nothing. A run in one that is not is an environment.ErrNone, never
// playpen's.
func TestEnvironments(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		Playpen:     config.Playpen{Command: "playpen"},
		Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen, Command: "other"}, "open": {Kind: config.KindHost}, "far": {Kind: config.KindVM}},
		Projects:    config.Projects{Root: "/src", Repos: map[string]config.Project{"o/box": {Environment: config.EnvironmentNames{"box"}}, "o/open": {Environment: config.EnvironmentNames{"open"}}, "o/far": {Environment: config.EnvironmentNames{"far"}}}},
	}
	envs := Environments(cfg, hosttools.Tools{}, func(command string) Paths { return Paths{Exe: command, System: "aarch64-darwin"} }, nil, "")
	for repo, exe := range map[string]string{"o/none": "playpen", "o/box": "other"} {
		e, err := envs.For(environment.Placed{Checkout: environment.Checkout{Repo: repo}})
		if b, ok := e.(boundary); err != nil || !ok || b.p.Exe != exe {
			t.Errorf("%s: %+v, %v, want playpen's on %s", repo, e, err, exe)
		}
	}
	open, err := envs.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/open"}})
	if err != nil {
		t.Fatal(err)
	}
	if a := open.Allows(); a != environment.Host {
		t.Errorf("the host allows %+v", a)
	}
	c := environment.Checkout{Repo: "o/open", Name: "issue-1", Path: t.TempDir()}
	if _, err := open.Prepare(t.Context(), environment.Run{Checkout: c}); err == nil {
		t.Error("the host prepared a run")
	}
	if s, err := envs.Collect(environment.Placed{Checkout: c}).Store(t.Context()); err != nil || s != environment.Shared {
		t.Errorf("a checkout on the host: store %v, %v", s, err)
	}
	if _, err := envs.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/far"}}); !errors.Is(err, environment.ErrNone) {
		t.Errorf("a vm, which is not made here: %v", err)
	}
	// A playpen reviews its own runs, and the default one those of every other kind.
	for repo, exe := range map[string]string{"o/none": "playpen", "o/box": "other", "o/open": "playpen", "o/far": "playpen"} {
		e, err := envs.Reviewer(environment.Placed{Checkout: environment.Checkout{Repo: repo}})
		if b, ok := e.(boundary); err != nil || !ok || b.p.Exe != exe {
			t.Errorf("%s is reviewed in %+v, %v, want playpen's on %s", repo, e, err, exe)
		}
	}
}

// The host keeps nothing of a run: what a playpen kept of one from before its project named the host
// is removed with its reviewer's, once, so a failure is said once.
func TestHostRemove(t *testing.T) {
	t.Parallel()
	dir, agents := t.TempDir(), t.TempDir()
	cfg := config.Config{Environment: map[string]config.Environment{"open": {Kind: config.KindHost}},
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Environment: config.EnvironmentNames{"open"}}}}}
	envs := Environments(cfg, hosttools.Tools{}, func(string) Paths { return Paths{Dir: dir, Agents: agents} }, nil, "")
	trusted := filepath.Join(agents, "qm-o-r-agy", "agy", ".gemini", "antigravity-cli", "settings.json")
	for _, file := range []string{trusted, filepath.Join(RunDir(dir, "o/r", "issue-1"), "policy.yaml")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		writeT(t, file, "not json")
	}
	if left := envs.Remove(environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}}); len(left) != 1 {
		t.Errorf("left %q, want the trust that could not be edited, once", left)
	}
	if _, err := os.Stat(RunDir(dir, "o/r", "issue-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run's directory: %v", err)
	}
}

// The default playpen says what a harness it can run lacks, though no sandbox key puts it there: it
// reviews on such a one for a project whose environment is no playpen.
func TestDefaultPreflightsEveryBoxableHarness(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		Harness: map[string]config.Harness{"claude": {Kind: "claude"}},
		Account: map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}},
	}
	if ready := New(cfg, hosttools.Tools{}, Paths{}).Preflight(t.Context(), "claude"); len(ready[0].Failures) == 0 {
		t.Error("nothing lacks with no program on PATH")
	}
}

// Playpen allows no nix and every host. With no state directory, there is nowhere for a reviewer
// and nothing to remove, and no reviewer is prepared.
func TestEnvironmentWithoutState(t *testing.T) {
	t.Parallel()
	env := New(config.Config{}, hosttools.Tools{}, Paths{System: "x86_64-linux"})
	if a := env.Allows(); a.Nix || a.Network != environment.NetworkOpen || a.SharedStore || !strings.Contains(a.NoSharedStore, "only keep them read-only on macOS") {
		t.Errorf("on linux allows %+v", a)
	}
	if a := New(config.Config{}, hosttools.Tools{}, Paths{System: "aarch64-darwin"}).Allows(); !a.SharedStore || a.NoSharedStore != "" {
		t.Errorf("on macOS allows %+v", a)
	}
	c := environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws/o/r/issue-1"}
	if _, err := env.Collect(c).File(t.Context(), environment.Recommendations, 1); !errors.Is(err, environment.ErrNoReviewer) {
		t.Errorf("recommendations: %v, want nowhere for them", err)
	}
	boxed := config.Config{Harness: map[string]config.Harness{"glm": {Kind: "claude", Sandbox: config.SandboxPlaypen}, "bare": {Kind: "claude"}}}
	lacks := func(harness string, at Paths) bool {
		ready := New(boxed, hosttools.Tools{}, at).Preflight(t.Context(), harness)
		return slices.Contains(ready[0].Failures, "harness glm: no state directory for the sandbox's policy: set HOME or XDG_STATE_HOME")
	}
	if !lacks("glm", Paths{}) || !lacks("glm", Paths{Dir: "/s"}) || lacks("glm", Paths{Dir: "/s", Agents: "/a"}) || lacks("bare", Paths{}) {
		t.Error("the preflight does not say that there is no state directory, or says it when it should not")
	}
	if left := env.Remove(c); left != nil {
		t.Errorf("left %q", left)
	}
	if _, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Review: true}); err == nil || !strings.Contains(err.Error(), "no state directory for the sandbox's policy") {
		t.Errorf("err %v", err)
	}
}

// A run of a project with an identity bears its name and email, and its GitHub token is minted under it, for as
// long as it is logged in; the model's is minted as ever, and so is all of another project's.
func TestRunUnderAnIdentity(t *testing.T) {
	t.Parallel()
	who := identitytest.LoggedIn(t, "work")
	gh := filepath.Join(t.TempDir(), "gh")
	if err := exectest.WriteScript(gh, "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	b := boundary{cfg: config.Config{
		Harness: map[string]config.Harness{"claude": {Kind: "claude"}},
		Account: map[string]config.Account{"claude": {ModelMinter: []string{"model"}, GitHubMinter: []string{"mint"}}},
	}}
	b.p.Host.ForProject = func(repo string) hosttools.Tools {
		if repo == "acme/app" {
			return hosttools.Programs{GH: gh}.Under(who, nil, repo)
		}
		return hosttools.Tools{}
	}
	on := func(repo string) Run {
		return b.run(environment.Run{Checkout: environment.Checkout{Repo: repo, Name: "issue-1"}, Harness: "claude"})
	}
	r := on("acme/app")
	if want := who.Minter([]string{"mint"}, gh); !slices.Equal(r.Account.GitHubMinter, want) || !slices.Equal(r.Account.ModelMinter, []string{"model"}) {
		t.Errorf("minters %q and %q, want %q and the model's as it is", r.Account.GitHubMinter, r.Account.ModelMinter, want)
	}
	// Its failure names the program and the identity, not the env that wraps it.
	r.Account.GitHubMinter = []string{"/bin/sh", "-c", "exit 1"}
	if _, err := b.mint(t.Context(), r.credentials()[1]); err == nil || !strings.HasPrefix(err.Error(), "github_minter, mint as identity work: it exited with status 1") {
		t.Errorf("a minter that fails: %v", err)
	}
	if name, email, err := b.p.identity(t.Context(), r, "", true); err != nil || name != who.UserName || email != who.Email {
		t.Errorf("the commits bear %q %q, %v", name, email, err)
	}
	if r := on("o/r"); !slices.Equal(r.Account.GitHubMinter, []string{"mint"}) {
		t.Errorf("o/r: %+v", r)
	}
}
