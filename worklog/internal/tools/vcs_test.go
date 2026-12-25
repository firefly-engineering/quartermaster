package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// commit is one commit the engine asked of the vault's jj.
type commit struct {
	Msg   string
	Files []string // repo-relative, sorted
}

// commitLog is where a recorded vault keeps its commits, one JSON object a line.
func commitLog(repo string) string { return filepath.Join(repo, ".jj", "commits") }

// recordingJJ stands in for the jj of the vault at repo: it records each commit the engine makes,
// and hands every other call to next, the real jj where a test is about a project's checkout.
func recordingJJ(t *testing.T, repo string, next hosttools.Exec) hosttools.Exec {
	var mu sync.Mutex
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) < 5 || args[0] != "-R" || args[1] != repo || args[2] != "commit" || args[3] != "-m" {
			if next == nil {
				t.Errorf("jj %v: only the vault's commits are recorded", args)
				return nil, errors.New("unexpected")
			}
			return next(ctx, dir, args...)
		}
		c := commit{Msg: args[4] + "\n"}
		for _, set := range args[5:] { // root:"<path>", as the engine names each file
			c.Files = append(c.Files, strings.TrimSuffix(strings.TrimPrefix(set, `root:"`), `"`))
		}
		slices.Sort(c.Files)
		b, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(commitLog(repo), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		_, err = f.Write(append(b, '\n'))
		return nil, err
	}
}

// commits are the commits made to d's vault, the first first.
func (d Deps) commits(t *testing.T) []commit {
	t.Helper()
	b, err := os.ReadFile(commitLog(d.Config.Vault.Repo))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []commit
	for line := range strings.Lines(string(b)) {
		var c commit
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// head is the description of the latest commit to d's vault; "" for none.
func (d Deps) head(t *testing.T) string {
	t.Helper()
	if c := d.commits(t); len(c) > 0 {
		return c[len(c)-1].Msg
	}
	return ""
}

// log is the first line of each commit to d's vault, the first first.
func (d Deps) log(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, c := range d.commits(t) {
		first, _, _ := strings.Cut(c.Msg, "\n")
		b.WriteString(first + "\n")
	}
	return b.String()
}

// realVCS gives d the real jj and git for its projects' checkouts, its vault still recorded, and
// returns their paths.
func realVCS(t *testing.T, d *Deps) (jj, git string) {
	t.Helper()
	var err error
	if jj, err = exec.LookPath("jj"); err != nil {
		t.Fatal("jj not found: run the tests in the dev shell")
	}
	if git, err = exec.LookPath("git"); err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}
	env := exectest.VCSEnv(t)
	d.Host.Env = env
	d.Host.JJ = recordingJJ(t, d.Config.Vault.Repo, hosttools.Program(jj, env))
	d.Host.Git = hosttools.Program(git, env)
	return jj, git
}

// jj runs the real jj in the vault's directory, on the repos its arguments name (realVCS).
func (d Deps) jj(t *testing.T, args ...string) string {
	t.Helper()
	return d.vcs(t, "jj", args...)
}

func (d Deps) git(t *testing.T, args ...string) string {
	t.Helper()
	return d.vcs(t, "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
}

func (d Deps) vcs(t *testing.T, program string, args ...string) string {
	t.Helper()
	cmd := exec.Command(program, args...)
	cmd.Env, cmd.Dir = d.Host.Env, d.Config.Vault.Repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", program, args, err, out)
	}
	return string(out)
}

// ghExec stands a fake gh runner in where main has gh.
func ghExec(run func(context.Context, ...string) ([]byte, error)) hosttools.Exec {
	return func(ctx context.Context, _ string, args ...string) ([]byte, error) { return run(ctx, args...) }
}
