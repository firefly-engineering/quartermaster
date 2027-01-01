package exectest_test

import (
	"bufio"
	"encoding/json"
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
		repo := t.TempDir()
		runGit(t, gitBin, env, repo, "init", "-q")
		runGit(t, gitBin, env, repo, "commit", "-q", "--allow-empty", "-m", "init")
		out := runGit(t, gitBin, env, repo, "config", "--list", "--show-origin")
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			if strings.Contains(line, "/etc/gitconfig") {
				t.Errorf("git read system config: %s", line)
			}
		}
		if branch := strings.TrimSpace(runGit(t, gitBin, env, repo, "branch", "--show-current")); branch != "main" {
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

// TestVCSEnvNoAutoMaintenance verifies that committing and pushing to a bare repository under
// VCSEnv starts no git maintenance or git gc child on either the client or the receiving
// repository.
func TestVCSEnvNoAutoMaintenance(t *testing.T) {
	t.Parallel()
	tracePath := filepath.Join(t.TempDir(), "trace2.jsonl")
	env := slices.Concat(exectest.VCSEnv(t), []string{"GIT_TRACE2_EVENT=" + tracePath})
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}

	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	runGit(t, gitBin, env, root, "init", "--bare", "-q", origin)
	runGit(t, gitBin, env, root, "init", "-q", work)
	runGit(t, gitBin, env, work, "commit", "-q", "--allow-empty", "-m", "init")
	runGit(t, gitBin, env, work, "remote", "add", "origin", origin)
	runGit(t, gitBin, env, work, "push", "-q", "origin", "main")

	f, err := os.Open(tracePath)
	if err != nil {
		t.Fatalf("open trace2 log: %v", err)
	}
	defer func() { _ = f.Close() }()

	type traceEvent struct {
		Event string   `json:"event"`
		Name  string   `json:"name"`
		Argv  []string `json:"argv"`
	}
	seenCmds := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev traceEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("parse trace2 event %q: %v", sc.Text(), err)
		}
		switch ev.Event {
		case "cmd_name":
			seenCmds[ev.Name] = true
			if ev.Name == "maintenance" || ev.Name == "gc" {
				t.Errorf("unexpected git %s command in trace: %s", ev.Name, sc.Text())
			}
		case "child_start":
			if isMaintenanceOrGC(ev.Argv) {
				t.Errorf("unexpected child_start in trace: %v", ev.Argv)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read trace2 log: %v", err)
	}
	for _, want := range []string{"commit", "push", "receive-pack"} {
		if !seenCmds[want] {
			t.Errorf("trace2 log missing expected %q command (saw %v)", want, seenCmds)
		}
	}
}

func runGit(t *testing.T, gitBin string, env []string, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), gitBin, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func isMaintenanceOrGC(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	bin := filepath.Base(argv[0])
	if bin == "git-maintenance" || bin == "git-gc" {
		return true
	}
	return bin == "git" && len(argv) >= 2 && (argv[1] == "maintenance" || argv[1] == "gc")
}

// TestToolPath: Path holds every tool a fixture names, so a command given it alone as its environment runs them
// wherever the host keeps them.
func TestToolPath(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`for p; do command -v "$p" >/dev/null || echo "$p"; done`, "sh")
	cmd.Args = append(cmd.Args, exectest.Tools...)
	cmd.Env = []string{"PATH=" + exectest.Path()}
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("%v, not on %s:\n%s", err, exectest.Path(), out)
	}
}

// TestWriteScriptFindsTools runs a fake that needs cat, rm and sed with environments that do not name
// them: a fake is started with a scrubbed one, and a shell's default PATH may hold nothing.
func TestWriteScriptFindsTools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "fake")
	if err := exectest.WriteScript(p, `echo one | sed s/one/two/ > "$1"; cat "$1"; rm "$1"; echo "${PATH%%:*}"`+"\n"); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][]string{
		"no environment": {},
		"the usual PATH": {"PATH=/none:/usr/bin:/bin"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), p, filepath.Join(t.TempDir(), "f"))
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			first, rest, _ := strings.Cut(string(out), "\n")
			if err != nil || first != "two" {
				t.Errorf("%v, %s", err, out)
			}
			if len(env) > 0 && rest != "/none\n" {
				t.Errorf("its PATH starts with %q, want what it was given", rest)
			}
		})
	}
}
