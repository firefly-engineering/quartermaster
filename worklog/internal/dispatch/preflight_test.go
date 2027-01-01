package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// A machine's preflight names each capability it declares and lacks, its directory when that is not there,
// and its rex server when that does not answer, which is then all it says.
func TestPreflightMachine(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Harness: map[string]config.Harness{"cl": {Kind: "claude"}, "own": {Kind: "claude", Command: "/opt/own"}},
		Playpen: config.Playpen{Command: "playpen"},
		Machine: map[string]config.Machine{"ash": {Capabilities: []string{"macos", "nix", "own"}},
			"shirka": {Rex: "shirka", WorkspaceRoot: "/work", Capabilities: []string{"linux", "nix", "host", "playpen", "vm", "cl", "own"}}}}
	check := func(name string, m *machinetest.Fake) MachinePreflight {
		if m == nil {
			return PreflightMachine(t.Context(), cfg, nil, hosttools.Tools{Env: []string{"PATH=/none"}}, name, nil)
		}
		return PreflightMachine(t.Context(), cfg, nil, hosttools.Tools{}, name, m)
	}
	m := machinetest.New(nil)
	m.Client = rextest.New(t).Client()
	m.Mkdir("/elsewhere")
	got := check("shirka", m)
	want := []string{"its workspace_root /work is not a directory there", "cl: claude not found on PATH there", "nix: nix not found on PATH there",
		"own: /opt/own is not an executable file there", "playpen: playpen not found on PATH there", "vm: tart not found on PATH there"}
	if !slices.Equal(got.Failures(), want) || got.Silent != nil {
		t.Errorf("lacking all: %q", got.Failures())
	}

	stocked(t, m, "/work")
	m.Mkdir("/opt")
	for _, p := range []string{"/bin/claude", "/bin/playpen", "/bin/tart", "/bin/own", "/opt/own"} {
		if err := m.WriteFile(t.Context(), p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := check("shirka", m).Failures(); len(got) != 0 {
		t.Errorf("lacking nothing: %q", got)
	}

	// A playpen there runs the program its table names.
	there := cfg.Machine["shirka"]
	there.Harness = map[string]config.MachineHarness{"cl": {SandboxCommand: "/opt/there/claude"}}
	cfg.Machine["shirka"] = there
	if got := check("shirka", m).Failures(); !slices.Equal(got, []string{"cl: /opt/there/claude is not an executable file there"}) {
		t.Errorf("lacking the program it names: %q", got)
	}
	// Its playpen is the one its table names, else that of this machine by its name.
	there.Harness, there.PlaypenCommand = nil, "/opt/there/playpen"
	cfg.Machine["shirka"], cfg.Playpen.Command = there, "/here/playpen"
	if got := check("shirka", m).Failures(); !slices.Equal(got, []string{"playpen: /opt/there/playpen is not an executable file there"}) {
		t.Errorf("lacking the playpen it names: %q", got)
	}
	there.PlaypenCommand = ""
	cfg.Machine["shirka"] = there
	if got := check("shirka", m).Failures(); len(got) != 0 {
		t.Errorf("with this machine's playpen by its name: %q", got)
	}

	ran := len(m.Ran())
	m.Client = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no route") }}
	if got := check("shirka", m); got.Silent == nil || len(got.Failures()) != 1 || !strings.Contains(got.Failures()[0], "no route") || len(m.Ran()) != ran {
		t.Errorf("silent: %q", got.Failures())
	}

	if got := check("ash", nil).Failures(); !slices.Equal(got, []string{"nix: nix not found on PATH (1 entries)", "own: /opt/own does not exist"}) {
		t.Errorf("this machine: %q", got)
	}
}

// A machine that lacks what the run needs of it is passed over for the other of the pool; what the run does
// not need holds nothing back; and with every one failing, the dispatch waits.
func TestFreshPassesOverAFailingMachine(t *testing.T) {
	t.Parallel()
	needing := func(t *testing.T, lacks string, needs ...string) *fixture {
		f := newFixture(t)
		f.pooled(t)
		p := f.d.Config.Projects.Repos["o/r"]
		p.Needs = needs
		f.d.Config.Projects.Repos["o/r"] = p
		f.machine("ash", func(m *config.Machine) { m.Max = 4 }) // shirka, with no cap, is the freer
		f.machine("shirka", func(m *config.Machine) { m.Capabilities = append(m.Capabilities, lacks) })
		return f
	}
	place := func(f *fixture) (string, error) {
		at, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, "")
		if err != nil {
			return "", err
		}
		at.release()
		return at.machine, nil
	}
	f := needing(t, "nix", "nix")
	if on, err := place(f); on != "shirka" {
		t.Fatalf("on %q: %v", on, err)
	}
	empty := machinetest.New(nil)
	empty.Mkdir("/work")
	empty.Client = f.d.Machines["shirka"].Rex()
	f.d.Machines["shirka"] = empty
	if on, err := place(f); on != "ash" {
		t.Errorf("lacking nix, on %q: %v", on, err)
	}
	f.d.Host.Env = []string{"PATH=/none"}
	if on, err := place(f); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "shirka fails its preflight: nix: nix not found on PATH there") ||
		!strings.Contains(err.Error(), "ash fails its preflight: nix: ") {
		t.Errorf("lacking it everywhere, on %q: %v", on, err)
	}

	f = needing(t, "vm")
	if on, err := place(f); on != "shirka" {
		t.Errorf("lacking what the run does not need, on %q: %v", on, err)
	}
}

// A machine that lacks a path of the toolchain it names for the harness is passed over, and holds nothing of
// the other's.
func TestFreshPassesOverAMissingToolchain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, _ := f.boxedAway(t, "/work")
	f.isolated([]string{"shirka", "ash"}, config.KindPlaypen)
	f.machine("ash", func(c *config.Machine) { c.Max = 4 }) // shirka, with no cap, is the freer
	f.machine("shirka", func(c *config.Machine) {
		c.Capabilities = append(c.Capabilities, "glm")
		c.Harness = map[string]config.MachineHarness{"glm": {SandboxToolchain: []string{"/opt/lib"}}}
	})
	place := func(want string) {
		t.Helper()
		at, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, "")
		if err != nil {
			t.Fatal(err)
		}
		at.release()
		if at.machine != want {
			t.Errorf("on %q, want %s", at.machine, want)
		}
	}
	place("ash")
	f.isolated([]string{"shirka"}, config.KindPlaypen)
	if _, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, ""); !errors.Is(err, ErrBusy) ||
		!strings.Contains(err.Error(), "shirka fails its preflight: glm: harness glm: sandbox_toolchain path /opt/lib does not exist on machine shirka") {
		t.Errorf("on shirka alone: %v", err)
	}
	m.Mkdir("/opt/lib")
	place("shirka")
}

// The machine must have the playpen of the run's own environment, and not the default one; one that lacks it
// is passed over, and holds nothing of the other's.
func TestFreshPassesOverAMissingPlaypen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	m, _ := f.boxedAway(t, "/work")
	f.isolated([]string{"shirka", "ash"}, config.KindPlaypen)
	f.machine("ash", func(c *config.Machine) { c.Max = 4 }) // shirka, with no cap, is the freer
	bin := t.TempDir()
	for _, name := range []string{"own", "default"} {
		if err := exectest.WriteExecutable(filepath.Join(bin, name), []byte("\x7fELF")); err != nil {
			t.Fatal(err)
		}
	}
	f.d.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen, Command: filepath.Join(bin, "own")}}
	p := f.d.Config.Projects.Repos["o/r"]
	p.Environment = config.EnvironmentNames{"box"}
	f.d.Config.Projects.Repos["o/r"] = p
	f.d.Config.Playpen.Command = filepath.Join(bin, "default") // here, and not there
	place := func(want string) {
		t.Helper()
		at, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, "")
		if err != nil {
			t.Fatal(err)
		}
		at.release()
		if at.machine != want {
			t.Errorf("on %q, want %s", at.machine, want)
		}
	}
	place("ash")
	f.isolated([]string{"shirka"}, config.KindPlaypen)
	if _, err := f.d.place(t.Context(), job{repo: "o/r", rec: f.rec(t, "r-11")}, ""); !errors.Is(err, ErrBusy) ||
		!strings.Contains(err.Error(), "shirka fails its preflight: ") || !strings.Contains(err.Error(), "playpen: own not found on PATH there") {
		t.Errorf("on shirka alone: %v", err)
	}
	if err := m.WriteFile(t.Context(), "/bin/own", []byte("\x7fELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	place("shirka")
}

// A run sent back to its machine is told what that machine lacks, as a new one is.
func TestSendBackKnowsWhatIsMissing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pooled(t)
	f.machine("shirka", func(m *config.Machine) { m.Capabilities = append(m.Capabilities, "glm") })
	rec := *f.rec(t, "r-11")
	rec.WS, rec.Machine = "/work/o/r/issue-11", "shirka"
	at, err := f.d.place(t.Context(), job{repo: "o/r", rec: &rec, back: &back{}}, "")
	if err != nil {
		t.Fatal(err)
	}
	at.release()
	if at.machine != "shirka" || at.without["glm"] == "" {
		t.Errorf("on %q without %v, want glm missing", at.machine, at.without)
	}
}

// Preflight compares each declared harness's version on another machine with this machine's:
// older warns with both versions and fails nothing; equal or newer is silent; unreadable is one warning and no failure.
func TestPreflightMachineHarnessVersion(t *testing.T) {
	t.Parallel()
	hereBin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(hereBin, "claude"), "echo '2.1.358 (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Harness: map[string]config.Harness{"cl": {Kind: "claude"}},
		Machine: map[string]config.Machine{
			"shirka": {Rex: "shirka", WorkspaceRoot: "/work", Capabilities: []string{"host", "cl"}},
		},
	}
	host := hosttools.Tools{Env: []string{"PATH=" + hereBin}}

	for name, c := range map[string]struct {
		out, errOut string
		code        int
		wantWarn    string
	}{
		"older":         {out: "2.1.318 (Claude Code)\n", wantWarn: "harness cl: version 2.1.318 is older than this machine's 2.1.358"},
		"equal":         {out: "2.1.358 (Claude Code)\n"},
		"newer":         {out: "2.1.400 (Claude Code)\n"},
		"command fails": {errOut: "boom", code: 1, wantWarn: "harness cl: its version could not be read:"},
		"unparseable":   {out: "not a version\n", wantWarn: "harness cl: its version could not be read:"},
		"empty output":  {out: "", wantWarn: "harness cl: its version could not be read:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := machinetest.New(map[string]machinetest.Program{
				"claude": func(context.Context, machine.Command) ([]byte, []byte, int) {
					return []byte(c.out), []byte(c.errOut), c.code
				},
			})
			m.Path = "/bin"
			m.Client = rextest.New(t).Client()
			m.Mkdir("/work")
			m.Mkdir("/bin")
			if err := m.WriteFile(t.Context(), "/bin/claude", nil, 0o755); err != nil {
				t.Fatal(err)
			}
			got := PreflightMachine(t.Context(), cfg, nil, host, "shirka", m)
			if len(got.Failures()) != 0 {
				t.Fatalf("unexpected failures: %q", got.Failures())
			}
			if c.wantWarn == "" {
				if len(got.Warnings) != 0 {
					t.Errorf("got warnings %q, want none", got.Warnings)
				}
				return
			}
			if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], c.wantWarn) {
				t.Errorf("got warnings %q, want one containing %q", got.Warnings, c.wantWarn)
			}
		})
	}
}

// PreflightMachine fails for another machine whose /bin/sh does not resolve, for both antigravity
// in playpen (agy-phantom) and a bare-host harness (token wrapper launch), naming script and path.
func TestPreflightMachineMissingShell(t *testing.T) {
	t.Parallel()
	hereBin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(hereBin, "mint"), "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	host := hosttools.Tools{Env: []string{"PATH=" + hereBin}}
	cfg := config.Config{
		Harness: map[string]config.Harness{
			"agy": {Kind: "antigravity"},
			"cl":  {Kind: "claude"},
		},
		Account: map[string]config.Account{
			"antigravity": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}},
			"claude":      {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}},
		},
		Playpen: config.Playpen{Command: "playpen"},
		Machine: map[string]config.Machine{
			"shirka": {Rex: "shirka", WorkspaceRoot: "/work", Capabilities: []string{"linux", "nix", "playpen", "host", "agy", "cl"}},
		},
	}
	m := machinetest.New(nil)
	m.Path = "/bin"
	m.Client = rextest.New(t).Client()
	m.Mkdir("/work")
	m.Mkdir("/bin")
	for _, p := range []string{"/bin/nix", "/bin/playpen", "/bin/antigravity", "/bin/claude"} {
		if err := m.WriteFile(t.Context(), p, []byte("\x7fELF"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	envs := sandbox.Environments(cfg, host, func(string) sandbox.Paths {
		return sandbox.Paths{Dir: t.TempDir(), Agents: t.TempDir()}
	}, map[string]machine.Machine{"shirka": m}, t.TempDir())

	got := PreflightMachine(t.Context(), cfg, envs, host, "shirka", m)
	for harness, script := range map[string]string{"agy": "agy-phantom", "cl": "launch"} {
		why := got.Missing[harness]
		if !strings.Contains(why, script) || !strings.Contains(why, "/bin/sh") {
			t.Errorf("missing[%q] = %q, want %q and /bin/sh", harness, why, script)
		}
	}
}
