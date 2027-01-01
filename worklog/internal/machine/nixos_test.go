package machine_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// A program that only NixOS's own directory holds is found under a PATH that lacks it, here and on
// another machine, and after what that PATH holds.
func TestNixOSProgram(t *testing.T) {
	t.Parallel()
	_, far, _ := studio(t)
	for name, m := range map[string]machine.Machine{"local": machine.Local(tools()), "rex": far} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			system, own := t.TempDir(), t.TempDir()
			m := machine.NixOSAt(m, system)
			for path, says := range map[string]string{
				filepath.Join(system, "qm-only-there"): "system", filepath.Join(system, "qm-both"): "system", filepath.Join(own, "qm-both"): "own",
			} {
				if err := exectest.WriteScript(path, "echo "+says+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			for program, want := range map[string]string{"qm-only-there": "system\n", "qm-both": "own\n"} {
				out, err := m.Run(t.Context(), machine.Command{Program: program, Env: []string{"PATH=" + own}})
				if err != nil || string(out) != want {
					t.Errorf("%s: %q, %v, want %q", program, out, err, want)
				}
			}
		})
	}
}

// onNixOS is a machine whose /usr/bin and /bin hold nothing a script runs by name, whose NixOSPath is dir, and
// whose commands get a PATH with no program.
type onNixOS struct {
	machine.Machine
	dir string
}

func (m onNixOS) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	args := append([]string(nil), c.Args...)
	if c.Program == "/bin/sh" {
		const system = "/usr/bin:/bin:" + machine.NixOSPath
		if !strings.Contains(args[1], system) {
			return nil, errors.New("a script that does not look in " + system)
		}
		args[1] = strings.Replace(args[1], system, "/none:"+m.dir, 1)
	}
	c.Args, c.Env = args, []string{"PATH=/none", "HOME=/home/dev"}
	return m.Machine.Run(ctx, c)
}

// The scripts of the package's functions find their programs in NixOS's own directory.
func TestNixOSScripts(t *testing.T) {
	t.Parallel()
	system, dir := t.TempDir(), realDir(t)
	for _, tool := range []string{"head", "ln", "mkdir", "mv", "readlink", "rm", "uname"} {
		at, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(at, filepath.Join(system, tool)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, m := t.Context(), onNixOS{machine.Local(tools()), system}
	in := func(name string) string { return filepath.Join(dir, name) }
	if err := os.WriteFile(in("file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", in("link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nothing", in("dangling")); err != nil {
		t.Fatal(err)
	}
	if err := machine.MkdirAll(ctx, m, in("a/b")); err != nil {
		t.Error(err)
	}
	if err := machine.MkdirIn(ctx, m, dir, 0o755, "c", "d"); err != nil {
		t.Error(err)
	}
	if err := machine.Rename(ctx, m, in("a"), in("moved")); err != nil {
		t.Error(err)
	}
	if got, err := machine.RealPath(ctx, m, in("link")); err != nil || got != in("file") {
		t.Errorf("RealPath: %q, %v", got, err)
	}
	if got, err := machine.Look(ctx, m, in("dangling")); err != nil || got[0] != (machine.Found{Link: true}) {
		t.Errorf("Look: %+v, %v", got, err)
	}
	if err := machine.Replace(ctx, m, in("file"), in("c/file")); err != nil {
		t.Error(err)
	}
	if got, err := machine.Take(ctx, m, dir, "c", "file", in("private"), 10); err != nil || string(got) != "data" {
		t.Errorf("Take: %q, %v", got, err)
	}
	if got, err := machine.FactsOf(ctx, m); err != nil || got.State != "/home/dev/.local/state" || strings.HasPrefix(got.System, "-") {
		t.Errorf("FactsOf: %+v, %v", got, err)
	}
}

// Another machine whose shell has a PATH with no program runs a command all the same, by way of the system's
// directories, leaves that PATH to it, and keeps nothing of it.
func TestRemoteNarrowPath(t *testing.T) {
	t.Parallel()
	f, m, home := studio(t)
	f.Edit(func(s *rextest.State) { s.Path = "/none" })
	for _, env := range [][]string{nil, {"PATH=/none"}} {
		out, err := m.Run(t.Context(), machine.Command{Program: "/bin/sh", Args: []string{"-c", `echo "$PATH"`}, Env: env})
		if err != nil || string(out) != "/none\n" {
			t.Errorf("with environment %q: %q, %v", env, out, err)
		}
	}
	file := filepath.Join(realDir(t), "file")
	if err := m.WriteFile(t.Context(), file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := m.CopyOut(t.Context(), file, 10); err != nil || string(got) != "data" {
		t.Errorf("CopyOut: %q, %v", got, err)
	}
	if left, err := os.ReadDir(home); err != nil || len(left) != 0 {
		t.Errorf("left in its home: %v, %v", left, err)
	}
}
