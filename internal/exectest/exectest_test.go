package exectest_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// TestWriteThenRunUnderForks writes and runs fakes while other goroutines fork continuously,
// the situation that made a fresh fake fail to exec with "text file busy" on Linux.
func TestWriteThenRunUnderForks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stop := make(chan struct{})
	var forkers sync.WaitGroup
	for range 4 {
		forkers.Add(1)
		go func() {
			defer forkers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	defer func() { close(stop); forkers.Wait() }()
	for i := range 200 {
		p := filepath.Join(dir, "fake"+string(rune('a'+i%26))+string(rune('a'+i/26)))
		if err := exectest.WriteScript(p, "exit 0\n"); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command(p).Run(); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "fakeaa")); err != nil || fi.Mode().Perm()&0o700 != 0o700 { // the umask may strip the rest
		t.Fatalf("mode = %v, %v", fi, err)
	}
}

// TestVCSEnv builds a scrubbed environment that sets GIT_CONFIG_NOSYSTEM=1 and isolates git and
// jj config in a temp home so real git and jj children work without touching host config.
func TestVCSEnv(t *testing.T) {
	t.Parallel()
	env := exectest.VCSEnv(t)
	if !slices.Contains(env, "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatalf("env %v lacks GIT_CONFIG_NOSYSTEM=1", env)
	}
	vars := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		vars[k] = v
	}
	for _, key := range []string{"HOME", "JJ_CONFIG", "GIT_CONFIG_GLOBAL"} {
		p := vars[key]
		if p == "" {
			t.Fatalf("env %v lacks %s", env, key)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s=%q does not exist: %v", key, p, err)
		}
	}
	if gitBin, err := exec.LookPath("git"); err == nil {
		run := func(dir string, args ...string) string {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), gitBin, args...)
			cmd.Dir, cmd.Env = dir, env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
			return string(out)
		}
		repo := t.TempDir()
		run(repo, "init", "-q")
		run(repo, "commit", "-q", "--allow-empty", "-m", "init")
		out := run(repo, "config", "--list", "--show-origin")
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			if strings.Contains(line, "/etc/gitconfig") {
				t.Errorf("git read system config: %s", line)
			}
		}
		if branch := strings.TrimSpace(run(repo, "branch", "--show-current")); branch != "main" {
			t.Errorf("default branch = %q, want main", branch)
		}
	}
	if jjBin, err := exec.LookPath("jj"); err == nil {
		repo := t.TempDir()
		for _, args := range [][]string{{"git", "init", repo}, {"-R", repo, "commit", "-m", "init"}} {
			cmd := exec.CommandContext(t.Context(), jjBin, args...)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("jj %v: %v\n%s", args, err, out)
			}
		}
	}
}
