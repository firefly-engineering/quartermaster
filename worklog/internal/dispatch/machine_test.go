package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// A clone is made on the dispatcher's machine and nowhere else: its directory, each command run in
// it and its exclude file are there, and this disk has nothing at its path. One that fails partway
// is removed there, even once the dispatch was given up.
func TestCloneOnMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.withOrigin(t, f.gitRepo, "o/g")
	ws := filepath.Join(f.root, "o", "g", "issue-5")
	info := ws + "/.git/info/exclude"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failing := ""
	var m *machinetest.Fake
	m = machinetest.New(map[string]machinetest.Program{"git": func(_ context.Context, c machine.Command) (_, stderr []byte, code int) {
		if c.Args[0] == "clone" {
			m.Mkdir(filepath.Dir(info))
			if err := m.WriteFile(t.Context(), info, []byte("# git's own"), 0o644); err != nil {
				t.Error(err)
			}
		}
		if failing != "" && slices.Contains(c.Args, failing) {
			cancel()
			return nil, []byte("no " + failing), 1
		}
		return nil, nil, 0
	}})
	f.d.Machine = m

	if _, err := f.d.cloneWorkspace(ctx, f.gitRepo, ws, "issue-5"); err != nil {
		t.Fatal(err)
	}
	if b, _, ok := m.File(info); !ok || string(b) != "# git's own\n"+excluded+"\n" {
		t.Errorf("exclude %q", b)
	}
	if _, err := f.d.cloneWorkspace(ctx, f.gitRepo, ws, "issue-5"); err == nil || !strings.Contains(err.Error(), "move it away first") {
		t.Errorf("over a checkout that is there: %v", err)
	}

	ws2 := filepath.Join(f.root, "o", "g", "issue-6")
	info, failing = ws2+"/.git/info/exclude", "switch"
	if _, err := f.d.cloneWorkspace(ctx, f.gitRepo, ws2, "issue-6"); err == nil {
		t.Error("the failure is not reported")
	}
	if there, err := machine.Exists(t.Context(), m, ws2); err != nil || there {
		t.Errorf("the half-made clone is there: %v, %v", there, err)
	}
	if _, err := os.Lstat(f.root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("made on this disk: %v", err)
	}
}

// A template of git's whose exclude file is a link is followed, and the file it names, which other
// repositories share, is not written.
func TestCloneTemplateLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	shared, git := filepath.Join(dir, "shared"), filepath.Join(dir, "ws", ".git")
	write(t, shared, "*.swp")
	path := filepath.Join(git, "info", "exclude")
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(shared, path)); err != nil {
		t.Fatal(err)
	}
	if err := excludeOn(t.Context(), machine.Local(hosttools.Tools{}), git); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "*.swp\n"+excluded+"\n" {
		t.Errorf("exclude %q, %v", b, err)
	}
	if b, err := os.ReadFile(shared); err != nil || string(b) != "*.swp" {
		t.Errorf("the shared file %q, %v", b, err)
	}
}
