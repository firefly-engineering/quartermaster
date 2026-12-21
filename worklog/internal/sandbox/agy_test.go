package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// An agy run's policy has no HOME, no home area and no model route, keeps the GitHub route, and
// grants the harness's extra toolchain beside its program. A reviewer's has no route at all.
func TestPolicyAgy(t *testing.T) {
	t.Parallel()
	r := Run{Repo: "o/r", Checkout: "/ws/o/r/issue-1", Kind: quota.KindAntigravity, Toolchain: []string{"/opt/agy-real"},
		Account: config.Account{GitHubMinter: []string{"/bin/mint", "gh"}}}
	c := closureOf{Out: "/nix/store/aaa-shell-env", Paths: []string{"/nix/store/aaa-shell-env"}, PATH: "/nix/store/aaa-shell-env/bin"}
	name := AgyProfile(Profile(r.Repo))
	got, err := policy(name, r, c, "/opt/agy", "/state/jj.toml", "")
	if err != nil {
		t.Fatal(err)
	}
	want := `version: 1
minters:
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
      - path: /state/jj.toml
    env:
      set:
        GIT_CONFIG_NOSYSTEM: "1"
        JJ_CONFIG: /state/jj.toml
        PATH: /nix/store/aaa-shell-env/bin:/usr/bin:/bin:/usr/sbin:/sbin
    credentials:
      - host: api.github.com
        path_prefix: /
        minter: github
        delivery:
          env: GH_TOKEN
`
	if string(got) != want {
		t.Errorf("policy:\n%s\nwant:\n%s", got, want)
	}
	r.Review = "/state/review/work"
	got, err = policy(AgyProfile(ReviewProfile(r.Repo)), r, c, "/opt/agy", "/state/jj.toml", "")
	if err != nil {
		t.Fatal(err)
	}
	if s := string(got); strings.Contains(s, "minters") || strings.Contains(s, "credentials") || strings.Contains(s, "HOME") {
		t.Errorf("reviewer's policy:\n%s", s)
	}
}

// Prepare runs agy under its own profile and seeds its .gemini: the kept login, onboarding done,
// the checkout's real path trusted, and the developer's GEMINI.md and skills, each keeping what
// was there. With no kept login it fails, naming the login command.
func TestPrepareAgy(t *testing.T) {
	t.Parallel()
	p, env := prepareFixture(t, "Dev", "dev@example.com")
	proj := filepath.Join(t.TempDir(), "proj")
	runTool(t, p.JJ, "", env, "git", "init", proj)
	if err := os.WriteFile(filepath.Join(proj, ".jj", "repo", "config.toml"), []byte("[revset-aliases]\n\"trunk()\" = \"main\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"flake.nix": "{ outputs = _: {}; }\n", "flake.lock": "{}\n"} {
		writeT(t, filepath.Join(proj, file), content)
	}
	runTool(t, p.JJ, proj, env, "-R", proj, "commit", "-m", "flake")
	runTool(t, p.JJ, proj, env, "-R", proj, "bookmark", "create", "main", "-r", "@-")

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
		Kind: quota.KindAntigravity, Harness: "agy", AccountName: "pro", Account: config.Account{GitHubMinter: []string{"/bin/mint", "gh"}}}

	if _, err := p.Prepare(context.Background(), r); err == nil || !strings.Contains(err.Error(), "worklog sandbox login agy") {
		t.Fatalf("Prepare with no login: %v", err)
	}

	login, _ := Login(p.Agents, "pro")
	for i, f := range login {
		writeT(t, f, []string{"SECRET-TOKEN", "session"}[i])
	}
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
	file := filepath.Join(RunDir(p.Dir, "o/r", "issue-1"), "policy.yaml")
	if want := []string{p.Exe, "run", "--policy", file, "--profile", "qm-o-r-agy", "--agent", "agy", "--", filepath.Join(filepath.Dir(p.Exe), "claude"), "--yolo"}; !slices.Equal(argv, want) {
		t.Errorf("argv %q, want %q", argv, want)
	}
	for i, f := range loginFiles(gemini) {
		b, err := os.ReadFile(f)
		fi, _ := os.Stat(f)
		if err != nil || string(b) != []string{"SECRET-TOKEN", "session"}[i] || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %q, %v, %v", f, b, fi.Mode(), err)
		}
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
	if pol, _ := os.ReadFile(file); strings.Contains(string(pol), "HOME") || strings.Contains(string(pol), "anthropic") {
		t.Errorf("policy:\n%s", pol)
	}

	// refresh drops the checkout, gone by then, from the profile's trusted folders.
	if err := os.Remove(checkout); err != nil {
		t.Fatal(err)
	}
	if err := Untrust(p.Agents, p.Dir, "o/r", "issue-1", checkout); err != nil {
		t.Fatal(err)
	}
	if s := readJSON(t, settingsFile(gemini)); s["model"] != "m" || len(s["trustedWorkspaces"].([]any)) != 0 {
		t.Errorf("settings.json after Untrust %v", s)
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
