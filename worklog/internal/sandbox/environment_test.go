package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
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
		file := env.Collect(c).Recommendations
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
	if _, err := os.Stat(env.Collect(other).Recommendations); err != nil {
		t.Errorf("the other run's review: %v", err)
	}

	writeT(t, trusted, "not json")
	left := env.Remove(run)
	if len(left) != 1 || !strings.HasPrefix(left[0], "still trusted by its agy profile: ") || !strings.HasSuffix(left[0], "; remove it there by hand") {
		t.Errorf("left %q, want the trust that could not be edited", left)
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
	want := environment.Collected{Commits: c.Path, Report: filepath.Join(c.Path, publish.ReportFile)}
	if got := env.Collect(c); got != want {
		t.Errorf("collected %+v, want %+v", got, want)
	}
	if left := env.Remove(c); left != nil {
		t.Errorf("left %q", left)
	}
	if _, err := env.Prepare(t.Context(), environment.Run{Checkout: c, Review: true}); err == nil || !strings.Contains(err.Error(), "no sandbox state directory for the reviewer") {
		t.Errorf("err %v", err)
	}
}
