package machine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// tools are a host with no program but the system's, which its PATH alone names.
func tools() hosttools.Tools { return hosttools.Tools{Env: []string{"PATH=" + exectest.Path()}} }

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
	return f, machine.Remote(f.Client(), "studio", temp, filepath.Join(temp, "lock"), nothingLeft(t)), home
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
		machinetest.Contract(t, machine.Local(tools()), program(t), realDir(t))
	})
	t.Run("fake", func(t *testing.T) {
		t.Parallel()
		var f *machinetest.Fake
		sh := func(context.Context, machine.Command) ([]byte, []byte, int) { return nil, nil, 0 } // found, which is all its part asks
		f = machinetest.New(map[string]machinetest.Program{"sh": sh, "/bin/program": func(ctx context.Context, c machine.Command) ([]byte, []byte, int) {
			return f.Act(ctx, c)
		}})
		f.Mkdir("/work")
		machinetest.Contract(t, f, "/bin/program", "/work")
	})
	t.Run("rex", func(t *testing.T) {
		t.Parallel()
		f, m, home := studio(t)
		machinetest.Contract(t, m, program(t), realDir(t))

		// Every call went to the machine, nothing is left on it, and no pane of a command stays open.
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
	if err := machine.Local(tools()).CopyIn(t.Context(), src, filepath.Join(to, "dst")); !errors.Is(err, os.ErrPermission) {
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
	for _, call := range []string{"session.list", "session.list_blocks", "new", "tab-label", "label", "cp", "run"} {
		f, m, _ := studio(t)
		f.Edit(func(s *rextest.State) {
			s.Fail = map[string]string{call: "no server"}
			if call == "session.list_blocks" {
				s.Workspace("w1", machine.Session) // whose panes are asked for
			}
		})
		_, err := m.Run(t.Context(), machine.Command{Program: "/bin/sh", Args: []string{"-c", "exit 0"}})
		if exit := (*command.ExitError)(nil); err == nil || errors.As(err, &exit) || !strings.Contains(err.Error(), "machine studio: ") || !strings.Contains(err.Error(), "no server") {
			t.Errorf("%s: %v", call, err)
		}
		// Before the copy, nothing was run.
		if silent := errors.Is(err, machine.ErrNotReachable); silent != (call != "cp" && call != "run") {
			t.Errorf("%s: not reachable is %t: %v", call, silent, err)
		}
		if said := err != nil && strings.Contains(err.Error(), "is left on studio"); said != (call == "run") {
			t.Errorf("%s: %v", call, err)
		}
		if tabs := tabs(f); (call == "tab-label" || call == "label") && len(tabs) != 0 {
			t.Errorf("%s: left tabs %q, which nobody would find again", call, tabs)
		}
	}
	if _, err := machine.Remote(rex.Client{}, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), nothingLeft(t)).Run(t.Context(), machine.Command{Program: "/bin/sh"}); err == nil || !strings.Contains(err.Error(), "rex not found") {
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
		if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "; rm -rf ") }) {
			return nil, &rex.ExitError{Args: args, Stderr: []byte("no server")}
		}
		return f.Run(ctx, args...)
	}
	var left []error
	m := machine.Remote(c, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), func(err error) { left = append(left, err) })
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
				return machine.Take(t.Context(), machine.Local(tools()), root, "dir", "file", private, 10)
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
		Program: "/bin/sh", Args: []string{"-c", `PATH=$2; cat; ls "$1"/.quartermaster-*; grep -rl s3cret "$1"; :`, "sh", home, exectest.Path()},
		Env: []string{"TOKEN=s3cret"}, Stdin: []byte("input\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "input\nresult\nrun\n"; string(out) != want { // the script greps for the token, and finds none
		t.Errorf("on disk as it runs: %q, want %q", out, want)
	}
	// What is typed into a terminal or run in one is in the calls.
	for _, secret := range []string{"s3cret", "TOKEN", "input", "grep -rl"} {
		if calls := strings.Join(f.Calls(), "\n"); strings.Contains(calls, secret) {
			t.Errorf("a call holds %q:\n%s", secret, calls)
		}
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
	if _, err := machine.Remote(c, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), nothingLeft(t)).Run(ctx, machine.Command{Program: "test"}); !errors.Is(err, context.Canceled) {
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
	if _, err := machine.Remote(f.Client(), "studio", "", "", nothingLeft(t)).Run(t.Context(), machine.Command{Program: "p"}); err == nil {
		t.Error("ran with no temporary directory")
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("calls %q", calls)
	}
}

// tabs are the tabs of f's sessions, `<session>/<window> <label>`, one for each pane.
func tabs(f *rextest.Fake) (out []string) {
	f.Edit(func(s *rextest.State) {
		for _, sess := range s.Sessions {
			for _, b := range sess.Blocks {
				out = append(out, sess.ID+"/"+b.Window+" "+sess.WindowLabels[b.Window])
			}
		}
	})
	return out
}

// tabCalls are how many calls to f made or closed a tab.
func tabCalls(f *rextest.Fake) (n int) {
	for _, c := range f.Calls() {
		c = strings.TrimPrefix(c, "-S studio ")
		if strings.HasPrefix(c, "new ") || strings.HasPrefix(c, "window ") || strings.HasPrefix(c, "close ") {
			n++
		}
	}
	return n
}

// echo runs a command on m that writes text and exits with code, and checks that both come back.
func echo(t *testing.T, m machine.Machine, text string, code int) {
	t.Helper()
	out, err := m.Run(t.Context(), machine.Command{Program: "/bin/sh", Args: []string{"-c", `printf %s "$1"; exit "$2"`, "sh", text, strconv.Itoa(code)}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		if exit.Code != code || string(exit.Stdout) != text {
			t.Errorf("%q, status %d; want %q, %d", exit.Stdout, exit.Code, text, code)
		}
	} else if err != nil || code != 0 || string(out) != text {
		t.Errorf("%q, %v; want %q, status %d", out, err, text, code)
	}
}

// Commands one after the other and at once, of several processes, share one tab, which only the first of
// them makes.
func TestRemoteOneTab(t *testing.T) {
	t.Parallel()
	f := rextest.New(t)
	home, lock := realDir(t), filepath.Join(t.TempDir(), "lock")
	f.Edit(func(s *rextest.State) { s.Home, s.Path = home, os.Getenv("PATH") })
	process := func() machine.Machine {
		return machine.Remote(f.Client(), "studio", t.TempDir(), lock, nothingLeft(t))
	}
	atOnce := func() {
		var all sync.WaitGroup
		for i := range 4 {
			m := process()
			all.Go(func() { echo(t, m, "at once "+strconv.Itoa(i), i) })
		}
		all.Wait()
	}
	atOnce() // with no tab yet
	made := tabs(f)
	if len(made) != 1 || !strings.HasSuffix(made[0], " "+machine.Tab) || tabCalls(f) != 1 {
		t.Fatalf("tabs %q after %d calls that make or close one", made, tabCalls(f))
	}
	f.ClearCalls()
	m := process()
	for i := range 20 {
		echo(t, m, "in a row "+strconv.Itoa(i), i%3)
	}
	atOnce()
	if got := tabs(f); !slices.Equal(got, made) || tabCalls(f) != 0 {
		t.Errorf("tabs %q after %d calls that make or close one, want %q as before", got, tabCalls(f), made)
	}
}

// hang starts a command on m that does not end, and returns once it runs, with its end.
func hang(ctx context.Context, t *testing.T, m machine.Machine) <-chan error {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started")
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(ctx, machine.Command{Program: "/bin/sh", Args: []string{"-c", `: >"$1"; exec sleep 20`, "sh", started}})
		done <- err
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			return done
		}
		select {
		case err := <-done:
			t.Fatalf("ended before it hung: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A tab closed by hand ends the command in it, as a failure of the machine, and the next makes it again,
// also when it is closed between the look for it and the command.
func TestRemoteTabClosed(t *testing.T) {
	t.Parallel()
	f, m, home := studio(t)
	closeTab := func() {
		tab, _, _ := strings.Cut(tabs(f)[0], " ")
		if err := f.Client().TabClose(t.Context(), tab); err != nil {
			t.Error(err)
		}
	}
	done := hang(t.Context(), t, m)
	closeTab()
	err := <-done
	if exit := (*command.ExitError)(nil); err == nil || errors.As(err, &exit) || !strings.Contains(err.Error(), "machine studio: ") {
		t.Errorf("in a tab that was closed: %v", err)
	}
	closeTab()
	echo(t, m, "again", 0)

	c, once := f.Client(), false
	c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "run") && !once {
			once = true
			closeTab()
		}
		return f.Run(ctx, args...)
	}
	echo(t, machine.Remote(c, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), nothingLeft(t)), "in between", 3)
	if got := tabs(f); len(got) != 1 || !strings.HasSuffix(got[0], " "+machine.Tab) {
		t.Errorf("tabs %q", got)
	}
	if left, err := os.ReadDir(home); err != nil || len(left) != 0 {
		t.Errorf("left: %v, %v", left, err)
	}
}

// bound is a context whose deadline passes when the test says, so that a slow start is never past it.
type bound struct {
	context.Context
	passed chan struct{}
}

func (b bound) Done() <-chan struct{} { return b.passed }

func (b bound) Err() error {
	select {
	case <-b.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A command that outlives its bound is stopped, holds up no other meanwhile, and leaves the tab.
func TestRemoteOutlivesItsBound(t *testing.T) {
	t.Parallel()
	f, m, _ := studio(t)
	ctx := bound{t.Context(), make(chan struct{})}
	done := hang(ctx, t, m)
	echo(t, m, "beside it", 0)
	if len(tabs(f)) != 2 {
		t.Errorf("panes %q, want the one that stays and the one that hangs", tabs(f))
	}
	close(ctx.passed)
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	if got := tabs(f); len(got) != 1 {
		t.Errorf("panes %q, want the one that stays", got)
	}
	echo(t, m, "after it", 0)
	if tabCalls(f) != 1 {
		t.Errorf("%d calls made or closed a tab, want the first alone", tabCalls(f))
	}
}

// A command rex refuses a pane for, as in a full window, fails with rex's reason and is not tried again
// while the tab is there.
func TestRemoteNoPane(t *testing.T) {
	t.Parallel()
	f, m, _ := studio(t)
	echo(t, m, "first", 0)
	f.ClearCalls()
	f.Edit(func(s *rextest.State) { s.Fail = map[string]string{"run": "too many panes"} })
	_, err := m.Run(t.Context(), machine.Command{Program: "test"})
	if err == nil || errors.Is(err, machine.ErrNotReachable) || !strings.Contains(err.Error(), "too many panes") {
		t.Errorf("%v", err)
	}
	runs := 0
	for _, c := range f.Calls() {
		if strings.HasPrefix(c, "-S studio run ") {
			runs++
		}
	}
	if runs != 2 || tabCalls(f) != 0 { // the command, and removing its directory
		t.Errorf("%d runs, want 2, in calls %q", runs, f.Calls())
	}
}

// A caller that gives up while the tab is made leaves one that the next command finds.
func TestRemoteGivenUpWhileTabMade(t *testing.T) {
	t.Parallel()
	for _, call := range []string{"new", "session.set_window_label", "session.set_block_label"} {
		f, _, _ := studio(t)
		ctx, cancel := context.WithCancel(t.Context())
		c := f.Client()
		c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, call) {
				cancel()
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return f.Run(ctx, args...)
		}
		m := machine.Remote(c, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), nothingLeft(t))
		if _, err := m.Run(ctx, machine.Command{Program: "test"}); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", call, err)
		}
		echo(t, m, "next", 0)
		if got := tabs(f); len(got) != 1 || tabCalls(f) != 1 {
			t.Errorf("%s: tabs %q, made or closed by %d calls", call, got, tabCalls(f))
		}
	}
}

// Before a command is run, a rex that does not answer is a machine that is not reachable, at any call,
// and a session closed since it was listed is one that is not there.
func TestRemoteLookFails(t *testing.T) {
	t.Parallel()
	f, m, _ := studio(t)
	f.Edit(func(s *rextest.State) {
		s.Workspace("w1", machine.Session)
		s.Fail = map[string]string{"session.list_blocks": "no route"}
	})
	if _, err := m.Run(t.Context(), machine.Command{Program: "test"}); !errors.Is(err, machine.ErrNotReachable) {
		t.Errorf("no answer: %v", err)
	}
	c := f.Client()
	c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "session.list_blocks") {
			f.Edit(func(s *rextest.State) {
				s.Fail = nil
				s.Sessions = slices.DeleteFunc(s.Sessions, func(x rextest.Session) bool { return x.ID == "w1" })
			})
		}
		return f.Run(ctx, args...)
	}
	echo(t, machine.Remote(c, "studio", t.TempDir(), filepath.Join(t.TempDir(), "lock"), nothingLeft(t)), "made", 0)
}
