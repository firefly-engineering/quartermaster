package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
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
		"own: /opt/own is not a file there", "playpen: playpen not found on PATH there", "vm: tart not found on PATH there"}
	if !slices.Equal(got.Failures(), want) || got.Silent != nil {
		t.Errorf("lacking all: %q", got.Failures())
	}

	stocked(t, m, "/work")
	m.Mkdir("/opt")
	for _, p := range []string{"/bin/claude", "/bin/playpen", "/bin/tart", "/opt/own"} {
		if err := m.WriteFile(t.Context(), p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := check("shirka", m).Failures(); len(got) != 0 {
		t.Errorf("lacking nothing: %q", got)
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

// Servers: a machine is asked once whatever it says, and what a server answers is no silence.
func TestServersAskOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	refuse := func(err error) rex.Client {
		return rex.Client{Run: func(context.Context, ...string) ([]byte, error) { calls++; return nil, err }}
	}
	s := NewServers(rex.Client{}, map[string]rex.Client{"down": refuse(errors.New("no route"))})
	s.Ask(t.Context())
	if _, err := s.On("down").Rex.PaneGet(t.Context(), "w1/p1"); err == nil || !strings.Contains(err.Error(), "machine down does not answer: no route") || calls != 1 {
		t.Errorf("%v, %d calls", err, calls)
	}
	if got := s.Silent(); len(got) != 1 || got[0].Machine != "down" {
		t.Errorf("silent %v", got)
	}
	s = NewServers(rex.Client{}, map[string]rex.Client{"odd": refuse(&rex.ExitError{Code: 1, Stderr: []byte("gone (status=404 code=not_found)")})})
	if s.Ask(t.Context()); len(s.Silent()) != 0 {
		t.Error("a server that answered an error is taken for silent")
	}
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
	if at.machine != "shirka" || !slices.Contains(at.without, "glm") {
		t.Errorf("on %q without %q, want glm missing", at.machine, at.without)
	}
}
