package dispatch

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container/containertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// containedAway has o/r, which needs nix, go to a container on shirka, a fake Linux machine.
func (f *fixture) containedAway(t *testing.T, root string) (*machinetest.Fake, *containertest.Docker, func() string) {
	t.Helper()
	nothing := func(context.Context, machine.Command) (_, _ []byte, _ int) { return nil, nil, 0 }
	var m *machinetest.Fake
	programs := map[string]machinetest.Program{"jj": nothing, "/bin/playpen": nothing,
		"git": func(_ context.Context, c machine.Command) (_, _ []byte, _ int) {
			if c.Args[0] == "init" {
				m.Mkdir(c.Args[len(c.Args)-1] + "/.git/info")
			}
			return nil, nil, 0
		}}
	m = machinetest.New(programs)
	docker := containertest.New()
	if err := docker.On(t.Context(), m, programs, "/bin"); err != nil {
		t.Fatal(err)
	}
	m.Client = f.rex.Client().On("shirka")
	stocked(t, m, root)
	m.Facts.System = "x86_64-linux"
	if err := m.WriteFile(t.Context(), "/bin/playpen", []byte("\x7fELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	here := f.away(t, m, root)
	f.d.Config.Playpen.Command = "playpen"
	f.d.Config.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer, Base: "path:/g#agent"}}
	f.machine("shirka", func(c *config.Machine) { c.Capabilities = append(c.Capabilities, config.KindContainer) })
	p := f.d.Config.Projects.Repos["o/r"]
	p.Environment, p.Isolation, p.Needs = config.EnvironmentNames{"ship"}, []string{config.KindContainer}, []string{environment.NeedNix}
	f.d.Config.Projects.Repos["o/r"] = p
	return m, docker, here
}

// A dispatch to a container that is not prepared for the project claims and makes nothing and names the command; once
// that has run, it starts one tab there, on playpen's command line, whose policy has the container, with no token in
// anything said. A later stage starts in a container too, and removing the run leaves no container and keeps the volume.
func TestFreshInAContainerOnAnotherMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const root = "/work"
	m, docker, here := f.containedAway(t, root)
	fresh := func() error {
		_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
		return err
	}
	records, writes, files := f.records(t), f.rex.Writes(), m.Files(root)
	if err := fresh(); !isNotReady(err) || !strings.Contains(err.Error(), "run `worklog environment prepare --machine shirka o/r`") {
		t.Errorf("err %v, want it not ready", err)
	}
	if f.records(t) != records || f.rex.Writes() != writes || !slices.Equal(m.Files(root), files) || len(docker.Volumes()) != 0 {
		t.Errorf("something was made: files %q, volumes %q", m.Files(root), docker.Volumes())
	}

	env, err := f.d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/r"}, Claimed: "ship", Machine: "shirka"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.(environment.Preparer).PrepareFor(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if err := fresh(); err != nil {
		t.Fatal(err)
	}
	r := f.rec(t, "r-11")
	ws := root + "/o/r/issue-11"
	if r.Machine != "shirka" || r.Environment != "ship" || r.WS != ws || r.State != note.InProgress || r.PaneMachine != "shirka" {
		t.Errorf("record %s on %q in %q, ws %s, pane on %q", r.State, r.Machine, r.Environment, r.WS, r.PaneMachine)
	}
	launched := func(what, run string) {
		t.Helper()
		dir := root + "/.playpen/runs/o/r/" + run
		if w := strings.Join(f.rex.Calls(), "\n"); strings.Count(w, "window new ") != strings.Count(w, "-S shirka window new ") ||
			!strings.Contains(w, "/bin/playpen run --policy "+dir+"/policy.yaml --profile ") || !strings.Contains(w, " -- "+dir+"/given/launch ") {
			t.Errorf("%s:\n%s", what, w)
		}
		policy, _, _ := m.File(dir + "/policy.yaml")
		if !strings.Contains(string(policy), "container:") || !strings.Contains(string(policy), docker.Volumes()[0]) {
			t.Errorf("%s: policy\n%s", what, policy)
		}
	}
	launched("fresh", "issue-11")
	f.rex.ClearCalls()
	if _, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: r.WS, Environment: r.Environment, Machine: "shirka",
		Pane: r.Pane, PaneMachine: r.PaneMachine, Prompt: "Answer."}); err != nil {
		t.Fatal(err)
	}
	launched("response", "issue-11")
	f.holdsNoToken(t, here(), m.Ran())

	docker.Start("left", "label=playpen.run=1", "volume="+ws)
	if left := f.box.Remove(PlacedOf(r, ws)); len(left) != 0 || len(docker.Containers()) != 0 || len(docker.Volumes()) != 1 {
		t.Errorf("left %q, containers %q, volumes %q", left, docker.Containers(), docker.Volumes())
	}
}

// guestsHere is the environments of a test whose vm guest, on this machine, is a fake.
type guestsHere struct {
	environment.Environments
	guest *environmenttest.Fake
}

func (g guestsHere) For(c environment.Placed) (environment.Environment, error) {
	if c.Claimed == "guest" {
		return g.guest, nil
	}
	return g.Environments.For(c)
}

// A project that names an environment for each kind works in guests on this machine and in containers on another, from one
// pool: a run is claimed in the environment of its machine's kind, and one of them that fails its preflight stops none
// that the other can take.
func TestFreshInTheEnvironmentOfItsMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.containedAway(t, "/work")
	bin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(bin, "tart"), "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	f.d.Host.Env = append(slices.Clone(f.d.Host.Env), "PATH="+command.PathOf(f.d.Host.Env)+string(filepath.ListSeparator)+bin)
	f.d.Config.Environment["guest"] = config.Environment{Kind: config.KindVM}
	f.members(t)
	f.running(t, "r-1")
	real := f.d.Environment
	for _, c := range []struct {
		name      string
		isolation []string // none is that of the environments, in their order
		full      string   // a machine at its cap
		lacks     bool     // the guest cannot start the harness
		machine   string
		in        string
	}{
		{name: "the first of the pool", machine: "ash", in: "guest"},
		{name: "by its isolation", isolation: []string{config.KindContainer, config.KindVM}, machine: "ash", in: "guest"},
		{name: "ash is full", full: "ash", machine: "shirka", in: "ship"},
		{name: "shirka is full", full: "shirka", machine: "ash", in: "guest"},
		{name: "the guest fails its preflight", lacks: true, machine: "shirka", in: "ship"},
		{name: "an isolation leaves the guest out", isolation: []string{config.KindContainer}, machine: "shirka", in: "ship"},
	} {
		guest := environmenttest.New(t)
		guest.SetAllows(environment.Allows{Nix: true})
		if c.lacks {
			guest.Lack("glm", []string{"no guest"}, nil)
		}
		f.d.Environment = guestsHere{real, guest}
		f.machine("ash", func(m *config.Machine) { m.Capabilities, m.Max = []string{"macos", "nix", config.KindVM}, 0 })
		f.machine("shirka", func(m *config.Machine) { m.Max = 0 })
		if c.full != "" {
			f.set(t, "r-1", func(r *record.Record) { r.Machine = c.full })
			f.machine(c.full, func(m *config.Machine) { m.Max = 1 })
		}
		p := f.d.Config.Projects.Repos["o/r"]
		p.Pool, p.Isolation, p.Environment = []string{"ash", "shirka"}, c.isolation, config.EnvironmentNames{"guest", "ship"}
		f.d.Config.Projects.Repos["o/r"] = p
		at, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, "")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		at.release()
		if at.machine != c.machine || at.claimed != c.in {
			t.Errorf("%s: placed on %q in %q, want on %q in %q", c.name, at.machine, at.claimed, c.machine, c.in)
		}
		for _, err := range CheckEnvironments(f.d.Config, f.d.Environment) {
			if strings.Contains(err.Error(), `"o/r"`) {
				t.Errorf("%s: the configuration's check: %v", c.name, err)
			}
		}
	}
}

// Docker that is missing or will not do fails its own machine's preflight, and a dispatch there, before anything is made;
// another machine's preflight says nothing of it.
func TestContainerPreflight(t *testing.T) {
	t.Parallel()
	for want, broken := range map[string]func(*testing.T, *machinetest.Fake, *containertest.Docker){
		"docker not found": func(t *testing.T, m *machinetest.Fake, _ *containertest.Docker) {
			if err := machine.Remove(t.Context(), m, "/bin/docker"); err != nil {
				t.Fatal(err)
			}
		},
		"rootless": func(_ *testing.T, _ *machinetest.Fake, d *containertest.Docker) { d.Options = `["name=rootless"]` },
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			m, docker, _ := f.containedAway(t, "/work")
			look := func(name string, m machine.Machine) string {
				return strings.Join(PreflightMachine(t.Context(), f.d.Config, f.d.Environment, f.d.Host, name, m).Failures(), "\n")
			}
			if got := look("shirka", m); got != "" {
				t.Errorf("with all there: %s", got)
			}
			ash := look("ash", nil)
			broken(t, m, docker)
			if got := look("shirka", m); !strings.Contains(got, want) {
				t.Errorf("shirka: %q, want %q", got, want)
			}
			if got := look("ash", nil); got != ash || strings.Contains(got, "ocker") {
				t.Errorf("ash: %q, was %q", got, ash)
			}
			records, files := f.records(t), m.Files("/work")
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("dispatch: %v, want %q", err, want)
			}
			if f.records(t) != records || !slices.Equal(m.Files("/work"), files) {
				t.Error("something was made")
			}
		})
	}
}

// PreflightMachine checks a container base image's harness version, while dispatch probing skips it
// so dispatches do not start one-shot docker containers for warnings they drop.
func TestContainerPreflightVersionsOnlyOnPreflight(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, docker, _ := f.containedAway(t, "/work")
	hereBin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(hereBin, "claude"), "echo '2.1.358 (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	f.box.host.Env = append(slices.Clone(f.box.host.Env), "PATH="+hereBin+string(filepath.ListSeparator)+command.PathOf(f.box.host.Env))
	f.d.Host.Env = append(slices.Clone(f.d.Host.Env), "PATH="+hereBin+string(filepath.ListSeparator)+command.PathOf(f.d.Host.Env))
	f.machine("shirka", func(c *config.Machine) { c.Capabilities = []string{"linux", config.KindContainer, "glm"} })
	env, err := f.d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: "o/r"}, Claimed: "ship", Machine: "shirka"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.(environment.Preparer).PrepareFor(t.Context(), "", func(string) {}); err != nil {
		t.Fatal(err)
	}
	docker.Versions = map[string]string{"claude": "2.1.318 (Claude Code)\n"}

	// Dispatch probing must not run any one-shot docker container.
	if got := f.d.probe(t.Context(), "shirka", "o/r", "ship"); len(got.Failures()) != 0 {
		t.Fatalf("probe failures: %q", got.Failures())
	}
	if runs := docker.Ran("run "); len(runs) != 0 {
		t.Errorf("dispatch probe started containers %q, want none", runs)
	}

	// PreflightMachine asks CheckVersions and surfaces the older-version warning.
	got := PreflightMachine(t.Context(), f.d.Config, f.d.Environment, f.d.Host, "shirka", m)
	if len(got.Failures()) != 0 {
		t.Fatalf("preflight failures: %q", got.Failures())
	}
	if !slices.ContainsFunc(got.Warnings, func(w string) bool {
		return strings.Contains(w, "has version 2.1.318, older than this machine's 2.1.358")
	}) {
		t.Errorf("preflight warnings %q, want older container version warning", got.Warnings)
	}
}
