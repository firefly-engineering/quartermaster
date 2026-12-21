package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// fakeNix writes a nix that logs each call to the returned file and answers a devshell whose
// closure is two paths and whose PATH is the second's bin.
func fakeNix(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "nix"), filepath.Join(dir, "calls")
	if err := exectest.WriteScript(bin, `echo "$*" >> `+log+`
case "$1" in
build) case "$*" in *--print-out-paths*) echo /nix/store/aaa-shell-env ;; esac ;;
path-info) printf '/nix/store/aaa-shell-env\n/nix/store/bbb-go\n' ;;
print-dev-env) echo '{"variables":{"PATH":{"type":"exported","value":"/nix/store/bbb-go/bin"}}}' ;;
esac
`); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func calls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// The policy grants the run's checkout, the closure, the harness's executable and the jj
// config, and routes the model API and GitHub through the account's minters.
func TestPolicyGolden(t *testing.T) {
	t.Parallel()
	r := Run{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Account: config.Account{
		ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"},
	}}
	c := closureOf{Out: "/nix/store/aaa-shell-env", Paths: []string{"/nix/store/aaa-shell-env", "/nix/store/bbb-go"}, PATH: "/nix/store/bbb-go/bin"}
	got, err := policy(Profile(r.Repo), r, c, "/opt/homebrew/bin/claude", "/state/runs/o/r/issue-1/jj.toml")
	if err != nil {
		t.Fatal(err)
	}
	want := `version: 1
minters:
  github:
    command: [/bin/mint, gh]
  model:
    command: [/bin/mint, model]
workspaces:
  qm-o-r:
    roots:
      - path: /ws/o/r/issue-1
        mode: readwrite
    areas:
      home:
        lifetime: persistent
        concurrency: shared
profiles:
  qm-o-r:
    workspaces: [qm-o-r]
    toolchain:
      - path: /nix/store/aaa-shell-env
      - path: /nix/store/bbb-go
      - path: /opt/homebrew/bin/claude
      - path: /state/runs/o/r/issue-1/jj.toml
    env:
      set:
        GIT_CONFIG_NOSYSTEM: "1"
        HOME: !area qm-o-r/home
        JJ_CONFIG: /state/runs/o/r/issue-1/jj.toml
        PATH: /nix/store/bbb-go/bin:/usr/bin:/bin:/usr/sbin:/sbin
    credentials:
      - host: api.anthropic.com
        path_prefix: /
        minter: model
        delivery:
          env: CLAUDE_CODE_OAUTH_TOKEN
      - host: api.github.com
        path_prefix: /
        minter: github
        delivery:
          env: GH_TOKEN
`
	if string(got) != want {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want)
	}
}

// A reviewer's policy (publish.review) grants the run's checkout read-only and its own directory
// read-write, under its own profile, and routes the model API alone: no GitHub token, so no
// GitHub write, reaches it.
func TestPolicyReviewer(t *testing.T) {
	t.Parallel()
	review := ReviewDir("/state", "o/r", "issue-1")
	r := Run{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Review: review, Shared: true, Account: config.Account{
		ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"},
	}}
	c := closureOf{Out: "/nix/store/aaa-shell-env", Paths: []string{"/nix/store/aaa-shell-env"}}
	got, err := policy(ReviewProfile(r.Repo), r, c, "/opt/homebrew/bin/claude", "/state/runs/o/r/issue-1/review/jj.toml")
	if err != nil {
		t.Fatal(err)
	}
	want := `version: 1
minters:
  model:
    command: [/bin/mint, model]
workspaces:
  qm-o-r-review:
    roots:
      - path: /ws/o/r/issue-1
        mode: read
      - path: /state/runs/o/r/issue-1/review/work
        mode: readwrite
    areas:
      home:
        lifetime: persistent
        concurrency: shared
profiles:
  qm-o-r-review:
    workspaces: [qm-o-r-review]
    toolchain:
      - path: /nix/store/aaa-shell-env
      - path: /opt/homebrew/bin/claude
      - path: /state/runs/o/r/issue-1/review/jj.toml
    env:
      set:
        GIT_CONFIG_NOSYSTEM: "1"
        HOME: !area qm-o-r-review/home
        JJ_CONFIG: /state/runs/o/r/issue-1/review/jj.toml
        PATH: /usr/bin:/bin:/usr/sbin:/sbin
    credentials:
      - host: api.anthropic.com
        path_prefix: /
        minter: model
        delivery:
          env: CLAUDE_CODE_OAUTH_TOKEN
`
	if string(got) != want {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want)
	}
}

// A clone's policy grants its checkout alone; a workspace's grants the main checkout's store too,
// .jj/repo and a colocated .git, never its working copy (ADR 0025).
func TestPolicyRoots(t *testing.T) {
	t.Parallel()
	colocated, jjOnly := t.TempDir(), t.TempDir()
	for _, d := range []string{filepath.Join(colocated, ".jj", "repo"), filepath.Join(colocated, ".git"), filepath.Join(jjOnly, ".jj", "repo")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rw := func(paths ...string) string {
		var b strings.Builder
		for _, p := range paths {
			b.WriteString("      - path: " + p + "\n        mode: readwrite\n")
		}
		return b.String()
	}
	for _, c := range []struct {
		name string
		r    Run
		want string
	}{
		{"clone", Run{Project: colocated, Checkout: "/ws/o/r/issue-1"}, rw("/ws/o/r/issue-1")},
		{"workspace, colocated", Run{Project: colocated, Checkout: "/ws/o/r/issue-1", Shared: true},
			rw("/ws/o/r/issue-1", filepath.Join(colocated, ".jj", "repo"), filepath.Join(colocated, ".git"))},
		{"workspace, jj only", Run{Project: jjOnly, Checkout: "/ws/o/r/issue-1", Shared: true},
			rw("/ws/o/r/issue-1", filepath.Join(jjOnly, ".jj", "repo"))},
	} {
		c.r.Repo = "o/r"
		got, err := policy(Profile(c.r.Repo), c.r, closureOf{}, "/bin/claude", "/jj.toml")
		if err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(string(got), "    roots:\n")
		roots, _, _ := strings.Cut(after, "    areas:\n")
		if roots != c.want {
			t.Errorf("%s: roots\n%s\nwant\n%s", c.name, roots, c.want)
		}
	}
}

// The closure is computed once per flake.lock: a second run with the same lock reads the cache
// and only roots it again, and another lock computes its own.
func TestClosureCached(t *testing.T) {
	t.Parallel()
	nix, log := fakeNix(t)
	p := Playpen{Nix: nix, Dir: t.TempDir(), System: "aarch64-darwin"}
	r := Run{Repo: "o/r", Project: t.TempDir()}
	for i, lock := range []string{"a", "a", "b"} {
		c, err := p.closure(context.Background(), r, "abc", []byte(lock), filepath.Join(t.TempDir(), "gcroot"))
		if err != nil {
			t.Fatal(err)
		}
		if c.Out != "/nix/store/aaa-shell-env" || len(c.Paths) != 2 || c.PATH != "/nix/store/bbb-go/bin" {
			t.Errorf("run %d: closure %+v", i, c)
		}
	}
	var listed int
	for _, c := range calls(t, log) {
		if strings.HasPrefix(c, "path-info") {
			listed++
		}
	}
	if listed != 2 {
		t.Errorf("nix path-info ran %d times for two locks:\n%s", listed, strings.Join(calls(t, log), "\n"))
	}
	if c := calls(t, log)[0]; !strings.Contains(c, "git+file://"+r.Project+"?rev=abc#devShells.aarch64-darwin.default.inputDerivation") {
		t.Errorf("first call %q does not build the trunk's devshell", c)
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Seeding keeps what claude wrote in .claude.json, consents to bypassed permissions only when
// the arguments ask for them, and copies the developer's CLAUDE.md and skills through their
// symlinks.
func TestSeed(t *testing.T) {
	t.Parallel()
	home, store := t.TempDir(), t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(store, "CLAUDE.md"), "be terse")
	write(filepath.Join(store, "skill", "SKILL.md"), "a skill")
	if err := os.MkdirAll(filepath.Join(home, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{".claude/CLAUDE.md": "CLAUDE.md", ".claude/skills/terse": "skill"} {
		if err := os.Symlink(filepath.Join(store, to), filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	write(filepath.Join(dir, ".claude.json"), `{"userID": "u1", "hasCompletedOnboarding": false}`)
	p := Playpen{Home: home}
	if err := p.seed(dir, []string{"--model", "opus"}); err != nil {
		t.Fatal(err)
	}
	if st := readJSON(t, filepath.Join(dir, ".claude.json")); st["userID"] != "u1" || st["hasCompletedOnboarding"] != true {
		t.Errorf(".claude.json %v", st)
	}
	if s := readJSON(t, filepath.Join(dir, "settings.json")); len(s) != 0 {
		t.Errorf("settings.json %v without the bypass flag", s)
	}
	for path, want := range map[string]string{"rules/developer.md": "be terse", "skills/terse/SKILL.md": "a skill"} {
		fi, err := os.Lstat(filepath.Join(dir, path))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%s: %v, %v: want a file", path, fi, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, path)); string(b) != want {
			t.Errorf("%s = %q", path, b)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dir, "skills", "terse")); err != nil || !fi.IsDir() {
		t.Errorf("skills/terse: %v, %v: want a directory, not a link", fi, err)
	}
	for _, args := range [][]string{{"--dangerously-skip-permissions"}, {"--permission-mode", "bypassPermissions"}} {
		if err := p.seed(dir, args); err != nil { // a second seed rewrites the copies
			t.Fatal(err)
		}
		if s := readJSON(t, filepath.Join(dir, "settings.json")); s["skipDangerousModePermissionPrompt"] != true {
			t.Errorf("settings.json %v with %v", s, args)
		}
	}
}

func TestRefusal(t *testing.T) {
	t.Parallel()
	line := "playpen: refusal.cwd.ungranted: cwd /x is outside every granted root — run 01J9"
	if got := Refusal([]byte("$ playpen run …\n" + line + "\n$ ")); got != line {
		t.Errorf("Refusal = %q", got)
	}
	if got := Refusal([]byte("claude exited\n")); got != "" {
		t.Errorf("Refusal = %q, want none", got)
	}
}
