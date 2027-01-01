package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container/containertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// containedOn is the environment "ship" of kind container on shirka, a fake Linux machine whose directories are in
// /box, for the project o/r of this disk; it has everything but what a preparation makes.
func containedOn(t *testing.T) (boundary, environment.Checkout, *machinetest.Fake, *containertest.Docker) {
	t.Helper()
	programs := map[string]machinetest.Program{"/opt/playpen": answer(map[string]string{"check --policy": ""})}
	m, docker := machinetest.New(programs), containertest.New()
	m.Path = "/opt"
	if err := docker.On(t.Context(), m, programs, "/opt"); err != nil {
		t.Fatal(err)
	}
	putThere(t, m, "/opt/playpen", "\x7fELF")
	env, c := playpenOn(t, m, "/box")
	env.p.Host.JJ = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(map[string]string{"user.name": "Dev\n", "user.email": "dev@example.com\n"}[args[len(args)-1]]), nil
	}
	mint, _ := minting(t, time.Hour)
	env.cfg.Account = map[string]config.Account{"claude": {ModelMinter: mint, GitHubMinter: mint}}
	env.cfg.Harness["h"] = config.Harness{Kind: quota.KindClaude, Args: []string{"--model", "opus"}}
	env.cfg.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer, Base: "path:/g#agent"}}
	env.cfg.Projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: project(t, env.p.Host.Git)}}}
	env = env.asContainer("ship")
	m.Mkdir(c.Path)
	return env, c, m, docker
}

// A run in a container is launched by the playpen of its machine, outside it, whose policy names the image, the one way
// out and the project's volume, and grants nothing of the machine's toolchain; no token is in what the container is given.
func TestContainedLaunch(t *testing.T) {
	t.Parallel()
	env, c, m, docker := containedOn(t)
	r := environment.Run{Checkout: c, Harness: "h", Args: []string{"--model", "opus"}}
	if err := env.ReadyFor(t.Context(), c, "h"); notReadyOn(err) != "shirka" {
		t.Errorf("with nothing prepared: %v", err)
	}
	if _, err := env.Prepare(t.Context(), r); err == nil || len(docker.Ran("run ", "volume create", "nix ")) != 0 {
		t.Errorf("a launch prepared it: %v, %q", err, docker.Ran(""))
	}
	for range 2 {
		if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
			t.Fatal(err)
		}
	}
	if got := docker.Ran("run "); len(got) != 1 {
		t.Errorf("prepared %d times: %q", len(got), got)
	}
	if files := m.Files("/box/state/containers"); len(files) != 1 { // the volume's record, and no archive
		t.Errorf("a preparation left %q", files)
	}
	if err := env.ReadyFor(t.Context(), c, "h"); err != nil {
		t.Fatal(err)
	}

	launch, err := env.Prepare(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	launch.Started()
	run := RunDir(env.p.Dir, "o/r", "issue-1")
	script := filepath.Join(run, "given", "launch")
	at := slices.Index(launch.Argv, "--")
	if launch.Argv[0] != "/opt/playpen" || launch.Argv[1] != "run" || at < 0 || launch.Argv[at+1] != script || !slices.Contains(launch.Argv, "opus") || launch.Dir != c.Path {
		t.Errorf("launch %+v", launch)
	}
	b, _, _ := m.File(filepath.Join(run, "policy.yaml"))
	policy := string(b)
	volume := docker.Volumes()[0]
	for _, want := range []string{"container:", "image: sha256:abc", "egress: open", "source: " + volume, "target: /nix", "path: " + filepath.Join(run, "given") + "\n"} {
		if !strings.Contains(policy, want) {
			t.Errorf("no %q in the policy:\n%s", want, policy)
		}
	}
	for _, not := range []string{"PATH:", "SECRET", "/nix/store", "docker.sock"} {
		if strings.Contains(policy, not) {
			t.Errorf("%q is in the policy:\n%s", not, policy)
		}
	}
	for _, granted := range grants(t, b) {
		if rel, err := filepath.Rel(granted, run+"/tokens/x"); err != nil || !strings.HasPrefix(rel, "..") {
			t.Errorf("the tokens are in %s, which the container is given", granted)
		}
	}
	for _, file := range m.Files(filepath.Join(run, "given")) {
		if b, _, _ := m.File(file); strings.Contains(string(b), "SECRET") {
			t.Errorf("a token is in %s", file)
		}
	}
	if len(tokenFiles(t, m, filepath.Join(run, "tokens"))) != 2 {
		t.Error("the supervisor has no tokens")
	}
	if err := launch.Refused([]byte("x\n" + container.Refusal + "its nix daemon did not start\n")); err == nil {
		t.Error("the refusal of the script inside is not one of the launch")
	}

	// Removing the run takes its container and its checkout, and leaves the volume, for the next.
	docker.Start("left", "label=playpen.run=1", "volume="+c.Path)
	if left := env.Remove(c); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	if got := docker.Containers(); len(got) != 0 || len(m.Files(c.Path))+len(m.Files(run)) != 0 {
		t.Errorf("containers %q, files %q", got, m.Files(run))
	}
	if err := env.ReadyFor(t.Context(), c, "h"); err != nil || !slices.Equal(docker.Volumes(), []string{volume}) {
		t.Errorf("the volume is not kept: %v", err)
	}
}

// What a run in a container leaves is collected as a playpen's on its machine: its commits by a bundle, its report as bytes.
func TestContainedCollect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	programs := map[string]machinetest.Program{}
	m := machinetest.New(programs)
	env, c := playpenOn(t, m, "/box")
	env.cfg.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer, Base: "path:/g#agent"}}
	env = env.asContainer("ship")
	git := func(args ...string) string {
		t.Helper()
		out, err := env.p.Host.Git(ctx, "", args...)
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	clone, into, file := filepath.Join(t.TempDir(), "clone"), filepath.Join(t.TempDir(), "project"), filepath.Join(t.TempDir(), "bundle")
	git("init", "-b", "feat", clone)
	git("-C", clone, "commit", "--allow-empty", "-m", "feat")
	git("init", "--bare", into)
	git("-C", clone, "bundle", "create", file, "--branches")
	bundle, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	feat := git("-C", clone, "rev-parse", "HEAD")
	programs["env"] = bundling(m, feat, bundle)
	m.Mkdir(filepath.Join(c.Path, ".git"))
	putThere(t, m, filepath.Join(c.Path, publish.ReportFile), "report")

	run := env.Collect(c)
	if err := run.Fetch(ctx, into, "+refs/heads/*:refs/heads/qm/*"); err != nil {
		t.Fatal(err)
	}
	if got := git("--git-dir", into, "rev-parse", "refs/heads/qm/feat"); got != feat {
		t.Errorf("fetched %s, want %s", got, feat)
	}
	if b, err := run.File(ctx, environment.Report, 100); err != nil || string(b) != "report" {
		t.Errorf("report %q, %v", b, err)
	}
	for _, c := range m.Ran() { // nothing of the run's is run: only git, with its hooks off
		if c.Program == "docker" || c.Program == "nix" || c.Program == "env" && !slices.Contains(c.Args, "core.hooksPath=/dev/null") {
			t.Errorf("ran %+v", c)
		}
	}
}

// A container with no harness in it is not ready, and preparing it again would not help: what to do first is said.
func TestContainedWithoutHarness(t *testing.T) {
	t.Parallel()
	env, c, _, docker := containedOn(t)
	docker.Programs = []string{"git"}
	if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if err := env.ReadyFor(t.Context(), c, "h"); notReadyOn(err) != "shirka" || !strings.Contains(err.Error(), `no "claude"`) || !strings.Contains(err.Error(), "docker volume rm "+docker.Volumes()[0]) {
		t.Errorf("err %v", err)
	}
}

// What the containers of a machine start from is found from any environment there, and removed where it was made. This machine is not
// asked before something was prepared on it.
func TestContainersOf(t *testing.T) {
	t.Parallel()
	env, _, m, docker := containedOn(t)
	if err := env.PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	volume := docker.Volumes()[0]
	playpen := env
	playpen.container = nil
	there, ok := ContainersOf(playpen)
	if !ok {
		t.Fatal("none on a machine that has a directory for its runs")
	}
	var stock container.Stock
	if err := there.Look(t.Context(), func(ctx context.Context, s container.Store) (err error) {
		stock, err = s.Stock(ctx)
		return err
	}); err != nil || !slices.Equal(stock.Volumes, []string{volume}) || !slices.Equal(stock.Bases, []string{env.store().Tag()}) {
		t.Errorf("%+v, %v", stock, err)
	}
	for _, name := range append(stock.Bases, volume) {
		if err := there.Remove(t.Context(), name); err != nil {
			t.Error(err)
		}
	}
	if left := slices.Concat(docker.Images(), docker.Volumes(), m.Files("/box/state/containers")); len(left) != 0 {
		t.Errorf("left %q", left)
	}

	playpen.p.Dir = ""
	if _, ok := ContainersOf(playpen); ok {
		t.Error("some on a machine with no directory for runs")
	}
	here := boundary{p: Playpen{Host: tools(), Dir: t.TempDir()}}
	if _, ok := ContainersOf(here); ok {
		t.Error("some here, where nothing was prepared")
	}
	if err := os.MkdirAll(here.store().Locks, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := ContainersOf(here); !ok {
		t.Error("none here, where something was prepared")
	}
}

// A Docker daemon of this machine that hangs is given up on, and the caller's own end is told from that.
func TestContainedLookBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
		began := time.Now()
		err := boundary{}.step(t.Context(), hang)
		if err == nil || !strings.Contains(err.Error(), "did not finish within 10s") || time.Since(began) != hereWait {
			t.Errorf("after %s: %v", time.Since(began), err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := (boundary{}).step(ctx, hang); err != context.Canceled {
			t.Errorf("cancelled: %v", err)
		}
	})
}

// Preflight says what the run's machine lacks, and makes nothing there.
func TestContainedPreflight(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set  func(*boundary, *machinetest.Fake, *containertest.Docker)
		want string
	}{
		"all there": {func(*boundary, *machinetest.Fake, *containertest.Docker) {}, ""},
		"rootless":  {func(_ *boundary, _ *machinetest.Fake, d *containertest.Docker) { d.Options = `["name=rootless"]` }, "rootless"},
		"down":      {func(_ *boundary, _ *machinetest.Fake, d *containertest.Docker) { d.Down = true }, "does not answer"},
		"a Mac":     {func(_ *boundary, m *machinetest.Fake, _ *containertest.Docker) { m.Facts.System = "aarch64-darwin" }, "needs a Linux machine"},
		"no docker": {func(_ *boundary, m *machinetest.Fake, _ *containertest.Docker) { m.Path = "/none"; m.Mkdir("/none") }, "docker not found"},
		"no base": {func(b *boundary, _ *machinetest.Fake, _ *containertest.Docker) {
			b.cfg.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer}}
		}, "lacks base"},
		"antigravity": {func(b *boundary, _ *machinetest.Fake, _ *containertest.Docker) {
			h := b.cfg.Harness["h"]
			h.Kind, h.Account = quota.KindAntigravity, "claude"
			b.cfg.Harness["h"] = h
		}, "cannot run in a container"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, _, m, docker := containedOn(t)
			c.set(&env, m, docker)
			got := strings.Join(env.Preflight(t.Context(), "h")[0].Failures, "\n")
			if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
				t.Errorf("%q, want %q", got, c.want)
			}
			if made := docker.Ran("run ", "nix ", "load ", "volume create"); len(made) != 0 {
				t.Errorf("a preflight ran %q", made)
			}
		})
	}
}

// When a container environment's base image is already built, Preflight runs no containers (dispatch does not
// pay for version probes); CheckVersions compares each harness's version in the image against this machine's:
// older warns with both versions, equal or newer is silent, unreadable or failed image/step lookup is one warning.
func TestContainedPreflightHarnessVersion(t *testing.T) {
	t.Parallel()
	hereBin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(hereBin, "claude"), "echo '2.1.358 (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		versions  map[string]string
		verErrs   map[string]string
		downAfter bool
		cancelRun bool
		wantWarn  string
	}{
		"older":        {versions: map[string]string{"claude": "2.1.318 (Claude Code)\n"}, wantWarn: "has version 2.1.318, older than this machine's 2.1.358"},
		"equal":        {versions: map[string]string{"claude": "2.1.358 (Claude Code)\n"}},
		"newer":        {versions: map[string]string{"claude": "2.1.400 (Claude Code)\n"}},
		"unparseable":  {versions: map[string]string{"claude": "garbage\n"}, wantWarn: "could not be read"},
		"cmd fails":    {verErrs: map[string]string{"claude": "boom"}, wantWarn: "could not be read"},
		"not in base":  {},
		"image lookup": {downAfter: true, wantWarn: "could not be read"},
		"step fails":   {cancelRun: true, wantWarn: "could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, _, _, docker := containedOn(t)
			env.p.Host.Env = []string{"PATH=" + hereBin + ":" + filepath.Dir(env.cfg.Account["claude"].ModelMinter[0])}
			if err := env.PrepareFor(t.Context(), "", func(string) {}); err != nil {
				t.Fatal(err)
			}
			docker.Versions, docker.VersionErrors = c.versions, c.verErrs
			// Preflight itself must not start one-shot version-probe containers even with a built base image.
			r := env.Preflight(t.Context(), "h")[0]
			if len(r.Failures) != 0 || len(r.Warnings) != 0 {
				t.Fatalf("Preflight returned failures %q, warnings %q; want empty", r.Failures, r.Warnings)
			}
			if runs := docker.Ran("run "); len(runs) != 0 {
				t.Fatalf("Preflight ran containers %q, want none", runs)
			}
			if c.downAfter {
				docker.Down = true
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.cancelRun {
				// Let Image(ctx) succeed, then fail the step around ImageVersion before the probe runs.
				env.p.Machine = cancelOnDockerRun{Machine: env.p.Machine, cancel: cancel}
			}
			warnings := env.CheckVersions(ctx, "h")[0]
			if c.wantWarn == "" {
				if len(warnings) != 0 {
					t.Errorf("got warnings %q, want none", warnings)
				}
				return
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], c.wantWarn) {
				t.Errorf("got warnings %q, want one containing %q", warnings, c.wantWarn)
			}
		})
	}
}

type cancelOnDockerRun struct {
	machine.Machine
	cancel context.CancelFunc
}

func (c cancelOnDockerRun) Run(ctx context.Context, cmd machine.Command) ([]byte, error) {
	if cmd.Program == "docker" && len(cmd.Args) > 0 && cmd.Args[0] == "run" {
		c.cancel()
		return nil, context.Canceled
	}
	return c.Machine.Run(ctx, cmd)
}
