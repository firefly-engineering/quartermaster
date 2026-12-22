package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/command"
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
	got, err := policy(Profile(r.Repo), r, c, "/opt/homebrew/bin/claude", "/state/runs/o/r/issue-1/jj.toml", "")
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
	got, err := policy(ReviewProfile(r.Repo), r, c, "/opt/homebrew/bin/claude", "/state/runs/o/r/issue-1/review/jj.toml", "")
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
		got, err := policy(Profile(c.r.Repo), c.r, closureOf{}, "/bin/claude", "/jj.toml", "")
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
	nixBin, _ := fakeNix(t)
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
	if err := toml.NewEncoder(&jjBuf).Encode(map[string]any{"user": map[string]string{"name": name, "email": email}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jjCfg, jjBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitCfg, []byte("[user]\n\tname = Other\n\temail = other@example.com\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"JJ_CONFIG=" + jjCfg,
		"GIT_CONFIG_GLOBAL=" + gitCfg,
		"GIT_CONFIG_NOSYSTEM=1",
		"PATH=" + bin,
	}
	p := Playpen{
		Exe: playpenBin, Nix: nixBin, JJ: jjBin, Git: gitBin,
		Env: env, Dir: t.TempDir(), Agents: t.TempDir(), System: "aarch64-darwin",
	}
	return p, env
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
	runTool(t, p.Git, "", env, "init", "--bare", bare)
	runTool(t, p.Git, "", env, "init", proj)
	for file, content := range map[string]string{"flake.nix": "{ outputs = _: {}; }\n", "flake.lock": "{}\n"} {
		if err := os.WriteFile(filepath.Join(proj, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTool(t, p.Git, proj, env, "add", "flake.nix", "flake.lock")
	runTool(t, p.Git, proj, env, "commit", "-m", "flake")
	runTool(t, p.Git, proj, env, "remote", "add", "origin", bare)
	runTool(t, p.Git, proj, env, "push", "-u", "origin", "HEAD:main")
	runTool(t, p.Git, proj, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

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
	if got := strings.TrimSpace(runTool(t, p.Git, "", sandboxEnv, "config", "--get", "user.name")); got != wantName {
		t.Errorf("git user.name = %q, want %q", got, wantName)
	}
	if got := strings.TrimSpace(runTool(t, p.Git, "", sandboxEnv, "config", "--get", "user.email")); got != wantEmail {
		t.Errorf("git user.email = %q, want %q", got, wantEmail)
	}
	if got := strings.TrimSpace(runTool(t, p.Git, "", sandboxEnv, "config", "--get", "--bool", "commit.gpgsign")); got != "false" {
		t.Errorf("git commit.gpgsign = %q, want false", got)
	}
	clone := t.TempDir()
	runTool(t, p.Git, "", sandboxEnv, "init", clone)
	if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTool(t, p.Git, clone, sandboxEnv, "add", "a.txt")
	runTool(t, p.Git, clone, sandboxEnv, "commit", "-m", "work")
	if got := strings.TrimSpace(runTool(t, p.Git, clone, sandboxEnv, "log", "-1", "--format=%an <%ae>")); got != wantName+" <"+wantEmail+">" {
		t.Errorf("commit author = %q, want %q", got, wantName+" <"+wantEmail+">")
	}
}

// Preparing a run of a jj project keeps its policy unchanged (no gitconfig, no GIT_CONFIG_GLOBAL)
// and still reads repo-scoped jj config.
func TestPrepareJJProjectUnchanged(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "User Dev", "user@example.com")

	proj := filepath.Join(t.TempDir(), "proj")
	runTool(t, p.JJ, "", env, "git", "init", proj)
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
	runTool(t, p.JJ, proj, env, "-R", proj, "commit", "-m", "flake")
	runTool(t, p.JJ, proj, env, "-R", proj, "bookmark", "create", "main", "-r", "@-")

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

// A login's policy grants one directory, the program and the extra toolchain, and nothing else:
// no credential, no area, no HOME.
func TestLoginRun(t *testing.T) {
	t.Parallel()
	p := Playpen{Exe: "/bin/playpen", Dir: t.TempDir(), Agents: t.TempDir()}
	argv, dir, err := p.LoginRun("pro", "/opt/agy", []string{"/opt/agy-real"}, false)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(p.Dir, "login", "pro", "policy.yaml")
	if want := []string{"/bin/playpen", "run", "--policy", file, "--profile", "qm-login-pro", "--agent", "agy", "--", "/opt/agy", "login", "--no-browser"}; !slices.Equal(argv, want) {
		t.Errorf("argv %q, want %q", argv, want)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || dir != filepath.Join(p.Dir, "login", "pro", "work") {
		t.Errorf("dir %s: %v", dir, err)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := `version: 1
workspaces:
  qm-login-pro:
    roots:
      - path: ` + dir + `
        mode: readwrite
profiles:
  qm-login-pro:
    workspaces: [qm-login-pro]
    toolchain:
      - path: /opt/agy
      - path: /opt/agy-real
    env:
      set:
        PATH: /usr/bin:/bin:/usr/sbin:/sbin
`
	if string(got) != want {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want)
	}
	if argv, _, _ = p.LoginRun("pro", "/opt/agy", nil, true); argv[len(argv)-1] != "--status" {
		t.Errorf("status argv %q", argv)
	}
	for _, bad := range []string{"", "..", "a/b"} {
		if _, _, err := p.LoginRun(bad, "/opt/agy", nil, false); err == nil {
			t.Errorf("account %q: no error", bad)
		}
	}
}

// Login names the two files of an account's kept login and finds it only when both are there.
func TestLogin(t *testing.T) {
	t.Parallel()
	agents := t.TempDir()
	files, ok := Login(agents, "pro")
	gemini := filepath.Join(agents, "qm-login-pro", "agy", ".gemini")
	if want := [2]string{filepath.Join(gemini, "antigravity-cli", "antigravity-oauth-token-unified"), filepath.Join(gemini, "antigravity-unified-session")}; files != want || ok {
		t.Fatalf("Login = %q, %v; want %q, false", files, ok, want)
	}
	for i, f := range files {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := Login(agents, "pro"); ok != (i == 1) {
			t.Errorf("with %d of 2 files: ok = %v", i+1, ok)
		}
	}
}

// fakeShells writes a nix that logs each call and answers any devshell attribute <a>: its output
// /nix/store/<a>-env, its closure that and /nix/store/<a>-bin, and its PATH /nix/store/<a>-bin/bin.
// A reference resolves to itself locked at rev 1, but a path: one, which has no rev.
func fakeShells(t *testing.T) (bin, log string) {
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
print-dev-env*) echo "{\"variables\":{\"PATH\":{\"value\":\"/nix/store/${last##*.}-bin/bin\"}}}" ;;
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
	nix, log := fakeShells(t)
	p := Playpen{Nix: nix, Dir: t.TempDir(), System: "aarch64-darwin"}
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
	p.Nix, _ = fakeShells(t)
	bare, proj := filepath.Join(t.TempDir(), "origin.git"), filepath.Join(t.TempDir(), "proj")
	runTool(t, p.Git, "", env, "init", "--bare", bare)
	runTool(t, p.Git, "", env, "init", proj)
	if err := os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTool(t, p.Git, proj, env, "add", "go.mod")
	runTool(t, p.Git, proj, env, "commit", "-m", "go")
	runTool(t, p.Git, proj, env, "remote", "add", "origin", bare)
	runTool(t, p.Git, proj, env, "push", "-u", "origin", "HEAD:main")
	runTool(t, p.Git, proj, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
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
		"PATH: /nix/store/go-bin/bin:/nix/store/lint-bin/bin:/usr/bin"} {
		if !strings.Contains(string(pol), want) {
			t.Errorf("policy lacks %q:\n%s", want, pol)
		}
	}
	for _, not := range []string{"rust", "base"} {
		if strings.Contains(string(pol), not) {
			t.Errorf("policy holds %s:\n%s", not, pol)
		}
	}
}
