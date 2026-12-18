package refresh

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// script is a fake git or jj: the reply to each call, keyed by its args after the `-C <dir>` or
// `-R <dir>` that opens them, joined with spaces. A call with no entry fails the test.
type script struct {
	t       *testing.T
	replies map[string]any // string: stdout; error: failure
	calls   []string
}

func (s *script) run(_ context.Context, args ...string) ([]byte, error) {
	if args[1] != "/co/o/r" {
		s.t.Errorf("run in %q, want the project's checkout", args[1])
	}
	key := strings.Join(args[2:], " ")
	s.calls = append(s.calls, key)
	switch v := s.replies[key].(type) {
	case string:
		return []byte(v), nil
	case error:
		return nil, v
	}
	s.t.Errorf("unexpected call %q", key)
	return nil, errors.New("unexpected")
}

func silent() error { return &ExitError{Name: "git"} } // exit 1, no message: `git config` of an unset key

const (
	jjProbe   = `--ignore-working-copy log --no-graph -T commit_id ++ "\n" -r bookmarks(exact:"beadwork")`
	jjCfg     = `config get git.private-commits`
	jjCovered = `--ignore-working-copy log --no-graph -T commit_id ++ "\n" -r (::bookmarks(exact:"beadwork") ~ root()) ~ (author(exact:"beadwork"))`
)

func TestPrivateWarnings(t *testing.T) {
	t.Parallel()
	okGit := func(over map[string]any) map[string]any {
		m := map[string]any{
			"config beadwork.remote":            "private\n",
			"remote":                            "origin\nprivate\n",
			"ls-remote --heads origin beadwork": "",
		}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	okJJ := func(over map[string]any) map[string]any {
		m := map[string]any{jjProbe: "abc\n", jjCfg: `author(exact:"beadwork")` + "\n", jjCovered: ""}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	notJJ := &ExitError{Name: "jj"}
	tests := []struct {
		name string
		git  map[string]any
		jj   map[string]any
		want []string // substrings, one per warning, in order
	}{
		{"all well", okGit(nil), okJJ(nil), nil},
		{"beadwork.remote unset", okGit(map[string]any{"config beadwork.remote": silent()}), okJJ(nil),
			[]string{`o/r: git config beadwork.remote is not set: set it to "private"`}},
		{"beadwork.remote names origin", okGit(map[string]any{"config beadwork.remote": "origin\n"}), okJJ(nil),
			[]string{`o/r: git config beadwork.remote is "origin", not the private remote "private"`}},
		{"beadwork.remote unreadable", okGit(map[string]any{"config beadwork.remote": errors.New("git not found on PATH")}), okJJ(nil),
			[]string{"could not read git config beadwork.remote: git not found"}},
		{"origin carries the branch", okGit(map[string]any{"ls-remote --heads origin beadwork": "deadbeef\trefs/heads/beadwork\n"}), okJJ(nil),
			[]string{`o/r: remote "origin" carries a beadwork branch, but only "private" is the private remote`}},
		{"remote unreachable", okGit(map[string]any{"ls-remote --heads origin beadwork": errors.New("offline")}), okJJ(nil),
			[]string{`could not check remote "origin" for a beadwork branch: offline`}},
		{"remotes unlistable", map[string]any{"config beadwork.remote": "private\n", "remote": errors.New("boom")}, okJJ(nil),
			[]string{"could not list the remotes"}},
		{"jj setting unset", okGit(nil), okJJ(map[string]any{jjCfg: errors.New("config value not found")}),
			[]string{"jj git.private-commits is not set: jj git push --all would push the beadwork branch; set it to 'author(exact:\"beadwork\")'"}},
		{"jj setting leaves commits", okGit(nil), okJJ(map[string]any{jjCovered: "aaa\nbbb\n"}),
			[]string{"leaves 2 commit(s) of the beadwork branch pushable by jj git push --all: add `| author(exact:\"beadwork\")` to it"}},
		{"jj default none()", okGit(nil), okJJ(map[string]any{
			jjCfg: "none()\n",
			`--ignore-working-copy log --no-graph -T commit_id ++ "\n" -r (::bookmarks(exact:"beadwork") ~ root()) ~ (none())`: "aaa\n"}),
			[]string{"git.private-commits (none()) leaves 1 commit(s)"}},
		{"no beadwork bookmark", okGit(nil), map[string]any{jjProbe: ""}, nil},
		{"not a jj repo", okGit(nil), map[string]any{jjProbe: notJJ}, nil},
		{"everything wrong", okGit(map[string]any{"config beadwork.remote": "origin\n", "ls-remote --heads origin beadwork": "x\n"}),
			okJJ(map[string]any{jjCovered: "aaa\n"}),
			[]string{"beadwork.remote", "carries a beadwork branch", "pushable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			git, jj := &script{t: t, replies: tt.git}, &script{t: t, replies: tt.jj}
			r := Reconciler{Git: git.run, JJ: jj.run, Projects: config.Projects{
				Root:  "/co",
				Repos: map[string]config.Project{"o/r": {Private: &private.Config{Remote: "private"}}, "o/plain": {}},
			}}
			got := r.PrivateWarnings(t.Context())
			if len(got) != len(tt.want) {
				t.Fatalf("warnings %q, want %d matching %q", got, len(tt.want), tt.want)
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("warning %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

func TestPrivateWarningsNoPrivateProject(t *testing.T) {
	t.Parallel()
	r := Reconciler{Projects: config.Projects{Root: "/co", Repos: map[string]config.Project{"o/r": {}}}}
	if got := r.PrivateWarnings(t.Context()); got != nil {
		t.Errorf("warnings %q, with no Git or JJ and no private project", got)
	}
}

func TestPrivateWarningsNoToolsOrPath(t *testing.T) {
	t.Parallel()
	p := &private.Config{Remote: "private"}
	got := Reconciler{Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Private: p}}}}.PrivateWarnings(t.Context())
	if len(got) != 1 || !strings.Contains(got[0], "no checkout path") {
		t.Errorf("warnings %q", got)
	}
	got = Reconciler{Projects: config.Projects{Root: "/co", Repos: map[string]config.Project{"o/r": {Private: p}}}}.PrivateWarnings(t.Context())
	if len(got) != 1 || !strings.Contains(got[0], "git is not available") {
		t.Errorf("warnings %q", got)
	}
}

// tool runs path in dir with env, failing the test on error.
func tool(t *testing.T, env []string, dir, path string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), path, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", path, args, err, out)
	}
	return string(out)
}

// TestPrivateWarningsRealTools runs the jj check against real git and jj, in a temp colocated repo
// whose orphan beadwork branch is authored as beadwork writes it. Its jj config is isolated: the
// child's JJ_CONFIG is an empty file, so neither the user's config nor their repos are read.
func TestPrivateWarningsRealTools(t *testing.T) {
	t.Parallel()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	jjPath, err := exec.LookPath("jj")
	if err != nil {
		t.Skip("jj not found")
	}
	tmp := t.TempDir()
	empty := filepath.Join(tmp, "jj-config.toml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "JJ_CONFIG=" + empty, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	repo := filepath.Join(tmp, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	g := func(args ...string) string { return tool(t, env, repo, gitPath, args...) }
	g("init", "-q", "-b", "main")
	g("-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "-q", "--allow-empty", "-m", "main")
	g("checkout", "-q", "--orphan", "beadwork")
	g("-c", "user.name=beadwork", "-c", "user.email=beadwork@localhost", "commit", "-q", "--allow-empty", "-m", "bw")
	g("checkout", "-q", "main")
	g("config", "beadwork.remote", "private")
	g("remote", "add", "private", repo) // never pushed to: only a name for the guard
	tool(t, env, repo, jjPath, "git", "init", "--colocate")

	run := func(name, path string) Runner {
		return func(ctx context.Context, args ...string) ([]byte, error) {
			out, err := command.Run(ctx, path, "", env, args)
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, &ExitError{Name: name, ExitError: *exit}
			}
			return out, err
		}
	}
	r := Reconciler{Git: run("git", gitPath), JJ: run("jj", jjPath), Projects: config.Projects{
		Repos: map[string]config.Project{"o/r": {Path: repo, Private: &private.Config{Remote: "private"}}},
	}}

	got := r.PrivateWarnings(t.Context())
	if len(got) != 1 || !strings.Contains(got[0], "pushable") {
		t.Fatalf("with git.private-commits unset: warnings %q, want one about pushable commits", got)
	}
	// Before the setting, jj git push --all would push the branch: it is what the warning is for.
	push := func() string {
		cmd := exec.CommandContext(t.Context(), jjPath, "git", "push", "--all", "--dry-run")
		cmd.Dir, cmd.Env = repo, env
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	if out := push(); !strings.Contains(out, "bookmark: beadwork") {
		t.Errorf("before the setting, jj git push --all --dry-run does not push beadwork:\n%s", out)
	}
	tool(t, env, repo, jjPath, "config", "set", "--repo", "git.private-commits", `author(exact:"beadwork")`)
	if got := r.PrivateWarnings(t.Context()); len(got) != 0 {
		t.Fatalf("with git.private-commits covering beadwork: warnings %q, want none", got)
	}
	// With the setting, jj git push --all --dry-run refuses the branch.
	if out := push(); !strings.Contains(out, "Won't push bookmark beadwork") || strings.Contains(out, "bookmark: beadwork") {
		t.Errorf("with the setting, jj git push --all --dry-run does not refuse beadwork:\n%s", out)
	}
}

func TestPrivateWarningsOff(t *testing.T) {
	t.Parallel()
	r := Reconciler{Projects: config.Projects{PrivateOff: map[string]string{"o/r": `private remote "x" does not exist in /co/o/r, so its private tracker is off`}}}
	got := r.PrivateWarnings(t.Context())
	if len(got) != 1 || got[0] != `o/r: private remote "x" does not exist in /co/o/r, so its private tracker is off` {
		t.Errorf("warnings = %q", got)
	}
}
