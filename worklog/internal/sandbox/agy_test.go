package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// An agy run's policy has no HOME and no home area, grants the wrapper's directory and the
// harness's extra toolchain beside its program, and has the account's model minter on agy's five
// routes, the token endpoint answered by the broker, beside the GitHub route. A reviewer's has
// the five routes and no GitHub route.
func TestPolicyAgy(t *testing.T) {
	t.Parallel()
	r := Run{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Kind: quota.KindAntigravity, Toolchain: []string{"/opt/agy-real"},
		Account: config.Account{ModelMinter: []string{"playpen-minter-agy"}, GitHubMinter: []string{"/bin/mint", "gh"}}}
	c := closureOf{Out: "/nix/store/aaa-shell-env", Paths: []string{"/nix/store/aaa-shell-env"}, PATH: "/nix/store/aaa-shell-env/bin"}
	name := AgyProfile(Profile(r.Repo))
	got, err := policyOf(t, name, r, c, "/opt/agy", "/state/runs/o/r/issue-1/bin", "/state/jj.toml", "")
	if err != nil {
		t.Fatal(err)
	}
	routes := `      - host: daily-cloudcode-pa.googleapis.com
        path_prefix: /
        minter: agy
        delivery:
          env: AGY_TOKEN
      - host: www.googleapis.com
        path_prefix: /oauth2/
        minter: agy
        delivery:
          env: AGY_TOKEN
      - host: play.googleapis.com
        path_prefix: /
        minter: agy
        delivery:
          env: AGY_TOKEN
      - host: aicode.googleapis.com
        path_prefix: /
        minter: agy
        delivery:
          env: AGY_TOKEN
      - host: oauth2.googleapis.com
        path_prefix: /token
        minter: agy
        delivery:
          env: AGY_TOKEN
        answer: oauth-refresh
`
	want := `version: 1
minters:
  agy:
    command: [playpen-minter-agy]
  github:
    command: [/bin/mint, gh]
workspaces:
  qm-o-r-agy:
    roots:
      - path: /ws/o/r/issue-1
        mode: readwrite
profiles:
  qm-o-r-agy:
    workspaces: [qm-o-r-agy]
    toolchain:
      - path: /nix/store/aaa-shell-env
      - path: /opt/agy
      - path: /opt/agy-real
      - path: /state/runs/o/r/issue-1/bin
      - path: /state/jj.toml
    env:
      set:
        GH_PAGER: cat
        GH_PROMPT_DISABLED: "1"
        GIT_CONFIG_NOSYSTEM: "1"
        GIT_PAGER: cat
        JJ_CONFIG: /state/jj.toml
        JJ_PAGER: cat
        PAGER: cat
        PATH: /nix/store/aaa-shell-env/bin:/usr/bin:/bin:/usr/sbin:/sbin
    credentials:
` + routes + `      - host: api.github.com
        path_prefix: /
        minter: github
        delivery:
          env: GH_TOKEN
`
	if string(got) != want {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want)
	}
	r.Review = "/state/review/work"
	got, err = policyOf(t, AgyProfile(ReviewProfile(r.Repo)), r, c, "/opt/agy", "/state/review/bin", "/state/jj.toml", "")
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if !strings.HasSuffix(s, "    credentials:\n"+routes) || strings.Contains(s, "github") || strings.Contains(s, "HOME") {
		t.Errorf("reviewer's policy:\n%s", s)
	}
}

// The wrapper, run by sh, writes agy's login file and its -session file under HOME with mode
// 0600, the phantom in both token fields, then execs the program it names with its arguments,
// under the umask it was started with.
// With AGY_TOKEN unset it fails and writes nothing.
func TestWrapper(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	prog := filepath.Join(bin, "it's agy") // a quote and a space in the path
	if err := exectest.WriteScript(prog, "printf '%s|' \"$AGY_CLI_FORCE_FILE_TOKEN_STORAGE\" \"$(umask)\" \"$@\"\n"); err != nil {
		t.Fatal(err)
	}
	wrap, err := writeWrapper(t.Context(), machine.Local(hosttools.Tools{}), t.TempDir(), prog)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(wrap); !strings.Contains(string(b), "docs/install.md") {
		t.Errorf("the wrapper names no recipe:\n%s", b)
	}
	sh := func(home string, env ...string) (string, error) {
		cmd := exec.Command("/bin/sh", "-c", `umask 027; exec /bin/sh "$0" "$@"`, wrap, "-p", "a b")
		cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin"}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	home := t.TempDir()
	out, err := sh(home, "AGY_TOKEN=PHANTOM")
	if err != nil || out != "1|0027|-p|a b|" {
		t.Fatalf("wrapper: %q, %v", out, err)
	}
	login := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	for _, f := range []string{login, login + "-session"} {
		if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", f, fi, err)
		}
	}
	var file struct {
		Token struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
		} `json:"token"`
	}
	b, err := os.ReadFile(login)
	if err != nil || json.Unmarshal(b, &file) != nil || file.Token.Access != "PHANTOM" || file.Token.Refresh != "PHANTOM" {
		t.Errorf("login file %s, %v", b, err)
	}

	home = t.TempDir()
	if out, err := sh(home); err == nil || strings.Contains(out, "|") {
		t.Errorf("with no AGY_TOKEN: %q, %v", out, err)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("with no AGY_TOKEN the wrapper wrote %v", entries)
	}
}

// Prepare runs agy's wrapper under agy's own profile, removes the account's old kept login and
// seeds .gemini with no login: onboarding done, the checkout's real path trusted, and the
// developer's GEMINI.md and skills, each keeping what was there.
func TestPrepareAgy(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "Dev", "dev@example.com")
	proj := filepath.Join(t.TempDir(), "proj")
	runTool(t, onPath(t, "jj"), "", env, "git", "init", proj)
	if err := os.WriteFile(filepath.Join(proj, ".jj", "repo", "config.toml"), []byte("[revset-aliases]\n\"trunk()\" = \"main\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"flake.nix": "{ outputs = _: {}; }\n", "flake.lock": "{}\n"} {
		writeT(t, filepath.Join(proj, file), content)
	}
	runTool(t, onPath(t, "jj"), proj, env, "-R", proj, "commit", "-m", "flake")
	runTool(t, onPath(t, "jj"), proj, env, "-R", proj, "bookmark", "create", "main", "-r", "@-")

	// The checkout is reached through a symlink: agy trusts its real path.
	real, link := t.TempDir(), filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(link, "issue-1")
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	r := Run{Repo: "o/r", Project: proj, Checkout: checkout, Name: "issue-1", Program: "claude", Args: []string{"--yolo"},
		Kind: quota.KindAntigravity, Harness: "agy", AccountName: "pro",
		Account: config.Account{ModelMinter: []string{"playpen-minter-agy"}, GitHubMinter: []string{"/bin/mint", "gh"}}}

	old := filepath.Join(p.Agents, "qm-login-pro")
	writeT(t, filepath.Join(old, "agy", ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"), "SECRET-TOKEN")
	gemini := geminiDir(p.Agents, "qm-o-r-agy")
	writeT(t, filepath.Join(gemini, "antigravity-cli", "cache", "onboarding.json"), `{"other": 1}`)
	writeT(t, settingsFile(gemini), `{"model": "m"}`)
	// The developer's GEMINI.md and skills are symlinks, as a home-manager's are.
	p.Home = t.TempDir()
	src := t.TempDir()
	writeT(t, filepath.Join(src, "GEMINI.md"), "be terse")
	writeT(t, filepath.Join(src, "skills", "s", "SKILL.md"), "skill")
	writeT(t, filepath.Join(p.Home, ".gemini", "keep"), "")
	for _, n := range []string{"GEMINI.md", "skills"} {
		if err := os.Symlink(filepath.Join(src, n), filepath.Join(p.Home, ".gemini", n)); err != nil {
			t.Fatal(err)
		}
	}

	argv, err := p.Prepare(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	run := RunDir(p.Dir, "o/r", "issue-1")
	file, wrap := filepath.Join(run, "policy.yaml"), filepath.Join(run, "bin", "agy-phantom")
	if want := []string{p.Exe, "run", "--policy", file, "--profile", "qm-o-r-agy", "--agent", "agy", "--", wrap, "--yolo"}; !slices.Equal(argv, want) {
		t.Errorf("argv %q, want %q", argv, want)
	}
	if b, err := os.ReadFile(wrap); err != nil || !strings.HasSuffix(string(b), "exec '"+filepath.Join(filepath.Dir(p.Exe), "claude")+"' \"$@\"\n") {
		t.Errorf("wrapper %s, %v", b, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old kept login is left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gemini, "antigravity-cli", "antigravity-oauth-token-unified")); !os.IsNotExist(err) {
		t.Errorf("a login was seeded: %v", err)
	}
	if s := readJSON(t, filepath.Join(gemini, "antigravity-cli", "cache", "onboarding.json")); s["consumerOnboardingComplete"] != true || s["onboardingComplete"] != true || s["other"] != 1.0 {
		t.Errorf("onboarding.json %v", s)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	s := readJSON(t, settingsFile(gemini))
	if dirs, _ := s["trustedWorkspaces"].([]any); s["model"] != "m" || len(dirs) != 1 || dirs[0] != filepath.Join(resolved, "issue-1") {
		t.Errorf("settings.json %v", s)
	}
	if b, err := os.ReadFile(filepath.Join(gemini, "GEMINI.md")); err != nil || string(b) != "be terse" {
		t.Errorf("GEMINI.md %q, %v", b, err)
	}
	if fi, err := os.Lstat(filepath.Join(gemini, "skills")); err != nil || !fi.IsDir() {
		t.Errorf("skills: %v, %v: want a directory, not a link", fi, err)
	}
	if _, err := os.Stat(filepath.Join(p.Agents, "qm-o-r", "claude")); err == nil {
		t.Error("an agy run seeded claude's state")
	}
	if pol, _ := os.ReadFile(file); strings.Contains(string(pol), "HOME") || strings.Contains(string(pol), "anthropic") ||
		!strings.Contains(string(pol), "path: "+filepath.Join(run, "bin")+"\n") {
		t.Errorf("policy:\n%s", pol)
	}

	// An account that cannot name a directory is refused before anything is removed.
	r.AccountName = ".."
	if _, err := p.Prepare(context.Background(), r); err == nil {
		t.Error("Prepare of account .. succeeded")
	}

	// refresh drops the checkout, gone by then, from the profile's trusted folders.
	if err := os.Remove(checkout); err != nil {
		t.Fatal(err)
	}
	if err := Untrust(p.Agents, p.Dir, p.Dir, "o/r", "issue-1", checkout); err != nil {
		t.Fatal(err)
	}
	if s := readJSON(t, settingsFile(gemini)); s["model"] != "m" || len(s["trustedWorkspaces"].([]any)) != 0 {
		t.Errorf("settings.json after Untrust %v", s)
	}
}

// Lock holds one launch of an agy profile at a time: a second waits until the first is released,
// or its context ends. Another profile, or a claude run, does not wait.
func TestLock(t *testing.T) {
	t.Parallel()
	p := Playpen{Dir: t.TempDir()}
	agy := Run{Repo: "o/r", Kind: quota.KindAntigravity}
	ctx := context.Background()
	release, err := p.Lock(ctx, agy)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []Run{{Repo: "o/r", Kind: quota.KindClaude}, {Repo: "o/r", Kind: quota.KindAntigravity, Review: "/x"}} {
		other, err := p.Lock(ctx, r)
		if err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
		other()
	}
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := p.Lock(short, agy); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Lock = %v, want it to wait out its context", err)
	}
	got := make(chan error)
	go func() {
		second, err := p.Lock(ctx, agy)
		if err == nil {
			second()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("second Lock returned %v while the first held it", err)
	case <-time.After(150 * time.Millisecond):
	}
	release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func writeT(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
