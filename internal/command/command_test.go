package command

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// script writes an executable shell script with body and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake")
	if err := exectest.WriteScript(p, body); err != nil {
		t.Fatal(err)
	}
	return p
}

// A detached run is a session of its own, writes to its log, and gives its end once.
func TestDetach(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "log")
	exited, err := Call{Path: "/bin/sh", Args: []string{"-c", "echo out; echo $A >&2; exit 3"}, Env: []string{"A=err"}}.Detach(log)
	if err != nil {
		t.Fatal(err)
	}
	var exit *ExitError
	if err := <-exited; !errors.As(err, &exit) || exit.Code != 3 || exit.Message() != "out\nerr" {
		t.Errorf("ended with %v", err)
	}
	if err, open := <-exited; err != nil || open {
		t.Errorf("a second end: %v", err)
	}
	if _, err := (Call{Path: "sh"}).Detach(log); err == nil {
		t.Error("a name was looked up on PATH")
	}
}

// TestNilEnvIsEmpty runs the child with an empty environment for a nil env, so it inherits
// none of this process's: HOME, set for every test run, is unset in the child.
func TestNilEnvIsEmpty(t *testing.T) {
	t.Parallel()
	out, err := Run(context.Background(), script(t, `printf '%s' "${HOME-unset}"`), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "unset" {
		t.Errorf("HOME = %q, want unset", out)
	}
}

// TestDirAndEnv runs the child in dir, with env as its whole environment.
func TestDirAndEnv(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := Run(context.Background(), script(t, `printf '%s %s' "$(pwd -P)" "$QM"`), dir,
		[]string{"QM=set"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := dir + " set"; string(out) != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

// TestExitError is a non-zero exit: an *ExitError with the args and both streams, whose
// Message is standard error, else standard output, trimmed.
func TestExitError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		code             int
	}{
		{"stderr", "echo out; echo ' err ' >&2; exit 1\n", "err", 1},
		{"stdout", "echo ' out '; exit 2\n", "out", 2},
		{"a signal", "echo out; kill -9 $$\n", "out", 137},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Run(context.Background(), script(t, tc.body), "", nil, []string{"a", "b"})
			var exit *ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("err = %v, want an *ExitError", err)
			}
			if got := strings.Join(exit.Args, " "); got != "a b" {
				t.Errorf("Args = %q, want %q", got, "a b")
			}
			if exit.Code != tc.code {
				t.Errorf("Code = %d, want %d", exit.Code, tc.code)
			}
			if got := exit.Message(); got != tc.want {
				t.Errorf("Message() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMissingPath is a run that never started: an error, and not an *ExitError. A bare name,
// as "sh", is never looked up on PATH.
func TestMissingPath(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", "sh", filepath.Join(t.TempDir(), "absent")} {
		_, err := Run(context.Background(), path, "", nil, nil)
		var exit *ExitError
		if err == nil || errors.As(err, &exit) {
			t.Errorf("Run(%q) err = %v, want a start error", path, err)
		}
	}
}

// TestCallStdin gives the child Stdin as its standard input; one that reads none of it is no
// failure.
func TestCallStdin(t *testing.T) {
	t.Parallel()
	in := strings.Repeat("some input\n", 20000) // more than a pipe holds
	out, err := Call{Path: script(t, "cat\n"), Env: []string{"PATH=/usr/bin:/bin"}, Stdin: []byte(in)}.Run(t.Context())
	if err != nil || string(out) != in {
		t.Errorf("read %d bytes of %d, %v", len(out), len(in), err)
	}
	if out, err = (Call{Path: script(t, "echo done\n"), Stdin: []byte(in)}).Run(t.Context()); err != nil || string(out) != "done\n" {
		t.Errorf("out = %q, %v", out, err)
	}
}

// TestCallMaxOutput refuses a run that writes more than MaxOutput, and takes one that writes just that.
func TestCallMaxOutput(t *testing.T) {
	t.Parallel()
	c := Call{Path: script(t, "printf 12345\n"), MaxOutput: 5}
	if out, err := c.Run(t.Context()); err != nil || string(out) != "12345" {
		t.Errorf("at the limit: %q, %v", out, err)
	}
	c.MaxOutput = 4
	if out, err := c.Run(t.Context()); !errors.Is(err, ErrOutput) || out != nil {
		t.Errorf("over the limit: %q, %v", out, err)
	}
}

// TestCallWaitDelay returns soon after the context ends, though a grandchild still holds the
// child's standard output.
func TestCallWaitDelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c := Call{Path: script(t, "sleep 20 &\nwait\n"), Env: []string{"PATH=/usr/bin:/bin"}, WaitDelay: 50 * time.Millisecond}
	start := time.Now()
	if _, err := c.Run(ctx); err == nil {
		t.Error("no error")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("returned after %v", d)
	}
}

// TestCallDetached runs the child in a session of its own, which it leads: it is then the leader of
// a process group too, which a signal to the group of its own id finds. The signal is given by -s: dash
// takes the -- after a -0 for a process id.
func TestCallDetached(t *testing.T) {
	t.Parallel()
	for detached, want := range map[bool]string{false: "ours", true: "own"} {
		c := Call{Path: script(t, "if kill -s 0 -- -$$ 2>/dev/null; then echo own; else echo ours; fi\n"), Detached: detached}
		if out, err := c.Run(t.Context()); err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("detached %v: %q, %v, want %s", detached, out, err, want)
		}
	}
}

// TestCallGroup ends a child with everything it started once the context ends, though the child itself
// has exited and left another that holds its output.
func TestCallGroup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c := Call{Path: script(t, "sleep 20 &\n"), Env: []string{"PATH=/usr/bin:/bin"}, Group: true}
	start := time.Now()
	_, _ = c.Run(ctx) // the child ended well: whether that is an error is not what is asked
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("returned after %v", d)
	}
}

// TestLookPath finds the first executable on the last PATH set, skips relative directories, and looks
// in the others given after it.
func TestLookPath(t *testing.T) {
	t.Parallel()
	p := script(t, "")
	dir, env := filepath.Dir(p), []string{"PATH=/none", "PATH=.:" + t.TempDir()}
	if got, err := LookPath("fake", append(env, "PATH=.:"+dir)); err != nil || got != p {
		t.Errorf("on PATH: %q, %v", got, err)
	}
	if got, err := LookPath("fake", env, dir); err != nil || got != p {
		t.Errorf("after PATH: %q, %v", got, err)
	}
	if got, err := LookPath("./fake", nil); err != nil || got != "./fake" {
		t.Errorf("a path: %q, %v", got, err)
	}
	if _, err := LookPath("fake", env); !errors.Is(err, NotFound("fake")) {
		t.Errorf("nowhere: %v", err)
	}
}
