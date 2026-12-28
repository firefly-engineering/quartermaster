package machine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// realDir is a new directory by its real path, as a command there sees it.
func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func program(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "program")
	if err := exectest.WriteScript(p, machinetest.Script); err != nil {
		t.Fatal(err)
	}
	return p
}

// studio is a fake rex whose server stands in for another machine, and that machine.
func studio(t *testing.T) (*rextest.Fake, machine.Machine, string) {
	t.Helper()
	home, temp := realDir(t), t.TempDir()
	f := rextest.New(t)
	f.Edit(func(s *rextest.State) { s.Home, s.Path = home, os.Getenv("PATH") })
	return f, machine.Remote(f.Client(), "studio", temp, nothingLeft(t)), home
}

// nothingLeft fails t when a machine leaves files behind.
func nothingLeft(t *testing.T) func(error) {
	return func(err error) { t.Errorf("left behind: %v", err) }
}

// The same table holds for the machine the worklog runs on, the fake, and one reached through rex.
func TestContract(t *testing.T) {
	t.Parallel()
	t.Run("local", func(t *testing.T) {
		t.Parallel()
		machinetest.Contract(t, machine.Local(hosttools.Tools{}), program(t), realDir(t))
	})
	t.Run("fake", func(t *testing.T) {
		t.Parallel()
		var f *machinetest.Fake
		f = machinetest.New(map[string]machinetest.Program{"/bin/program": func(ctx context.Context, c machine.Command) ([]byte, []byte, int) {
			return f.Act(ctx, c)
		}})
		f.Mkdir("/work")
		machinetest.Contract(t, f, "/bin/program", "/work")
	})
	t.Run("rex", func(t *testing.T) {
		t.Parallel()
		f, m, home := studio(t)
		machinetest.Contract(t, m, program(t), realDir(t))

		// Every call went to the machine, nothing is left on it, and no window stays open.
		for _, c := range f.Calls() {
			if !strings.HasPrefix(c, "-S studio ") {
				t.Errorf("a call not on studio: %s", c)
			}
		}
		if left, err := os.ReadDir(home); err != nil || len(left) != 0 {
			t.Errorf("left in its home: %v, %v", left, err)
		}
		f.Edit(func(s *rextest.State) {
			if len(s.Sessions) != 1 || s.Sessions[0].Label != machine.Session || len(s.Sessions[0].Blocks) != 1 {
				t.Errorf("sessions %+v, want one with its own shell alone", s.Sessions)
			}
		})
	})
}

// jj, git and gh are the host's own clients; one it has none of is not looked up on PATH.
func TestLocalHostTools(t *testing.T) {
	t.Parallel()
	var got []string
	m := machine.Local(hosttools.Tools{Git: func(_ context.Context, dir string, args ...string) ([]byte, error) {
		got = append([]string{dir}, args...)
		return []byte("out"), nil
	}})
	if out, err := m.Run(t.Context(), machine.Command{Program: "git", Dir: "/r", Args: []string{"status"}}); err != nil || string(out) != "out" || !slices.Equal(got, []string{"/r", "status"}) {
		t.Errorf("git: %q, %v, given %q", out, err, got)
	}
	if _, err := m.Run(t.Context(), machine.Command{Program: "jj"}); !errors.Is(err, command.NotFound("jj")) {
		t.Errorf("jj: %v", err)
	}
	// What the client cannot be given is refused, never run by another program of that name.
	got = nil
	for name, c := range map[string]machine.Command{"an environment": {Env: []string{}}, "an input": {Stdin: []byte{}}, "a bound": {MaxOutput: 1}} {
		c.Program = "git"
		if _, err := m.Run(t.Context(), c); err == nil || !strings.Contains(err.Error(), "the host's own client") || got != nil {
			t.Errorf("git with %s: %v, given %q", name, err, got)
		}
	}
}

// The host's own git and jj are given up on whole too: nothing they started is left writing.
func TestLocalHostToolGivenUp(t *testing.T) {
	t.Parallel()
	beat := filepath.Join(t.TempDir(), "beat")
	m := machine.Local(hosttools.Tools{Git: hosttools.Program(program(t), nil)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(ctx, machine.Command{Program: "git", Args: []string{"beat", "", beat}})
		done <- err
	}()
	size := func() int64 {
		fi, err := os.Stat(beat)
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	for size() == 0 {
		select {
		case err := <-done:
			t.Fatalf("ended before it was given up on: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	before := size()
	time.Sleep(300 * time.Millisecond)
	if after := size(); after != before {
		t.Errorf("still writing: %d bytes, then %d", before, after)
	}
}

// A directory that cannot be copied whole leaves nothing, though a read-only one in it was.
func TestLocalCopyInFails(t *testing.T) {
	t.Parallel()
	src, to := t.TempDir(), t.TempDir()
	sub := filepath.Join(src, "a")
	if err := errors.Join(os.Mkdir(sub, 0o755), os.WriteFile(filepath.Join(sub, "f"), nil, 0o644), os.Chmod(sub, 0o555),
		os.WriteFile(filepath.Join(src, "b"), nil, 0o000)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(sub, 0o755); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.ReadFile(filepath.Join(src, "b")); err == nil {
		t.Skip("this user reads every file")
	}
	if err := machine.Local(hosttools.Tools{}).CopyIn(t.Context(), src, filepath.Join(to, "dst")); !errors.Is(err, os.ErrPermission) {
		t.Error(err)
	}
	if left, err := os.ReadDir(to); err != nil || len(left) != 0 {
		t.Errorf("left: %v, %v", left, err)
	}
}

// A rex that fails is an error of the machine, never the command's own failure, whatever rex exits
// with, and what a failure leaves there is said.
func TestRemoteRexFails(t *testing.T) {
	t.Parallel()
	for _, call := range []string{"session.list", "new", "cp", "run"} {
		f, m, _ := studio(t)
		f.Edit(func(s *rextest.State) { s.Fail = map[string]string{call: "no server"} })
		_, err := m.Run(t.Context(), machine.Command{Program: "/bin/sh", Args: []string{"-c", "exit 0"}})
		if exit := (*command.ExitError)(nil); err == nil || errors.As(err, &exit) || !strings.Contains(err.Error(), "machine studio: ") || !strings.Contains(err.Error(), "no server") {
			t.Errorf("%s: %v", call, err)
		}
		if said := err != nil && strings.Contains(err.Error(), "is left on studio"); said != (call == "run") {
			t.Errorf("%s: %v", call, err)
		}
	}
	if _, err := machine.Remote(rex.Client{}, "studio", t.TempDir(), nothingLeft(t)).Run(t.Context(), machine.Command{Program: "/bin/sh"}); err == nil || !strings.Contains(err.Error(), "rex not found") {
		t.Errorf("no rex: %v", err)
	}
}

// A command that did its work is no failure when only its files are left there, which leftBehind is
// told; one that failed stays a failure, and says it itself.
func TestRemoteLeftBehind(t *testing.T) {
	t.Parallel()
	f, _, home := studio(t)
	c := f.Client()
	c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "rm -rf ") }) {
			return nil, &rex.ExitError{Args: args, Stderr: []byte("no server")}
		}
		return f.Run(ctx, args...)
	}
	var left []error
	m := machine.Remote(c, "studio", t.TempDir(), func(err error) { left = append(left, err) })
	sh := func(script string) ([]byte, error) {
		return m.Run(t.Context(), machine.Command{Program: "/bin/sh", Args: []string{"-c", script}})
	}
	out, err := sh("echo out")
	if err != nil || string(out) != "out\n" || len(left) != 1 || !strings.Contains(left[0].Error(), "is left on studio") {
		t.Errorf("%q, %v, left %v", out, err, left)
	}
	_, err = sh("exit 3")
	if exit := (*command.ExitError)(nil); !errors.As(err, &exit) || exit.Code != 3 || !strings.Contains(err.Error(), "is left on studio") || len(left) != 1 {
		t.Errorf("a failing command: %v, left %v", err, left)
	}

	dir := filepath.Join(home, "made")
	if err := machine.MkdirAll(t.Context(), m, dir); err != nil {
		t.Error(err)
	}
	if there, err := machine.Exists(t.Context(), m, dir); err != nil || !there {
		t.Errorf("exists %v, %v", there, err)
	}
	if err := m.WriteFile(t.Context(), dir+"/file", []byte("x"), 0o644); err != nil {
		t.Error(err)
	}
	if b, err := m.CopyOut(t.Context(), dir+"/file", 1); err != nil || string(b) != "x" {
		t.Errorf("%q, %v", b, err)
	}
	if err := machine.Remove(t.Context(), m, dir); err != nil {
		t.Error(err)
	}
}

// While an agent keeps swapping a file, or its directory, for a link, no more than the file or a refusal
// comes of taking it, and nothing is left of the tries.
func TestTakeSwapped(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"dir", "dir/file"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			away, root, private := realDir(t), realDir(t), filepath.Join(realDir(t), "private")
			at, aside, target := filepath.Join(root, what), filepath.Join(root, "aside"), away
			if what != "dir" {
				target = filepath.Join(away, "file")
			}
			if err := errors.Join(os.WriteFile(filepath.Join(away, "file"), []byte("SECRET"), 0o644),
				os.Mkdir(filepath.Join(root, "dir"), 0o755), os.WriteFile(filepath.Join(root, "dir", "file"), []byte("own"), 0o644)); err != nil {
				t.Fatal(err)
			}
			stop, stopped := make(chan struct{}), make(chan error, 1)
			go func() {
				for {
					select {
					case <-stop:
						stopped <- nil
						return
					default:
					}
					if err := errors.Join(os.Rename(at, aside), os.Symlink(target, at), os.Remove(at), os.Rename(aside, at)); err != nil {
						stopped <- err
						return
					}
				}
			}()
			take := func() ([]byte, error) {
				return machine.Take(t.Context(), machine.Local(hosttools.Tools{}), root, "dir", "file", private, 10)
			}
			for range 40 {
				if b, err := take(); err == nil && string(b) != "own" {
					t.Errorf("took %q", b)
				}
			}
			close(stop)
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			if b, err := take(); err != nil || string(b) != "own" { // else the ones above may have failed for another reason
				t.Errorf("with nothing swapped: %q, %v", b, err)
			}
			if left, err := os.ReadDir(private); len(left) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("left: %v, %v", left, err)
			}
		})
	}
}

// What is half made is removed once its caller has given up, but not waited on for ever.
func TestUndo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ran := false
	m := machinetest.New(map[string]machinetest.Program{"rm": func(ctx context.Context, _ machine.Command) (_, _ []byte, code int) {
		_, bounded := ctx.Deadline()
		ran = bounded && ctx.Err() == nil
		return nil, nil, 0
	}})
	if err := machine.Undo(ctx, m, "/ws"); err != nil || !ran {
		t.Errorf("%v, removed within a bound: %v", err, ran)
	}
}

// While a command runs, neither it nor its input is on the machine's disk, and no call to rex shows
// its environment.
func TestRemoteKeepsNoSecret(t *testing.T) {
	t.Parallel()
	f, m, home := studio(t)
	out, err := m.Run(t.Context(), machine.Command{
		Program: "/bin/sh", Args: []string{"-c", `PATH=/usr/bin:/bin; cat; ls "$1"/.quartermaster-*; grep -rl s3cret "$1"; :`, "sh", home},
		Env: []string{"TOKEN=s3cret"}, Stdin: []byte("input\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "input\nresult\nrun\n"; string(out) != want {
		t.Errorf("on disk as it runs: %q, want %q", out, want)
	}
	if calls := strings.Join(f.Calls(), "\n"); strings.Contains(calls, "s3cret") {
		t.Errorf("a call holds the token:\n%s", calls)
	}
}

// A command given up on while it is sent may have arrived, so what holds it is removed.
func TestRemoteGivenUpWhileCopied(t *testing.T) {
	t.Parallel()
	f, _, home := studio(t)
	ctx, cancel := context.WithCancel(t.Context())
	c := f.Client()
	c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := f.Run(ctx, args...)
		if slices.Contains(args, "cp") {
			cancel()
			return nil, &rex.ExitError{Args: args}
		}
		return out, err
	}
	if _, err := machine.Remote(c, "studio", t.TempDir(), nothingLeft(t)).Run(ctx, machine.Command{Program: "test"}); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if left, err := os.ReadDir(home); err != nil || len(left) != 0 {
		t.Errorf("left: %v, %v", left, err)
	}
}

// A command no script can hold is refused before anything is sent.
func TestRemoteRefuses(t *testing.T) {
	t.Parallel()
	f, m, _ := studio(t)
	for name, c := range map[string]machine.Command{
		"no program": {}, "an option": {Program: "-x"}, "a NUL": {Program: "p", Args: []string{"a\x00b"}},
		"a name no shell exports": {Program: "p", Env: []string{"A;B=1"}}, "no name": {Program: "p", Env: []string{"=1"}},
		"a name bash keeps": {Program: "p", Env: []string{"UID=1"}},
	} {
		if _, err := m.Run(t.Context(), c); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := m.WriteFile(t.Context(), "relative", nil, 0o644); err == nil {
		t.Error("written to a relative path")
	}
	if _, err := machine.Remote(f.Client(), "studio", "", nothingLeft(t)).Run(t.Context(), machine.Command{Program: "p"}); err == nil {
		t.Error("ran with no temporary directory")
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("calls %q", calls)
	}
}
