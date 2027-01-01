package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// fakeNix writes a nix that logs each call to the returned file and answers a devshell whose
// closure is two paths and whose PATH is the second's bin, then extra.
func fakeNix(t *testing.T, extra ...string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "nix"), filepath.Join(dir, "calls")
	path := strings.Join(append([]string{"/nix/store/bbb-go/bin"}, extra...), ":")
	if err := exectest.WriteScript(bin, `echo "$*" >> `+log+`
case "$1" in
build) case "$*" in *--print-out-paths*) echo /nix/store/aaa-shell-env ;; esac ;;
path-info) last=; for a in "$@"; do last=$a; done
	if [ "$last" = /nix/store/aaa-shell-env ]; then printf '/nix/store/aaa-shell-env\n/nix/store/bbb-go\n'; else echo "$last"; fi ;;
print-dev-env) echo '{"variables":{"PATH":{"type":"exported","value":"`+path+`"}}}' ;;
esac
`); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// vcsBin makes dir, with a stub of each of tools in it.
func vcsBin(t *testing.T, dir string, tools ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if err := exectest.WriteScript(filepath.Join(dir, tool), "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// tools are a host with no program but the system's, which its PATH alone names.
func tools() hosttools.Tools { return hosttools.Tools{Env: []string{"PATH=" + exectest.Path()}} }

// local is this machine, with no program of the host's own.
func local() machine.Machine { return machine.Local(tools()) }

func rootsOf(t *testing.T, r Run) []root {
	t.Helper()
	roots, err := r.roots(t.Context(), local())
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

// policyOf is policy with r's roots on this machine.
func policyOf(t *testing.T, name string, r Run, c closureOf, exe, wrapDir, jjConfig, gitConfig string) ([]byte, error) {
	t.Helper()
	return policy(name, r, rootsOf(t, r), c, hostPath, exe, wrapDir, jjConfig, gitConfig)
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
	got, err := policyOf(t, Profile(r.Repo), r, c, "/opt/homebrew/bin/claude", "", "/state/runs/o/r/issue-1/jj.toml", "")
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
        GH_PAGER: cat
        GH_PROMPT_DISABLED: "1"
        GIT_CONFIG_NOSYSTEM: "1"
        GIT_PAGER: cat
        HOME: !area qm-o-r/home
        JJ_CONFIG: /state/runs/o/r/issue-1/jj.toml
        JJ_PAGER: cat
        PAGER: cat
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
// A further directory of a worker's run, as a rework's first checkout, is read-only.
func TestPolicyReadOnlyRoots(t *testing.T) {
	t.Parallel()
	r := Run{Checkout: "/ws/o/r/issue-1+rework", ReadOnly: []string{"/ws/o/r/issue-1"}}
	want := []root{{Path: r.Checkout, Mode: "readwrite"}, {Path: "/ws/o/r/issue-1", Mode: "read"}}
	if got := rootsOf(t, r); !reflect.DeepEqual(got, want) {
		t.Errorf("roots %+v", got)
	}
}

func TestPolicyReviewer(t *testing.T) {
	t.Parallel()
	review := ReviewDir("/state", "o/r", "issue-1")
	r := Run{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Review: review, Shared: true, Account: config.Account{
		ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"},
	}}
	got, err := policyOf(t, ReviewProfile(r.Repo), r, closureOf{}, "/opt/homebrew/bin/claude", "", "", "")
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
      - path: /opt/homebrew/bin/claude
    env:
      set:
        GH_PAGER: cat
        GH_PROMPT_DISABLED: "1"
        GIT_CONFIG_NOSYSTEM: "1"
        GIT_PAGER: cat
        HOME: !area qm-o-r-review/home
        JJ_PAGER: cat
        PAGER: cat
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
	// A store's root, with write taken back from each of excluded, relative to it.
	store := func(path string, excluded ...string) string {
		out := rw(path) + "        exclude:\n"
		for _, x := range excluded {
			out += "          - path: " + filepath.Join(path, x) + "\n            classes: [write]\n"
		}
		return out
	}
	for _, f := range []string{filepath.Join(colocated, ".git", "worktrees", "issue-1"), filepath.Join(colocated, ".git", "modules", "lib", "a"), filepath.Join(jjOnly, ".jj", "repo", "store", "git")} {
		if err := os.MkdirAll(f, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(colocated, ".git", "modules", "lib", "a", "HEAD"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	jjStore := []string{"config.toml", "store/git_target"}
	gitDir := []string{"config", "hooks", "config.worktree", "commondir"}
	for _, c := range []struct {
		name string
		r    Run
		want string
	}{
		{"clone", Run{Project: colocated, Checkout: "/ws/o/r/issue-1"}, rw("/ws/o/r/issue-1")},
		{"workspace, colocated", Run{Project: colocated, Checkout: "/ws/o/r/issue-1", Shared: true},
			rw("/ws/o/r/issue-1") + store(filepath.Join(colocated, ".jj", "repo"), jjStore...) +
				store(filepath.Join(colocated, ".git"), append(slices.Clone(gitDir),
					"worktrees/issue-1/config.worktree", "worktrees/issue-1/commondir",
					"modules/lib/a/config", "modules/lib/a/hooks", "modules/lib/a/config.worktree", "modules/lib/a/commondir")...)},
		{"workspace, jj only", Run{Project: jjOnly, Checkout: "/ws/o/r/issue-1", Shared: true},
			rw("/ws/o/r/issue-1") + store(filepath.Join(jjOnly, ".jj", "repo"), append(slices.Clone(jjStore),
				"store/git/config", "store/git/hooks", "store/git/config.worktree", "store/git/commondir")...)},
	} {
		c.r.Repo = "o/r"
		got, err := policyOf(t, Profile(c.r.Repo), c.r, closureOf{}, "/bin/claude", "", "/jj.toml", "")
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
	p := Playpen{Host: tools(), Nix: nix, Dir: t.TempDir(), System: "aarch64-darwin"}
	r := Run{Repo: "o/r", Project: t.TempDir()}
	for i, lock := range []string{"a", "a", "b"} {
		c, err := p.closure(context.Background(), r, "abc", shell{lock: []byte(lock)}, filepath.Join(t.TempDir(), "gcroot"))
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
	p := Playpen{Host: tools(), Home: home, Dir: t.TempDir()}
	if err := p.seed(t.Context(), dir, []string{"--model", "opus"}); err != nil {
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
		if err := p.seed(t.Context(), dir, args); err != nil { // a second seed rewrites the copies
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
	// The command line typed into the pane is not one: Refusal's own form tells them apart.
	for _, typed := range []string{
		"/nix/bin/playpen run --policy /s/policy.yaml --agent claude -- /nix/bin/claude",
		"$ '/a dir/playpen' run --policy /s/policy.yaml -- claude",
	} {
		if got := Refusal([]byte(typed + "\n")); got != "" {
			t.Errorf("Refusal(%q) = %q, want none", typed, got)
		}
	}
}

// prepareFixture builds a Playpen with real jj and git, fake nix, playpen and claude, and an
// isolated JJ_CONFIG carrying name and email.
func prepareFixture(t *testing.T, name, email string) (Playpen, []string) {
	t.Helper()
	jjBin, err := exec.LookPath("jj")
	if err != nil {
		t.Fatal("jj not found: run the tests in the dev shell")
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("git not found: run the tests in the dev shell")
	}
	nixBin, _ := fakeNix(t, vcsBin(t, t.TempDir(), "jj", "git"))
	bin := t.TempDir()
	playpenBin, claudeBin := filepath.Join(bin, "playpen"), filepath.Join(bin, "claude")
	for _, script := range []string{playpenBin, claudeBin} {
		if err := exectest.WriteScript(script, "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	jjCfg, gitCfg := filepath.Join(home, "jj.toml"), filepath.Join(home, "gitconfig")
	var jjBuf bytes.Buffer
	if err := toml.NewEncoder(&jjBuf).Encode(map[string]any{
		"user": map[string]string{"name": name, "email": email},
		"git":  map[string]string{"executable-path": gitBin},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jjCfg, jjBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitCfg, []byte(exectest.GitConfig()+"[user]\n\tname = Other\n\temail = other@example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"JJ_CONFIG=" + jjCfg,
		"GIT_CONFIG_GLOBAL=" + gitCfg,
		"GIT_CONFIG_NOSYSTEM=1",
		"PATH=" + bin + ":" + exectest.Path(),
	}
	p := Playpen{
		Exe: playpenBin, Nix: nixBin,
		Host: hosttools.Tools{JJ: hosttools.Program(jjBin, env), Git: hosttools.Program(gitBin, env), Env: env},
		Dir:  t.TempDir(), Agents: t.TempDir(), System: "aarch64-darwin",
	}
	return p, env
}

// onPath is the program name on this process's PATH.
func onPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func runTool(t *testing.T, bin, dir string, env []string, args ...string) string {
	t.Helper()
	out, err := command.Run(context.Background(), bin, dir, env, args)
	if err != nil {
		t.Fatalf("%s %v: %v", bin, args, err)
	}
	return string(out)
}

// Preparing a run of a git project (no .jj) reads jj's user identity without opening a jj repo
// and grants a read-only git config carrying that identity and commit.gpgsign = false through
// GIT_CONFIG_GLOBAL beside JJ_CONFIG.
func TestPrepareGitProject(t *testing.T) {
	t.Parallel()
	const wantName = `Élodie "Dev" #1 ; \test`
	const wantEmail = "dev@example.com"
	p, env := prepareFixture(t, wantName, wantEmail)

	// A git repository with a bare origin whose origin/HEAD holds flake.nix and flake.lock.
	bare, proj := filepath.Join(t.TempDir(), "origin.git"), filepath.Join(t.TempDir(), "proj")
	runTool(t, onPath(t, "git"), "", env, "init", "--bare", bare)
	runTool(t, onPath(t, "git"), "", env, "init", proj)
	for file, content := range map[string]string{"flake.nix": "{ outputs = _: {}; }\n", "flake.lock": "{}\n"} {
		if err := os.WriteFile(filepath.Join(proj, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTool(t, onPath(t, "git"), proj, env, "add", "flake.nix", "flake.lock")
	runTool(t, onPath(t, "git"), proj, env, "commit", "-m", "flake")
	runTool(t, onPath(t, "git"), proj, env, "remote", "add", "origin", bare)
	runTool(t, onPath(t, "git"), proj, env, "push", "-u", "origin", "HEAD:main")
	runTool(t, onPath(t, "git"), proj, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

	r := Run{
		Repo: "o/g", Project: proj, Checkout: filepath.Join(t.TempDir(), "issue-5"), Name: "issue-5",
		Program: "claude", Account: config.Account{ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"}},
	}
	if _, err := p.Prepare(context.Background(), r); err != nil {
		t.Fatalf("Prepare on git project: %v", err)
	}

	runDir := RunDir(p.Dir, r.Repo, r.Name)
	gitCfg := filepath.Join(runDir, "gitconfig")
	jjCfg := filepath.Join(runDir, "jj.toml")

	pol, err := os.ReadFile(filepath.Join(runDir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- path: " + jjCfg + "\n",
		"- path: " + gitCfg + "\n",
		"GIT_CONFIG_GLOBAL: " + gitCfg + "\n",
		"GIT_CONFIG_NOSYSTEM: \"1\"\n",
		"JJ_CONFIG: " + jjCfg + "\n",
	} {
		if !strings.Contains(string(pol), want) {
			t.Errorf("policy lacks %q:\n%s", want, pol)
		}
	}

	fi, err := os.Stat(gitCfg)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o444 {
		t.Errorf("gitconfig mode = %o, want 444", fi.Mode().Perm())
	}
	if jjBody, err := os.ReadFile(jjCfg); err != nil || !strings.Contains(string(jjBody), wantEmail) || !strings.Contains(string(jjBody), `behavior = "drop"`) {
		t.Errorf("jj.toml = %s, %v", jjBody, err)
	}

	// Inside the sandbox's isolated env, git reads the generated identity and commits unsigned.
	emptyHome := t.TempDir()
	sandboxEnv := []string{
		"HOME=" + emptyHome,
		"XDG_CONFIG_HOME=" + filepath.Join(emptyHome, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + gitCfg,
	}
	if got := strings.TrimSpace(runTool(t, onPath(t, "git"), "", sandboxEnv, "config", "--get", "user.name")); got != wantName {
		t.Errorf("git user.name = %q, want %q", got, wantName)
	}
	if got := strings.TrimSpace(runTool(t, onPath(t, "git"), "", sandboxEnv, "config", "--get", "user.email")); got != wantEmail {
		t.Errorf("git user.email = %q, want %q", got, wantEmail)
	}
	if got := strings.TrimSpace(runTool(t, onPath(t, "git"), "", sandboxEnv, "config", "--get", "--bool", "commit.gpgsign")); got != "false" {
		t.Errorf("git commit.gpgsign = %q, want false", got)
	}
	clone := t.TempDir()
	runTool(t, onPath(t, "git"), "", sandboxEnv, "init", clone)
	if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTool(t, onPath(t, "git"), clone, sandboxEnv, "add", "a.txt")
	runTool(t, onPath(t, "git"), clone, sandboxEnv, "commit", "-m", "work")
	if got := strings.TrimSpace(runTool(t, onPath(t, "git"), clone, sandboxEnv, "log", "-1", "--format=%an <%ae>")); got != wantName+" <"+wantEmail+">" {
		t.Errorf("commit author = %q, want %q", got, wantName+" <"+wantEmail+">")
	}
}

// Preparing a run of a jj project keeps its policy unchanged (no gitconfig, no GIT_CONFIG_GLOBAL)
// and still reads repo-scoped jj config.
func TestPrepareJJProjectUnchanged(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "User Dev", "user@example.com")

	proj := filepath.Join(t.TempDir(), "proj")
	runTool(t, onPath(t, "jj"), "", env, "git", "init", proj)
	// Override user.name and trunk() in the repo's own jj config to verify repo-scoped reads.
	repoCfg := "[user]\nname = \"Repo Dev\"\n[revset-aliases]\n\"trunk()\" = \"main\"\n"
	if err := os.WriteFile(filepath.Join(proj, ".jj", "repo", "config.toml"), []byte(repoCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"flake.nix": "{ outputs = _: {}; }\n", "flake.lock": "{}\n"} {
		if err := os.WriteFile(filepath.Join(proj, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTool(t, onPath(t, "jj"), proj, env, "-R", proj, "commit", "-m", "flake")
	runTool(t, onPath(t, "jj"), proj, env, "-R", proj, "bookmark", "create", "main", "-r", "@-")

	r := Run{
		Repo: "o/r", Project: proj, Checkout: filepath.Join(t.TempDir(), "issue-1"), Name: "issue-1",
		Program: "claude", Account: config.Account{ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"}},
	}
	if _, err := p.Prepare(context.Background(), r); err != nil {
		t.Fatalf("Prepare on jj project: %v", err)
	}

	runDir := RunDir(p.Dir, r.Repo, r.Name)
	pol, err := os.ReadFile(filepath.Join(runDir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pol), "GIT_CONFIG_GLOBAL") || strings.Contains(string(pol), "gitconfig") {
		t.Errorf("jj project policy changed:\n%s", pol)
	}
	if _, err := os.Stat(filepath.Join(runDir, "gitconfig")); !os.IsNotExist(err) {
		t.Errorf("jj project wrote gitconfig: %v", err)
	}
	jjCfg, err := os.ReadFile(filepath.Join(runDir, "jj.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(jjCfg), `name = "Repo Dev"`) || !strings.Contains(string(jjCfg), `email = "user@example.com"`) {
		t.Errorf("jj.toml did not read repo-scoped identity:\n%s", jjCfg)
	}
}

// fakeShells writes a nix that logs each call and answers any devshell attribute <a>: its output
// /nix/store/<a>-env, its closure that and /nix/store/<a>-bin, and its PATH /nix/store/<a>-bin/bin.
// A reference resolves to itself locked at rev 1, but a path: one, which has no rev.
func fakeShells(t *testing.T, store string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "nix"), filepath.Join(dir, "calls")
	if err := exectest.WriteScript(bin, `echo "$*" >> `+log+`
for a; do last=$a; done
case "$1 $*" in
flake*) case "$last" in
  path:*) echo "{\"url\":\"$last\",\"locked\":{\"type\":\"path\"}}" ;;
  *) echo "{\"url\":\"$last?rev=1\",\"locked\":{\"rev\":\"1\"}}" ;;
  esac ;;
build*--print-out-paths*) f=${last%.inputDerivation}; echo "/nix/store/${f##*.}-env" ;;
path-info*) n=${last##*/}; printf '%s\n/nix/store/%s-bin\n' "$last" "${n%-env}" ;;
print-dev-env*) echo "{\"variables\":{\"PATH\":{\"value\":\"`+store+`/${last##*.}-bin/bin\"}}}" ;;
esac
`); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// The devshells a run gets, first match: the project's key, its own flake, the library's entries
// whose markers are at trunk (in name order), the entries with no markers; else an error naming
// sandbox_devshell.
func TestDevshells(t *testing.T) {
	t.Parallel()
	lib := map[string]config.Devshell{
		"go":    {Flake: "lib#go", Markers: []string{"go.mod"}},
		"tools": {Flake: "lib#tools", Markers: []string{"Cargo.toml", "go.mod"}},
		"rust":  {Flake: "lib#rust", Markers: []string{"Cargo.toml"}},
		"base":  {Flake: "lib#base"},
		"extra": {Flake: "lib#extra"},
	}
	refs := func(shells []shell) []string {
		var out []string
		for _, s := range shells {
			out = append(out, cmp.Or(s.ref, "own:"+string(s.lock)))
		}
		return out
	}
	for _, c := range []struct {
		name  string
		files []string
		r     Run
		want  []string
	}{
		{"key over own flake", []string{"flake.nix", "flake.lock", "go.mod"}, Run{Devshells: []string{"x#b", "x#a"}, Library: lib}, []string{"x#b", "x#a"}},
		{"own flake over detection", []string{"flake.nix", "flake.lock", "go.mod"}, Run{Library: lib}, []string{"own:flake.lock"}},
		{"markers, in name order", []string{"go.mod"}, Run{Library: lib}, []string{"lib#go", "lib#tools"}},
		{"no marker matches", []string{"README"}, Run{Library: lib}, []string{"lib#base", "lib#extra"}},
	} {
		show := func(f string) (string, error) {
			if slices.Contains(c.files, f) {
				return f, nil
			}
			return "", os.ErrNotExist
		}
		got, err := devshells(c.r, "abc", show)
		if err != nil || !slices.Equal(refs(got), c.want) {
			t.Errorf("%s: %q, %v; want %q", c.name, refs(got), err, c.want)
		}
	}
	none := func(string) (string, error) { return "", os.ErrNotExist }
	if _, err := devshells(Run{Library: map[string]config.Devshell{"go": lib["go"]}}, "abc", none); err == nil || !strings.Contains(err.Error(), "sandbox_devshell") {
		t.Errorf("no devshell: %v, want an error naming sandbox_devshell", err)
	}
}

// A reference's closure is built once per locked revision and reused; one that resolves to no
// revision, a path:, is built every time; the union keeps every path and PATH in order.
func TestClosureRef(t *testing.T) {
	t.Parallel()
	nix, log := fakeShells(t, "/nix/store")
	p := Playpen{Host: tools(), Nix: nix, Dir: t.TempDir(), System: "aarch64-darwin"}
	r := Run{Repo: "o/r", Project: t.TempDir()}
	var u closureOf
	for _, ref := range []string{"github:o/t#go", "github:o/t#go", "github:o/t#tools", "path:/s#rs", "path:/s#rs"} {
		c, err := p.closure(context.Background(), r, "abc", shell{ref: ref}, filepath.Join(t.TempDir(), "gcroot"))
		if err != nil {
			t.Fatal(err)
		}
		u = u.union(c)
	}
	if want := []string{"/nix/store/go-env", "/nix/store/go-bin", "/nix/store/tools-env", "/nix/store/tools-bin", "/nix/store/rs-env", "/nix/store/rs-bin"}; !slices.Equal(u.Paths, want) {
		t.Errorf("paths %q, want %q", u.Paths, want)
	}
	if want := "/nix/store/go-bin/bin:/nix/store/go-bin/bin:/nix/store/tools-bin/bin:/nix/store/rs-bin/bin:/nix/store/rs-bin/bin"; u.PATH != want {
		t.Errorf("PATH %q, want %q", u.PATH, want)
	}
	var listed []string
	for _, c := range calls(t, log) {
		if strings.HasPrefix(c, "path-info") {
			listed = append(listed, c)
		}
	}
	if len(listed) != 4 {
		t.Errorf("nix path-info ran %d times, want 4 (go, tools, rs twice):\n%s", len(listed), strings.Join(calls(t, log), "\n"))
	}
	if c := calls(t, log); !strings.HasSuffix(c[1], " --print-out-paths github:o/t?rev=1#devShells.aarch64-darwin.go.inputDerivation") {
		t.Errorf("no build of the locked reference's devshell:\n%s", strings.Join(c, "\n"))
	}
}

// A git project with no flake gets the library's entries whose markers are files at origin's
// HEAD, never one only in the working copy, with PATH in the entries' name order.
func TestPrepareDetects(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "Dev", "dev@example.com")
	store := t.TempDir()
	vcsBin(t, filepath.Join(store, "go-bin", "bin"), "git")
	p.Nix, _ = fakeShells(t, store)
	bare, proj := filepath.Join(t.TempDir(), "origin.git"), filepath.Join(t.TempDir(), "proj")
	runTool(t, onPath(t, "git"), "", env, "init", "--bare", bare)
	runTool(t, onPath(t, "git"), "", env, "init", proj)
	if err := os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTool(t, onPath(t, "git"), proj, env, "add", "go.mod")
	runTool(t, onPath(t, "git"), proj, env, "commit", "-m", "go")
	runTool(t, onPath(t, "git"), proj, env, "remote", "add", "origin", bare)
	runTool(t, onPath(t, "git"), proj, env, "push", "-u", "origin", "HEAD:main")
	runTool(t, onPath(t, "git"), proj, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	if err := os.WriteFile(filepath.Join(proj, "Cargo.toml"), nil, 0o644); err != nil { // working copy only
		t.Fatal(err)
	}
	r := Run{
		Repo: "o/g", Project: proj, Checkout: filepath.Join(t.TempDir(), "issue-5"), Name: "issue-5", Program: "claude",
		Library: map[string]config.Devshell{
			"go":   {Flake: "github:o/t#go", Markers: []string{"go.mod"}},
			"lint": {Flake: "github:o/t#lint", Markers: []string{"go.mod"}},
			"rust": {Flake: "github:o/t#rust", Markers: []string{"Cargo.toml"}},
			"base": {Flake: "github:o/t#base"},
		},
	}
	if _, err := p.Prepare(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	pol, err := os.ReadFile(filepath.Join(RunDir(p.Dir, r.Repo, r.Name), "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- path: /nix/store/go-bin\n", "- path: /nix/store/lint-bin\n",
		"PATH: " + store + "/go-bin/bin:" + store + "/lint-bin/bin:/usr/bin"} {
		if !strings.Contains(string(pol), want) {
			t.Errorf("policy lacks %q:\n%s", want, pol)
		}
	}
	for _, not := range []string{"rust", "base"} {
		if strings.Contains(string(pol), not+"-bin") {
			t.Errorf("policy holds %s:\n%s", not, pol)
		}
	}
}

// Every entry marked always follows what was picked, by the key, the project's flake or
// detection, in name order, and one already picked is not added again.
func TestDevshellsAlways(t *testing.T) {
	t.Parallel()
	lib := map[string]config.Devshell{
		"go":   {Flake: "lib#go", Markers: []string{"go.mod"}},
		"vcs":  {Flake: "lib#vcs", Always: true},
		"base": {Flake: "lib#base", Always: true, Markers: []string{"Cargo.toml"}},
	}
	for _, c := range []struct {
		name  string
		files []string
		key   []string
		want  []string // "" is the project's own flake
	}{
		{"own flake", []string{"flake.nix", "flake.lock"}, nil, []string{"", "lib#base", "lib#vcs"}},
		{"key", nil, []string{"x#a"}, []string{"x#a", "lib#base", "lib#vcs"}},
		{"key names an always entry", nil, []string{"lib#vcs", "x#a"}, []string{"lib#vcs", "x#a", "lib#base"}},
		{"detection", []string{"go.mod"}, nil, []string{"lib#go", "lib#base", "lib#vcs"}},
		{"detection picks an always entry", []string{"Cargo.toml"}, nil, []string{"lib#base", "lib#vcs"}},
		{"nothing else", nil, nil, []string{"lib#vcs", "lib#base"}},
	} {
		show := func(f string) (string, error) {
			if slices.Contains(c.files, f) {
				return f, nil
			}
			return "", os.ErrNotExist
		}
		shells, err := devshells(Run{Devshells: c.key, Library: lib}, "abc", show)
		var got []string
		for _, s := range shells {
			got = append(got, s.ref)
		}
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

// originProject is a git repository whose origin's HEAD holds a flake.
func originProject(t *testing.T, p Playpen, env []string) string {
	t.Helper()
	bare, proj := filepath.Join(t.TempDir(), "origin.git"), filepath.Join(t.TempDir(), "proj")
	runTool(t, onPath(t, "git"), "", env, "init", "--bare", bare)
	runTool(t, onPath(t, "git"), "", env, "init", proj)
	for _, file := range []string{"flake.nix", "flake.lock"} {
		if err := os.WriteFile(filepath.Join(proj, file), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTool(t, onPath(t, "git"), proj, env, "add", "flake.nix", "flake.lock")
	runTool(t, onPath(t, "git"), proj, env, "commit", "-m", "flake")
	runTool(t, onPath(t, "git"), proj, env, "remote", "add", "origin", bare)
	runTool(t, onPath(t, "git"), proj, env, "push", "-u", "origin", "HEAD:main")
	runTool(t, onPath(t, "git"), proj, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	return proj
}

// A run is refused when its devshells' PATH has no jj for a jj project, or no git for a git
// project or a clone; an always entry that holds it lets it run, behind the project's own
// devshell, with both closures.
func TestPrepareVCS(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		jj      bool     // the project is a jj repository
		clone   bool     // the checkout holds a .git directory
		own     []string // the tools of the project's devshell
		always  []string // the tools of the always entry; nil is no entry
		missing string
	}{
		{name: "git project", own: []string{"git"}},
		{name: "git project, no git", own: []string{"jj"}, missing: "git"},
		{name: "git from an always entry", always: []string{"git"}},
		{name: "jj workspace", jj: true, own: []string{"jj"}},
		{name: "jj project, no jj", jj: true, clone: true, own: []string{"git"}, missing: "jj"},
		{name: "clone, no git", jj: true, clone: true, own: []string{"jj"}, missing: "git"},
		{name: "clone, both from an always entry", jj: true, clone: true, always: []string{"jj", "git"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p, env := prepareFixture(t, "Dev", "dev@example.com")
			proj := originProject(t, p, env)
			if c.jj {
				runTool(t, onPath(t, "jj"), proj, env, "git", "init", "--colocate")
			}
			store := t.TempDir()
			own := vcsBin(t, filepath.Join(store, "default-bin", "bin"), c.own...)
			base := vcsBin(t, filepath.Join(store, "base-bin", "bin"), c.always...)
			p.Nix, _ = fakeShells(t, store)
			r := Run{Repo: "o/r", Project: proj, Checkout: filepath.Join(t.TempDir(), "issue-1"), Name: "issue-1", Program: "claude"}
			if c.always != nil {
				r.Library = map[string]config.Devshell{"base": {Flake: "github:o/t#base", Always: true}}
			}
			if c.clone {
				if err := os.MkdirAll(filepath.Join(r.Checkout, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			_, err := p.Prepare(context.Background(), r)
			pol, readErr := os.ReadFile(filepath.Join(RunDir(p.Dir, r.Repo, r.Name), "policy.yaml"))
			if c.missing != "" {
				if err == nil || !strings.Contains(err.Error(), "no "+c.missing+" in") || !strings.Contains(err.Error(), "always") {
					t.Errorf("err %v, want a refusal naming %s and always", err, c.missing)
				}
				if readErr == nil {
					t.Errorf("a refused run has a policy:\n%s", pol)
				}
				return
			}
			if err != nil || readErr != nil {
				t.Fatal(err, readErr)
			}
			want := []string{"PATH: " + own + ":/usr/bin", "- path: /nix/store/default-bin\n"}
			if c.always != nil {
				want = []string{"PATH: " + own + ":" + base + ":/usr/bin", "- path: /nix/store/default-bin\n", "- path: /nix/store/base-bin\n"}
			}
			for _, w := range want {
				if !strings.Contains(string(pol), w) {
					t.Errorf("policy lacks %q:\n%s", w, pol)
				}
			}
		})
	}
}

// A reviewer gets no devshell, neither the project's nor an always entry's: nix is never asked for
// one, one that holds no VCS tool refuses nothing, and PATH is the system's. It commits nothing, so it
// gets no identity config. The harness keeps its program and its sandbox_toolchain. A worker of the
// same project has them all.
func TestPrepareReviewerHasNoDevshell(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "Dev", "dev@example.com")
	proj := originProject(t, p, env)
	store := t.TempDir()
	own := vcsBin(t, filepath.Join(store, "default-bin", "bin"))
	base := vcsBin(t, filepath.Join(store, "base-bin", "bin"))
	var log string
	p.Nix, log = fakeShells(t, store)
	worker := Run{
		Repo: "o/r", Project: proj, Checkout: filepath.Join(t.TempDir(), "issue-1"), Name: "issue-1", Program: "claude",
		Toolchain: []string{"/opt/harness-libexec"},
		Library:   map[string]config.Devshell{"base": {Flake: "github:o/t#base", Always: true}},
	}
	reviewer := worker
	reviewer.Review = ReviewDir(p.Dir, worker.Repo, worker.Name)
	prepared := func(r Run, dir string) profile {
		t.Helper()
		if _, err := p.Prepare(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "policy.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Profiles map[string]profile `yaml:"profiles"`
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Profiles[r.profile()]
	}

	run := filepath.Dir(reviewer.Review)
	got := prepared(reviewer, run)
	if path := got.Env.Set["PATH"]; path != hostPath {
		t.Errorf("the reviewer's PATH is %v, want %s", path, hostPath)
	}
	exe, err := lookPath("claude", p.Host.Env)
	if err != nil {
		t.Fatal(err)
	}
	want := []root{{Path: exe}, {Path: "/opt/harness-libexec"}}
	if !reflect.DeepEqual(got.Toolchain, want) {
		t.Errorf("the reviewer's toolchain is %+v, want %+v", got.Toolchain, want)
	}
	for _, key := range []string{"JJ_CONFIG", "GIT_CONFIG_GLOBAL"} {
		if v, ok := got.Env.Set[key]; ok {
			t.Errorf("the reviewer's %s is %v, want none", key, v)
		}
	}
	if b, err := os.ReadFile(log); err == nil {
		t.Errorf("nix was run for a reviewer:\n%s", b)
	}

	vcsBin(t, base, "git")
	if path, want := prepared(worker, RunDir(p.Dir, worker.Repo, worker.Name)).Env.Set["PATH"], own+":"+base+":"+hostPath; path != want {
		t.Errorf("the worker's PATH is %v, want %s", path, want)
	}
}

// A tool in the system's directories does not count. /bin/sh is on every host, and stands for
// Apple's /usr/bin/git.
func TestMissingTool(t *testing.T) {
	t.Parallel()
	dir := vcsBin(t, t.TempDir(), "jj")
	for _, c := range []struct {
		path, tool, want string
	}{
		{dir, "jj", ""},
		{dir, "git", "git"},
		{"/bin:/usr/bin/", "sh", "sh"},
		{"", "jj", "jj"},
	} {
		if got, err := missingTool(t.Context(), local(), c.path, []string{c.tool}); err != nil || got != c.want {
			t.Errorf("missingTool(%q, %s) = %q, want %q", c.path, c.tool, got, c.want)
		}
	}
}

// NixOS's own directories are the system's too: the one a dispatch outside the boundary has, and the floor's.
func TestMissingToolOnNixOS(t *testing.T) {
	t.Parallel()
	m := machinetest.New(nil)
	for _, dir := range []string{machine.NixOSPath, floorBin, "/shell/bin"} {
		putThere(t, m, dir+"/jj", "")
	}
	for path, want := range map[string]string{
		machine.NixOSPath: "jj", floorBin: "jj", machine.NixOSPath + "/:" + floorBin: "jj", floorBin + ":/shell/bin": "",
	} {
		if got, err := missingTool(t.Context(), m, path, []string{"jj"}); err != nil || got != want {
			t.Errorf("missingTool(%q) = %q, %v, want %q", path, got, err, want)
		}
	}
}

// The policy never names TMPDIR, nor an agent's own spelling of it: a sandboxed agent's scratch
// is playpen's run scratch, new for every run and removed by playpen's teardown, or by its run
// record eviction for a run killed before it (playpen spec §4.2, §5.7, §14.1). The skill tells a
// sandboxed worker to leave its scratch files there for that reason.
func TestPolicyLeavesTMPDIRToPlaypen(t *testing.T) {
	t.Parallel()
	account := config.Account{ModelMinter: []string{"/bin/mint", "model"}, GitHubMinter: []string{"/bin/mint", "gh"}}
	c := closureOf{Out: "/nix/store/aaa-shell-env", Paths: []string{"/nix/store/aaa-shell-env"}}
	for _, r := range []Run{
		{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Account: account},
		{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Account: account, Kind: quota.KindAntigravity},
		{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Account: account, Review: ReviewDir("/state", "o/r", "issue-1"), Shared: true},
	} {
		got, err := policyOf(t, r.profile(), r, c, "/bin/agent", "", "/state/jj.toml", "/state/gitconfig")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"TMPDIR", "TMPPREFIX"} {
			if strings.Contains(string(got), name) {
				t.Errorf("kind %q review %q: the policy names %s:\n%s", r.Kind, r.Review, name, got)
			}
		}
	}
}
