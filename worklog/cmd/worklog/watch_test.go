package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dash"
)

type liveScreen struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *liveScreen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *liveScreen) wait(t *testing.T, text string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		ok := strings.Contains(s.b.String(), text)
		s.mu.Unlock()
		if ok {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("%q never shown in:\n%q", text, s.b.String())
}

func (s *liveScreen) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

func swapLink(t *testing.T, target, link string) {
	t.Helper()
	tmp := link + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Acceptance criterion 1: a dashboard whose config gains a [machine.<name>] for this machine shows
// the diff of a run recorded on it without a restart, when the config file's symlink is swapped.
func TestDashReloadsConfigAndShowsRefusedDiff(t *testing.T) {
	t.Parallel()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	jjPath, err := exec.LookPath("jj")
	if err != nil {
		t.Skip("jj not on PATH")
	}

	h := testHost(t)
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "git":
			return gitPath, nil
		case "jj":
			return jjPath, nil
		default:
			return "", exec.ErrNotFound
		}
	}

	// Build a real git project and a run clone with a refused workflow change.
	root := t.TempDir()
	proj := filepath.Join(root, "acme", "web")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, proj, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(proj, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, proj, "add", "README.md")
	gitRun(t, proj, "commit", "-m", "init")
	base := gitRun(t, proj, "rev-parse", "HEAD")

	ws := filepath.Join(t.TempDir(), "acme", "web", "playpen-228")
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "clone", proj, ws)
	wf := filepath.Join(ws, ".github", "workflows", "ci.yml")
	if err := os.MkdirAll(filepath.Dir(wf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wf, []byte("on: push\nname: ci-reloaded-marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, ws, "add", ".github/workflows/ci.yml")
	gitRun(t, ws, "commit", "-m", "add workflow")
	head := gitRun(t, ws, "rev-parse", "HEAD")

	repo := dashVault(t)
	rec := "---\n" +
		"state: WAITING\n" +
		"kind: issue\n" +
		"title: Touches CI on ash\n" +
		"repo: acme/web\n" +
		"summary: \"review before publishing: deny: .github/workflows/ci.yml\"\n" +
		"ws: " + strconv.Quote(ws) + "\n" +
		"machine: ash\n" +
		"phase: refused\n" +
		"gate: deny\n" +
		"refusal: {count: 1, paths: [{path: .github/workflows/ci.yml, added: 2, removed: 0}], base: " + strconv.Quote(base) + ", head: " + strconv.Quote(head) + "}\n" +
		"---\n"
	if err := os.WriteFile(filepath.Join(repo, "worklog", "items", "playpen-228.md"), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}

	// Config starts as a Nix-style symlink with NO [machine.ash].
	cfgDir := t.TempDir()
	v1 := filepath.Join(cfgDir, "v1.toml")
	v2 := filepath.Join(cfgDir, "v2.toml")
	baseCfg := "[vault]\nrepo = " + strconv.Quote(repo) + "\n[projects]\nroot = " + strconv.Quote(root) + "\n"
	if err := os.WriteFile(v1, []byte(baseCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte(baseCfg+"\n[machine.ash]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, cfgLink); err != nil {
		t.Fatal(err)
	}

	o := dashOf(t, h)
	o.Watch = time.Millisecond
	o.Width, o.Height = 200, 40
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var out liveScreen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}

	done := make(chan error, 1)
	go func() { done <- dash.Run(o) }()

	out.wait(t, "Touches CI on ash")
	// Open detail: before config reload, machine "ash" is unknown so the diff cannot be shown.
	if _, err := keys.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	out.wait(t, `machine "ash": no such environment is built`)

	// Swap the symlink to add [machine.ash] (this machine); without restart, the diff appears.
	swapLink(t, v2, cfgLink)
	out.wait(t, "+name: ci-reloaded-marker")

	if _, err := keys.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("dash did not quit")
	}
}

// Acceptance criteria 2 & 3: a config that stops loading leaves the dashboard working on the last
// good one with the error shown, fixing it clears the error, and a changed program path shows the
// restart line.
func TestDashConfigErrorFixAndProgramSwap(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	repo := dashVault(t)
	if err := os.WriteFile(filepath.Join(repo, "worklog", "items", "a.md"), []byte("---\nstate: TODO\nkind: decision\ntitle: Keep working\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlinked config.
	cfgDir := t.TempDir()
	good := filepath.Join(cfgDir, "good.toml")
	bad := filepath.Join(cfgDir, "bad.toml")
	off := filepath.Join(cfgDir, "off.toml")
	goodBody := "[vault]\nrepo = " + strconv.Quote(repo) + "\n"
	if err := os.WriteFile(good, []byte(goodBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("[vault\nbroken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(off, []byte(goodBody+"[dashboard]\nsurfaces = [\"obsidian\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good, cfgLink); err != nil {
		t.Fatal(err)
	}

	// Symlinked program path.
	binDir := t.TempDir()
	bin1 := filepath.Join(binDir, "v1")
	bin2 := filepath.Join(binDir, "v2")
	exeLink := filepath.Join(binDir, "worklog")
	if err := os.WriteFile(bin1, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin2, []byte("#!/bin/sh\n# v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin1, exeLink); err != nil {
		t.Fatal(err)
	}
	h.exe = exeLink

	o := dashOf(t, h)
	o.Watch = time.Millisecond
	o.Width, o.Height = 200, 30
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var out liveScreen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}

	done := make(chan error, 1)
	go func() { done <- dash.Run(o) }()
	out.wait(t, "Keep working")

	// Break the config: error shown, dashboard keeps working.
	swapLink(t, bad, cfgLink)
	out.wait(t, "config not reloaded:")

	// Turn off terminal surface: rejected on reload, error shown.
	swapLink(t, off, cfgLink)
	out.wait(t, "the terminal surface is off")

	// Fix the config: error clears.
	out.reset()
	swapLink(t, good, cfgLink)
	out.wait(t, "read at ")

	// Swap the binary symlink: restart line appears and process keeps running until q.
	swapLink(t, bin2, exeLink)
	out.wait(t, "restart to run the new version")

	if _, err := keys.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("dash did not quit")
	}
}

// worklog serve reloads changed config before each tool call, keeps the last good config with a
// warning on broken config (clearing once fixed), and warns when its program path changes.
func TestServeReloadsConfigAndWarnsOnStaleProgram(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.wake = nil
	repo := dashVault(t)

	cfgDir := t.TempDir()
	v1 := filepath.Join(cfgDir, "v1.toml")
	v2 := filepath.Join(cfgDir, "v2.toml")
	bad := filepath.Join(cfgDir, "bad.toml")
	base := "[vault]\nrepo = " + strconv.Quote(repo) + "\n"
	if err := os.WriteFile(v1, []byte(base+"[projects.\"acme/one\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte(base+"[projects.\"acme/one\"]\n[projects.\"acme/two\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("[vault\nbroken"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, cfgLink); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	bin1 := filepath.Join(binDir, "v1")
	bin2 := filepath.Join(binDir, "v2")
	exeLink := filepath.Join(binDir, "worklog")
	if err := os.WriteFile(bin1, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin2, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin1, exeLink); err != nil {
		t.Fatal(err)
	}
	h.exe = exeLink

	cfg, _, err := configFlags("serve", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	srv, err := newServeServer(cfg, &errb, h)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	call := func() *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("projects_read: %v %+v", err, res)
		}
		return res
	}

	// Initial call sees acme/one and no warning.
	res := call()
	if len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/one") || strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/two") {
		t.Fatalf("initial: %+v", res.Content)
	}

	// Swap config symlink: server reloads and sees acme/two without restart.
	swapLink(t, v2, cfgLink)
	res = call()
	if len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/two") {
		t.Fatalf("after reload: %+v", res.Content)
	}

	// Break config: keeps acme/two, warns in result and once on stderr.
	swapLink(t, bad, cfgLink)
	res = call()
	if len(res.Content) != 2 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/two") || !strings.Contains(res.Content[1].(*mcp.TextContent).Text, "config not reloaded") {
		t.Fatalf("broken config: %+v", res.Content)
	}
	if !strings.Contains(errb.String(), "config not reloaded") {
		t.Errorf("stderr lacks config warning: %q", errb.String())
	}

	// Fix config: warning clears.
	swapLink(t, v1, cfgLink)
	res = call()
	if len(res.Content) != 1 || strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/two") {
		t.Fatalf("after fix: %+v", res.Content)
	}

	// Swap executable symlink: warns in result and once on stderr.
	errb.Reset()
	swapLink(t, bin2, exeLink)
	res = call()
	if len(res.Content) != 2 || !strings.Contains(res.Content[1].(*mcp.TextContent).Text, "restart to run the new version") {
		t.Fatalf("stale exe: %+v", res.Content)
	}
	_ = call()
	if got := strings.Count(errb.String(), "restart to run the new version"); got != 1 {
		t.Errorf("stderr logged restart warning %d times, want 1: %q", got, errb.String())
	}
}

// invokedPath prefers the resolved arg0 symlink over a resolved /proc/self/exe target when both
// refer to the same file, so Linux symlink swaps are detected just like macOS.
func TestInvokedPathPrefersArg0Symlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target1 := filepath.Join(dir, "store-v1")
	target2 := filepath.Join(dir, "store-v2")
	link := filepath.Join(dir, "worklog")
	if err := os.WriteFile(target1, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target2, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target1, link); err != nil {
		t.Fatal(err)
	}

	h := testHost(t)
	h.exe = target1 // as /proc/self/exe on Linux
	h.arg0 = "worklog"
	h.lookPath = func(name string) (string, error) {
		if name == "worklog" {
			return link, nil
		}
		return "", exec.ErrNotFound
	}
	got := invokedPath(h)
	if got != link {
		t.Fatalf("invokedPath=%q, want %q", got, link)
	}
	pw := config.NewProgramWatch(got)
	swapLink(t, target2, link)
	if !pw.Changed() {
		t.Fatal("symlink swap not detected through invokedPath")
	}
}

// A failed reload caused outside the config file (here a checkout lacking .jj for
// sandbox_checkout = "workspace") is retried after dash.PollEvery even with an unchanged file
// digest, and clears once the checkout is fixed.
func TestReloadRetriesExternalFailureFixedOutsideFile(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	h.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	repo := dashVault(t)
	proj := filepath.Join(t.TempDir(), "web")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}

	cfgPath := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	base := "[vault]\nrepo = " + strconv.Quote(repo) + "\n"
	if err := os.WriteFile(cfgPath, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}

	// Set up both dash reloader and serve server against the same config file.
	dashCfg, _, err := configFlags("dash", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	reload := dashReloader(dashCfg, h, dashSnapshot(dashCfg, h))

	serveCfg, _, err := configFlags("serve", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	srv, err := newServeServer(serveCfg, &errb, h)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// Update config to require a jj workspace checkout that has no .jj yet.
	withProj := base + "[projects.\"acme/web\"]\npath = " + strconv.Quote(proj) + "\nsandbox_checkout = \"workspace\"\n"
	if err := os.WriteFile(cfgPath, []byte(withProj), 0o600); err != nil {
		t.Fatal(err)
	}

	// First check fails on both dash and serve.
	if _, changed, err := reload(); err == nil || changed {
		t.Fatalf("dash initial bad checkout: changed=%v err=%v", changed, err)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 2 || !strings.Contains(res.Content[1].(*mcp.TextContent).Text, "config not reloaded") {
		t.Fatalf("serve initial bad checkout: err=%v res=%+v", err, res)
	}

	// Fix the checkout on disk WITHOUT modifying the config file.
	if err := os.Mkdir(filepath.Join(proj, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Before dash.PollEvery elapses, unchanged file is not retried yet.
	advance(dash.PollEvery - time.Second)
	if _, changed, err := reload(); err == nil || changed {
		t.Fatalf("dash retried too early: changed=%v err=%v", changed, err)
	}

	// Once dash.PollEvery elapses, both retry with unchanged digest and succeed.
	advance(time.Second)
	if _, changed, err := reload(); err != nil || !changed {
		t.Fatalf("dash retry after PollEvery: changed=%v err=%v", changed, err)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/web") {
		t.Fatalf("serve retry after PollEvery: err=%v res=%+v", err, res)
	}
}

// If the default config file vanishes (deleted or dangling symlink), both worklog dash (even with
// --vault set) and worklog serve treat it as a load failure and keep the last good config, rather
// than silently falling back to built-in defaults; restoring the file clears the error.
func TestMissingDefaultConfigIsLoadFailure(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.wake = nil
	repo := dashVault(t)

	cfgDir := t.TempDir()
	good := filepath.Join(cfgDir, "good.toml")
	goodBody := "[vault]\nrepo = " + strconv.Quote(repo) + "\n[machine.ash]\n[projects.\"acme/one\"]\n"
	if err := os.WriteFile(good, []byte(goodBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good, cfgLink); err != nil {
		t.Fatal(err)
	}

	// dash with --vault set: previously, a vanishing default config would still have Vault.Repo
	// from --vault and silently succeed with built-in defaults (dropping [machine.ash]).
	dashCfg, _, err := configFlags("dash", []string{"--vault", repo}, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	dashReload := dashReloader(dashCfg, h, dashSnapshot(dashCfg, h))

	// serve against the same default config.
	serveCfg, _, err := configFlags("serve", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	srv, err := newServeServer(serveCfg, &errb, h)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// Delete the default config symlink: both must report a reload error and keep the good config.
	if err := os.Remove(cfgLink); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := dashReload(); err == nil || changed {
		t.Fatalf("dash after delete: changed=%v err=%v, want error", changed, err)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 2 ||
		!strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/one") ||
		!strings.Contains(res.Content[1].(*mcp.TextContent).Text, "config not reloaded") {
		t.Fatalf("serve after delete: err=%v res=%+v", err, res)
	}

	// Restore the symlink: both recover cleanly.
	if err := os.Symlink(good, cfgLink); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := dashReload(); err != nil || !changed {
		t.Fatalf("dash after restore: changed=%v err=%v", changed, err)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/one") {
		t.Fatalf("serve after restore: err=%v res=%+v", err, res)
	}

	// Dangling symlink (missing target during a swap) is also a load failure.
	swapLink(t, filepath.Join(cfgDir, "missing.toml"), cfgLink)
	if _, changed, err := dashReload(); err == nil || changed {
		t.Fatalf("dash after dangling symlink: changed=%v err=%v, want error", changed, err)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 2 ||
		!strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/one") ||
		!strings.Contains(res.Content[1].(*mcp.TextContent).Text, "config not reloaded") {
		t.Fatalf("serve after dangling symlink: err=%v res=%+v", err, res)
	}
}

// A config swap that happens between config.Load reading the file and constructing the reloader /
// MCP server (e.g. during verifyPrivate or deps) is still noticed on the first check.
func TestWatchCatchesSwapDuringStartup(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.wake = nil
	repo := dashVault(t)

	cfgDir := t.TempDir()
	v1 := filepath.Join(cfgDir, "v1.toml")
	v2 := filepath.Join(cfgDir, "v2.toml")
	base := "[vault]\nrepo = " + strconv.Quote(repo) + "\n"
	if err := os.WriteFile(v1, []byte(base+"[projects.\"acme/one\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte(base+"[projects.\"acme/two\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, cfgLink); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := configFlags("serve", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	// Swap BEFORE constructing dashReloader and newServeServer.
	swapLink(t, v2, cfgLink)

	reload := dashReloader(cfg, h, dashSnapshot(cfg, h))
	if _, changed, err := reload(); err != nil || !changed {
		t.Fatalf("dashReloader missed startup swap: changed=%v err=%v", changed, err)
	}

	srv, err := newServeServer(cfg, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "acme/two") {
		t.Fatalf("serve missed startup swap: err=%v res=%+v", err, res)
	}
}

// A reloaded config whose private remote is missing from the checkout surfaces verifyPrivate's
// finding (cfg.Projects.PrivateOff) on the dashboard screen instead of discarding it, and clears it
// once the config no longer has that finding.
func TestDashReloadSurfacesPrivateOffWarning(t *testing.T) {
	t.Parallel()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}

	h := testHost(t)
	h.lookPath = func(name string) (string, error) {
		if name == "git" {
			return gitPath, nil
		}
		return "", exec.ErrNotFound
	}

	root := t.TempDir()
	proj := filepath.Join(root, "acme", "web")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, proj, "init", "-b", "main")
	gitRun(t, proj, "remote", "add", "origin", "https://example.com/acme/web.git")

	repo := dashVault(t)
	if err := os.WriteFile(filepath.Join(repo, "worklog", "items", "a.md"), []byte("---\nstate: TODO\nkind: decision\ntitle: Private check\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgDir := t.TempDir()
	v1 := filepath.Join(cfgDir, "v1.toml")
	v2 := filepath.Join(cfgDir, "v2.toml")
	base := "[vault]\nrepo = " + strconv.Quote(repo) + "\n[projects]\nroot = " + strconv.Quote(root) + "\n"
	if err := os.WriteFile(v1, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte(base+"[projects.\"acme/web\".private]\nremote = \"priv\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLink := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(cfgLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, cfgLink); err != nil {
		t.Fatal(err)
	}

	o := dashOf(t, h)
	o.Watch = time.Millisecond
	o.Width, o.Height = 200, 30
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var out liveScreen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}

	done := make(chan error, 1)
	go func() { done <- dash.Run(o) }()
	out.wait(t, "Private check")

	// Swap to config with missing private remote: warning appears on screen.
	swapLink(t, v2, cfgLink)
	out.wait(t, "acme/web:")

	// Swap back to clean config: warning clears and read timestamp returns.
	out.reset()
	swapLink(t, v1, cfgLink)
	out.wait(t, "read at ")

	if _, err := keys.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("dash did not quit")
	}
}
