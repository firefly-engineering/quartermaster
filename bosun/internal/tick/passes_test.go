package tick

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// TestBeadworkWiring builds the private tracker over bw run in the project's checkout, syncing
// around a read; with no private project there is none.
func TestBeadworkWiring(t *testing.T) {
	t.Parallel()
	bin, root := t.TempDir(), t.TempDir()
	checkout := filepath.Join(root, "o", "r")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	bwPath, calls := filepath.Join(bin, "bw"), filepath.Join(bin, "calls")
	if err := exectest.WriteScript(bwPath, `echo "$(pwd) $*" >> `+calls+"\n"); err != nil {
		t.Fatal(err)
	}
	h := Host{LookPath: func(string) (string, error) { return bwPath, nil }}
	cfg := config.Config{ProjectsRoot: root, Projects: map[string]config.Project{"o/r": {Private: &private.Config{Remote: "priv"}}}}
	bw := beadwork(cfg, h)
	if bw == nil {
		t.Fatal("no beadwork tracker for a project with a private remote")
	}
	if _, err := bw.Ready(t.Context(), "o/r", tracker.Filter{}); err == nil {
		t.Fatal("the fake bw prints no JSON: want the read to fail after its sync")
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.EvalSymlinks(checkout)
	if got, want := strings.Fields(string(got)), []string{wd, "sync", wd, "ready", "--json"}; !slices.Equal(got, want) {
		t.Errorf("bw calls %q, want %q", got, want)
	}
	if beadwork(config.Config{Projects: map[string]config.Project{"o/r": {}}}, h) != nil {
		t.Error("a beadwork tracker with no private project")
	}
}

// TestOneWorklogClient looks the worklog up once a tick, however often it is used.
func TestOneWorklogClient(t *testing.T) {
	t.Parallel()
	looked := 0
	tk := New(config.Config{}, Host{LookPath: func(string) (string, error) {
		looked++
		return "/bin/false", nil
	}}, "")
	a, err := tk.worklog()
	if err != nil {
		t.Fatal(err)
	}
	tk.Reports(context.Background())
	if b, _ := tk.worklog(); a != b || looked != 1 {
		t.Errorf("looked up %d times, want once", looked)
	}
}
