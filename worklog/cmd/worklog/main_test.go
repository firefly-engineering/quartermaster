package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster"
	"github.com/firefly-engineering/quartermaster/docs"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// TestDeps hands the tools jj, git, gh and rex as found on PATH, each run with the environment.
func TestDeps(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{"A=1"}
	bin := t.TempDir()
	for _, name := range []string{"jj", "git", "gh", "rex"} {
		if err := exectest.WriteScript(filepath.Join(bin, name), "echo "+name+" \"$A\"\n"); err != nil {
			t.Fatal(err)
		}
	}
	h.lookPath = func(name string) (string, error) { return filepath.Join(bin, name), nil }
	d := deps(config.Config{}, h)
	for name, x := range map[string]hosttools.Exec{
		"jj": d.Host.JJ, "git": d.Host.Git, "gh": d.Host.GH,
		"rex": func(ctx context.Context, _ string, args ...string) ([]byte, error) {
			return d.Host.Rex.Run(ctx, args...)
		},
	} {
		if out, err := x(t.Context(), ""); err != nil || string(out) != name+" 1\n" {
			t.Errorf("%s: %q, %v", name, out, err)
		}
	}
	if len(d.Host.Env) != 1 {
		t.Errorf("env %v", d.Host.Env)
	}
	// The state directory's base, ~/.local/state with no XDG_STATE_HOME, holds the sandbox's state
	// and the publisher's repositories side by side.
	state := filepath.Join(h.home, ".local", "state", "quartermaster", "worklog")
	reviewed := func(d tools.Deps) string {
		b, err := d.Environment.Collect(environment.Placed{Checkout: environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws"}}).File(t.Context(), environment.Recommendations, 9)
		if err != nil {
			return err.Error()
		}
		return string(b)
	}
	review := filepath.Join(sandbox.ReviewDir(filepath.Join(state, "sandbox"), "o/r", "issue-1"), publish.RecommendationsFile)
	if err := os.MkdirAll(filepath.Dir(review), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(review, []byte("reviewed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d.StateDir != state || reviewed(d) != "reviewed" || d.PublisherDir != filepath.Join(state, "publisher") || d.TempDir != h.tmp {
		t.Errorf("state %q, reviewer's file %q, publisher %q, tmp %q (want %q)", d.StateDir, reviewed(d), d.PublisherDir, d.TempDir, h.tmp)
	}
	h.home = ""
	h.tmp = ""
	if d := deps(config.Config{}, h); d.StateDir != "" || reviewed(d) != environment.ErrNoReviewer.Error() || d.PublisherDir != "" || d.TempDir != "" {
		t.Errorf("with no home: state %q, reviewer's file %q, publisher %q, tmp %q", d.StateDir, reviewed(d), d.PublisherDir, d.TempDir)
	}
}

func TestVersion(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, &out, &errb, testHost(t)); code != 0 || out.String() != version+"\n" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run(nil, &out, &errb, testHost(t)); code != 2 || errb.Len() == 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
}

func TestSendUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"send"}, {"send", "/vault", "2026-10-16"}, {"send", "/v", "2026-10-16", "a", "b"}, {"send", "--bogus", "/v", "2026-10-16", "a"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "send [--config <file>] [--vault <repo>] <vault> <date> <record-id>") {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestSendFlagsAndTabs: `send --config <other>` acts by that config, flags stop at the first
// positional argument, and review and ritual tabs carry the flags given and carry none
// when none were given.
func TestSendFlagsAndTabs(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.exe = "/bin/worklog"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "r")
		s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"})
		s.Focused = "w1/p1"
	})
	h.lookPath = func(name string) (string, error) {
		if name == "rex" {
			return rx.Bin, nil
		}
		return "", errors.New("not found")
	}

	defRepo := t.TempDir()
	otherRepo := t.TempDir()
	overRepo := filepath.Join(h.cwd, "over-repo")
	defVault := filepath.Join(defRepo, "worklog")
	otherVault := filepath.Join(otherRepo, "notes")
	overVault := filepath.Join(overRepo, "notes")

	writeItems := func(vault string) {
		t.Helper()
		dir := filepath.Join(vault, "items")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"rv.md":            "---\nstate: IN_REVIEW\nkind: issue\ntitle: rv\nrepo: o/r\npr: https://github.com/o/r/pull/1\n---\n",
			"ritual-gcloud.md": "---\nstate: TODO\nkind: ritual\ntitle: gcloud\n---\n",
			"r-7.md":           "---\nstate: WAITING\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#7\nws: /ws/x\nphase: refused\ngate: deny\nsummary: 'publish refused: deny: a'\n---\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeItems(defVault)
	writeItems(otherVault)
	writeItems(overVault)

	common := "\n[projects.\"o/r\"]\npath = \"/src/r\"\n[[rituals]]\nname = \"gcloud\"\nscope = \"global\"\ncheck = [\"true\"]\naction = [\"gcloud\", \"auth\"]\n"
	defCfg := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(defCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defCfg, []byte("[vault]\nrepo = "+strconv.Quote(defRepo)+common), 0o644); err != nil {
		t.Fatal(err)
	}
	otherCfg := filepath.Join(h.cwd, "other.toml")
	if err := os.WriteFile(otherCfg, []byte("[vault]\nrepo = "+strconv.Quote(otherRepo)+"\ndir = \"notes\""+common), 0o644); err != nil {
		t.Fatal(err)
	}

	call := func(args ...string) (writes, stdout string, code int, stderr string) {
		t.Helper()
		rx.ClearCalls()
		var out, errb bytes.Buffer
		code = run(args, &out, &errb, h)
		return rx.Writes(), out.String(), code, errb.String()
	}

	// send --config <other> acts by that config (whose vault.dir is "notes") and passes --config to tabs.
	if w, out, code, errb := call("send", "--config", "other.toml", otherVault, "2026-10-16", "rv"); code != 0 ||
		w != "window run w1 review rv /src/r /bin/worklog review --config "+otherCfg+" --date 2026-10-16 rv\n" ||
		strings.Contains(out, "warning:") {
		t.Errorf("send --config review: code %d, stdout %q, stderr %q, writes:\n%s", code, out, errb, w)
	}
	// send with --config and --vault passes both (resolved to absolute paths) to review and ritual tabs.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"review with flags", []string{"send", "--config", "other.toml", "--vault", "over-repo", overVault, "2026-10-16", "rv"},
			"window run w1 review rv /src/r /bin/worklog review --config " + otherCfg + " --vault " + overRepo + " --date 2026-10-16 rv\n"},
		{"ritual via send with flags", []string{"send", "--config", "other.toml", "--vault", "over-repo", overVault, "2026-10-16", "ritual-gcloud"},
			"window run w1 ritual gcloud " + h.home + " /bin/worklog ritual --config " + otherCfg + " --vault " + overRepo + " --run --date 2026-10-16 gcloud\n"},
		{"review of a run with flags", []string{"send", "--config", "other.toml", "--vault", "over-repo", overVault, "2026-10-16", "r-7"},
			"window once w1 review r-7 /src/r /bin/worklog review --config " + otherCfg + " --vault " + overRepo + " --hold --date 2026-10-16 r-7\n"},
		{"ritual verb with flags", []string{"ritual", "--config", "other.toml", "--vault", "over-repo", "gcloud"},
			"window run w1 ritual gcloud " + h.home + " /bin/worklog ritual --config " + otherCfg + " --vault " + overRepo + " --run gcloud\n"},
		{"review without flags", []string{"send", defVault, "2026-10-16", "rv"},
			"window run w1 review rv /src/r /bin/worklog review --date 2026-10-16 rv\n"},
		{"ritual via send without flags", []string{"send", defVault, "2026-10-16", "ritual-gcloud"},
			"window run w1 ritual gcloud " + h.home + " /bin/worklog ritual --run --date 2026-10-16 gcloud\n"},
		{"review of a run without flags", []string{"send", defVault, "2026-10-16", "r-7"},
			"window once w1 review r-7 /src/r /bin/worklog review --hold --date 2026-10-16 r-7\n"},
		{"ritual verb without flags", []string{"ritual", "gcloud"},
			"window run w1 ritual gcloud " + h.home + " /bin/worklog ritual --run gcloud\n"},
	} {
		if w, out, code, errb := call(tc.args...); code != 0 || w != tc.want || strings.Contains(out, "warning:") {
			t.Errorf("%s: code %d, stdout %q, stderr %q\nwrites:\n%s\nwant:\n%s", tc.name, code, out, errb, w, tc.want)
		}
	}

	// A flag-like value after the first positional argument is not read as a flag.
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"-config as id", []string{"send", defVault, "2026-10-16", "-config"}, 1, `not a record id: "-config"`},
		{"--config as id", []string{"send", defVault, "2026-10-16", "--config"}, 1, `not a record id: ""`},
		{"--vault= as id", []string{"send", defVault, "2026-10-16", "--vault=" + otherRepo}, 1, `not a record id: ""`},
		{"--config as date", []string{"send", defVault, "--config", otherCfg}, 1, `not a date: "--config"`},
		{"--vault= as date", []string{"send", otherVault, "--vault=" + otherRepo, "rv"}, 1, `not a date: "--vault=`},
		{"extra --config after vault", []string{"send", otherVault, "--config", otherCfg, "2026-10-16", "rv"}, 2, "usage:"},
		{"-vault after --config and positional", []string{"send", "--config", "other.toml", otherVault, "2026-10-16", "-vault"}, 1, `not a record id: "-vault"`},
	} {
		if w, _, code, errb := call(tc.args...); code != tc.wantCode || !strings.Contains(errb, tc.wantErr) || w != "" {
			t.Errorf("%s: code %d (want %d), stderr %q (want %q), writes %q", tc.name, code, tc.wantCode, errb, tc.wantErr, w)
		}
	}
}

// TestSendClosingFlags: prompting an unsandboxed session steers to `<exe> note` only when
// --config or --vault targets a vault other than the default config's, leaves prompts unchanged
// when no flags are given or when the vault matches the default (as plain `worklog dash` passes
// --vault), prints no cross-vault warning, and shell-quotes paths as needed.
func TestSendClosingFlags(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.exe = "/bin/worklog"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "r")
		s.Agent(rex.Agent{Kind: "claude", Name: "r-claude-default", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/r", Status: rex.Idle})
	})
	h.lookPath = func(name string) (string, error) {
		if name == "rex" {
			return rx.Bin, nil
		}
		return "", errors.New("not found")
	}

	defRepo := t.TempDir()
	otherRepo := filepath.Join(h.cwd, "other-repo")
	spaceRepo := filepath.Join(h.cwd, "my vault")
	defVault := filepath.Join(defRepo, "worklog")
	otherVault := filepath.Join(otherRepo, "worklog")
	spaceVault := filepath.Join(spaceRepo, "worklog")
	for _, v := range []string{defVault, otherVault, spaceVault} {
		dir := filepath.Join(v, "items")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "r-1.md"), []byte("---\nstate: TODO\nkind: issue\ntitle: t\nrepo: o/r\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	proj := "\n[projects.\"o/r\"]\npath = \"/src/r\"\n"
	defCfg := defaultConfigPath(h.getenv, h.home)
	if err := os.MkdirAll(filepath.Dir(defCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defCfg, []byte("[vault]\nrepo = "+strconv.Quote(defRepo)+proj), 0o644); err != nil {
		t.Fatal(err)
	}
	sameCfg := filepath.Join(h.cwd, "same.toml")
	if err := os.WriteFile(sameCfg, []byte("[vault]\nrepo = "+strconv.Quote(defRepo)+proj), 0o644); err != nil {
		t.Fatal(err)
	}
	otherCfg := filepath.Join(h.cwd, "other.toml")
	if err := os.WriteFile(otherCfg, []byte("[vault]\nrepo = "+strconv.Quote(otherRepo)+proj), 0o644); err != nil {
		t.Fatal(err)
	}
	spaceCfg := filepath.Join(h.cwd, "my config.toml")
	if err := os.WriteFile(spaceCfg, []byte("[vault]\nrepo = "+strconv.Quote(spaceRepo)+proj), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		exe       string
		args      []string
		wantNote  string
		wantNoCmd bool
	}{
		{"no flags on default vault", "/bin/worklog", []string{"send", defVault, "2026-10-16", "r-1"}, "", true},
		{"--vault matching default (plain dash)", "/bin/worklog", []string{"send", "--vault", defRepo, defVault, "2026-10-16", "r-1"}, "", true},
		{"--config matching default vault", "/bin/worklog", []string{"send", "--config", "same.toml", defVault, "2026-10-16", "r-1"}, "", true},
		{"relative --vault on another vault", "/bin/worklog", []string{"send", "--vault", "other-repo", otherVault, "2026-10-16", "r-1"},
			"`/bin/worklog note --vault " + otherRepo + "`", false},
		{"relative --config on another vault", "/bin/worklog", []string{"send", "--config", "other.toml", otherVault, "2026-10-16", "r-1"},
			"`/bin/worklog note --config " + otherCfg + "`", false},
		{"--config and --vault with spaces", "/my bin/worklog", []string{"send", "--config", "my config.toml", "--vault", "my vault", spaceVault, "2026-10-16", "r-1"},
			"`'/my bin/worklog' note --config '" + spaceCfg + "' --vault '" + spaceRepo + "'`", false},
		{"unknown exe falls back to worklog", "", []string{"send", "--vault", "other-repo", otherVault, "2026-10-16", "r-1"},
			"`worklog note --vault " + otherRepo + "`", false},
	} {
		rx.ClearCalls()
		hh := h
		hh.exe = tc.exe
		var out, errb bytes.Buffer
		if code := run(tc.args, &out, &errb, hh); code != 0 {
			t.Fatalf("%s: code %d, stderr %q", tc.name, code, errb.String())
		}
		if strings.Contains(out.String(), "warning:") {
			t.Errorf("%s: unexpected warning in stdout:\n%s", tc.name, out.String())
		}
		w := rx.Writes()
		if tc.wantNoCmd {
			if strings.Contains(w, "worklog note") {
				t.Errorf("%s: unexpected worklog note in prompt:\n%s", tc.name, w)
			}
		} else if !strings.Contains(w, tc.wantNote) {
			t.Errorf("%s: prompt lacks %s:\n%s", tc.name, tc.wantNote, w)
		}
	}

	// Plain `worklog dash` (no flags) always passes --vault for the repo it loaded, which matches
	// the default config's vault and must not steer the session away from the MCP tools; `dash`
	// on another vault does steer.
	for _, tc := range []struct {
		name      string
		dashArgs  []string
		wantNote  string
		wantNoCmd bool
	}{
		{"plain dash on default vault", nil, "", true},
		{"dash with --vault on another vault", []string{"--vault", "other-repo"}, "`/bin/worklog note --vault " + otherRepo + "`", false},
	} {
		o := dashOf(t, h, tc.dashArgs...)
		args, err := viewmodel.Action{Verb: viewmodel.VerbDiscuss, ID: "r-1"}.Command(o.Vault, o.Flags, "2026-10-16", "")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		rx.ClearCalls()
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, h); code != 0 {
			t.Fatalf("%s: code %d, stderr %q", tc.name, code, errb.String())
		}
		w := rx.Writes()
		if tc.wantNoCmd {
			if strings.Contains(w, "worklog note") {
				t.Errorf("%s: unexpected worklog note in prompt:\n%s", tc.name, w)
			}
		} else if !strings.Contains(w, tc.wantNote) {
			t.Errorf("%s: prompt lacks %s:\n%s", tc.name, tc.wantNote, w)
		}
	}

	// Without a default config, --config still steers.
	if err := os.Remove(defCfg); err != nil {
		t.Fatal(err)
	}
	rx.ClearCalls()
	var out, errb bytes.Buffer
	if code := run([]string{"send", "--config", "other.toml", otherVault, "2026-10-16", "r-1"}, &out, &errb, h); code != 0 {
		t.Fatalf("no default config: code %d, stderr %q", code, errb.String())
	}
	if want := "`/bin/worklog note --config " + otherCfg + "`"; !strings.Contains(rx.Writes(), want) {
		t.Errorf("no default config: prompt lacks %s:\n%s", want, rx.Writes())
	}
}

func TestSendNoRex(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	repo := t.TempDir()
	vault := filepath.Join(repo, "worklog")
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("[vault]\nrepo = "+strconv.Quote(repo)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	// The inputs are validated before rex is needed.
	code := send([]string{vault, "2026-10-16", "x;rm"}, &out, &errb, h)
	if code != 1 || errb.String() != "worklog send: not a record id: \"x;rm\"\n" {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	rec := "---\nstate: TODO\nkind: send\ntitle: Go\n---\n\n> [!prompt]- Prompt\n> ```herdr-prompt id=a to=t\n> go\n> ```\n"
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "items", "a.md"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	code = send([]string{vault, "2026-10-16", "a"}, &out, &errb, h)
	if code != 1 || errb.String() != "worklog send: rex not found on PATH\n" {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	// The vault the button names must be the configured one, where the send records its pane.
	errb.Reset()
	code = send([]string{t.TempDir(), "2026-10-16", "a"}, &out, &errb, h)
	if code != 1 || !strings.Contains(errb.String(), "is not the configured one") {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
}

func TestDefaultConfigPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, xdg, home, want string
	}{
		{"XDG_CONFIG_HOME wins", "/xdg", "/home/u", "/xdg/quartermaster/worklog.toml"},
		{"unset falls back to ~/.config", "", "/home/u", "/home/u/.config/quartermaster/worklog.toml"},
		{"a relative XDG_CONFIG_HOME is ignored", "rel", "/home/u", "/home/u/.config/quartermaster/worklog.toml"},
		{"no home and no XDG_CONFIG_HOME gives no path", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			getenv := func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return tt.xdg
				}
				return ""
			}
			if got := defaultConfigPath(getenv, tt.home); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCacheDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, xdg, home, want string
	}{
		{"XDG_CACHE_HOME wins", "/xdg", "/home/u", "/xdg/quartermaster/worklog"},
		{"unset falls back to ~/.cache", "", "/home/u", "/home/u/.cache/quartermaster/worklog"},
		{"a relative XDG_CACHE_HOME is ignored", "rel", "/home/u", "/home/u/.cache/quartermaster/worklog"},
		{"no home and no XDG_CACHE_HOME gives no path", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			getenv := func(k string) string {
				if k == "XDG_CACHE_HOME" {
					return tt.xdg
				}
				return ""
			}
			if got := cacheDir(getenv, tt.home); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSkillEmbedded(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"worklog/SKILL.md", "worklog/template.md"} {
		if b, err := fs.ReadFile(skills.Worklog, name); err != nil || len(b) == 0 {
			t.Fatalf("%s: %v (%d bytes)", name, err, len(b))
		}
	}
}

func TestServeTakesNoArguments(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run([]string{"serve", "extra"}, &out, &errb, testHost(t)); code != 2 || errb.Len() == 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
}

// testHost stands in for the process: no environment, a temp home and cwd, a stopped clock and
// no tools on PATH.
func testHost(t *testing.T) host {
	t.Helper()
	return host{
		getenv:   func(string) string { return "" },
		home:     t.TempDir(),
		cwd:      t.TempDir(),
		tmp:      t.TempDir(),
		lookPath: func(string) (string, error) { return "", errors.New("not found") },
		now:      func() time.Time { return time.Date(2026, 10, 19, 8, 30, 0, 0, time.UTC) },
	}
}

// TestNoteOpenRead opens and reads a note through `note`, with the vault from a relative
// --vault resolved against the cwd.
func TestNoteOpenRead(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	if err := os.MkdirAll(filepath.Join(h.cwd, "repo", "worklog"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"note", "--vault", "repo", "open"}, &out, &errb, h); code != 0 {
		t.Fatalf("open: code %d, stderr %q", code, errb.String())
	}
	var opened struct{ Path, Date string }
	if err := json.Unmarshal(out.Bytes(), &opened); err != nil ||
		opened.Path != filepath.Join(h.cwd, "repo", "worklog", "2026-10-19.md") || opened.Date != "2026-10-19" {
		t.Fatalf("open: %v %s", err, out.String())
	}
	out.Reset()
	if code := run([]string{"note", "--vault", "repo", "read", `{"date":"2026-10-19"}`}, &out, &errb, h); code != 0 {
		t.Fatalf("read: code %d, stderr %q", code, errb.String())
	}
	if !strings.Contains(out.String(), `"date": "2026-10-19"`) {
		t.Fatalf("read: %s", out.String())
	}
	errb.Reset()
	if code := run([]string{"note", "--vault", "repo", "read", `{"date":"2026-10-18"}`}, &out, &errb, h); code != 1 ||
		!strings.Contains(errb.String(), "worklog note read: ") {
		t.Fatalf("read of a missing note: code %d, stderr %q", code, errb.String())
	}
}

// TestNoteConfig reads the vault from the default config file, under the host's home.
func TestNoteConfig(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("[vault]\nrepo = \""+repo+"\"\ndir = \"notes\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"note", "open"}, &out, &errb, h); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "notes", "2026-10-19.md")); err != nil {
		t.Fatal(err)
	}
}

func TestNoteUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"note"}, {"note", "close"}, {"note", "--bogus", "read"}, {"note", "read", "{}", "x"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "note [--config <file>]") {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestNoteHelp prints help with no vault configured and a --config that does not exist, and
// points an unknown input field at it.
func TestNoteHelp(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"note", "--help"}, []string{"\n  open: ", "\n  transition: "}},
		{[]string{"note", "transition", "--help"}, []string{"\n  item (string, required): ", "\n  to (string, required): ", "\n  summary (string, optional): "}},
		{[]string{"note", "--config", "missing.toml", "item", "-h"}, []string{"\n  prompt (object, optional): ", "\n    to ("}},
	} {
		var out, errb bytes.Buffer
		if code := run(c.args, &out, &errb, testHost(t)); code != 0 {
			t.Fatalf("%q: code %d, stderr %q", c.args, code, errb.String())
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%q: no %q in %s", c.args, w, out.String())
			}
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"note", "close", "--help"}, &out, &errb, testHost(t)); code != 2 {
		t.Fatalf("help of an unknown verb: code %d", code)
	}
	errb.Reset()
	want := "worklog note transition: item_transition: input: json: unknown field \"id\"\nsee worklog note transition --help\n"
	if code := run([]string{"note", "transition", `{"id":"x"}`}, &out, &errb, testHost(t)); code != 1 || errb.String() != want {
		t.Fatalf("unknown field: code %d, stderr %q", code, errb.String())
	}
}

// TestBadConfig fails on a --config that does not exist, resolved against the cwd.
func TestBadConfig(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	for _, args := range [][]string{{"serve", "--config", "missing.toml"}, {"note", "--config", "missing.toml", "read"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), filepath.Join(h.cwd, "missing.toml")) {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

func TestNoteNoVault(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run([]string{"note", "read"}, &out, &errb, testHost(t)); code != 1 || !strings.Contains(errb.String(), "vault.repo is not set") {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
}

func TestJumpUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"jump"}, {"jump", "a", "b"}, {"jump", "--back", "a"}, {"jump", "--bogus", "a"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "worklog jump") {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestJumpNoRex says so when rex is not on PATH, for a pane id and for --back.
func TestJumpNoRex(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"jump", "w1/p1"}, {"jump", "--back"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 1 || !strings.Contains(errb.String(), "rex not found") {
			t.Fatalf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestLinearKeys runs a workspace's api_key_command once, however often its key is asked
// for, and names the workspace when the command fails.
func TestLinearKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := exectest.WriteScript(p, body); err != nil {
			t.Fatal(err)
		}
		return p
	}
	runs := filepath.Join(dir, "runs")
	h := testHost(t)
	h.lookPath = func(name string) (string, error) {
		if name == "absent" {
			return "", errors.New("not found")
		}
		return name, nil
	}
	cfg := config.Config{Linear: map[string]config.Linear{
		"acme":   {APIKeyCommand: []string{script("key", `echo run >> "$1"; echo lin_api_k`), runs}},
		"broken": {APIKeyCommand: []string{script("fail", "echo lin_api_leak; echo signed out >&2; exit 3")}},
		"gone":   {APIKeyCommand: []string{"absent"}},
	}}
	keys := linearKeys(cfg, h)

	if b, err := os.ReadFile(runs); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ran before a key was asked for: %q, %v", b, err)
	}
	for range 2 {
		if k, err := keys["acme"](t.Context()); k != "lin_api_k" || err != nil {
			t.Errorf("key %q, %v", k, err)
		}
	}
	if b, _ := os.ReadFile(runs); string(b) != "run\n" {
		t.Errorf("runs %q, want one", b)
	}

	_, err := keys["broken"](t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "linear.broken.api_key_command ") ||
		!strings.HasSuffix(err.Error(), "exited non-zero: signed out") {
		t.Errorf("failing command: %v", err)
	}
	if _, err := keys["gone"](t.Context()); err == nil || err.Error() != "linear.gone.api_key_command: not found" {
		t.Errorf("missing command: %v", err)
	}
}

// script writes an executable shell script into dir and returns its path.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := exectest.WriteScript(p, body); err != nil {
		t.Fatal(err)
	}
	return p
}

// privateHost is a host whose config has the project o/r with a private tracker on remote priv,
// checked out at the returned path, and a fake git that gives origin and priv the URLs given.
func privateHost(t *testing.T, originURL, privURL string) (h host, checkout string) {
	t.Helper()
	return privateHostRemotes(t, originURL, privURL, "origin priv")
}

// privateHostRemotes is privateHost with a checkout whose remotes are the names in remotes.
func privateHostRemotes(t *testing.T, originURL, privURL, remotes string) (h host, checkout string) {
	t.Helper()
	h = testHost(t)
	repo, bin := t.TempDir(), t.TempDir()
	checkout = t.TempDir()
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Join(repo, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[vault]\nrepo = \"" + repo + "\"\ndir = \"notes\"\n[projects.\"o/r\"]\npath = \"" + checkout + "\"\nprivate = { remote = \"priv\" }\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git := script(t, bin, "git", `case "$*" in
  "-C `+checkout+` remote") for r in `+remotes+`; do echo $r; done ;;
  "-C `+checkout+` remote get-url origin") echo '`+originURL+`' ;;
  "-C `+checkout+` remote get-url priv") echo '`+privURL+`' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	bw := script(t, bin, "bw", `echo "$(pwd) $*" >> `+filepath.Join(bin, "calls")+`
case "$1" in sync) exit 0 ;; ready) echo '[]' ;; esac
`)
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "git":
			return git, nil
		case "bw":
			return bw, nil
		}
		return "", errors.New("not found")
	}
	return h, checkout
}

// TestPrivateRemoteURL refuses, once the config is loaded, a private remote with origin's URL.
func TestPrivateRemoteURL(t *testing.T) {
	t.Parallel()
	h, _ := privateHost(t, "git@h:o/r.git", "git@h:o/r.git")
	var out, errb bytes.Buffer
	if code := run([]string{"note", "open"}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), `projects."o/r".private`) ||
		!strings.Contains(errb.String(), "origin's URL") {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	h, _ = privateHost(t, "git@h:o/r.git", "git@h:o/r-private.git")
	out.Reset()
	errb.Reset()
	if code := run([]string{"note", "open"}, &out, &errb, h); code != 0 {
		t.Fatalf("distinct URLs: code %d, stderr %q", code, errb.String())
	}
}

// TestBeadworkWiring builds the private tracker over bw run in the project's checkout, syncing
// around a read; a project with none gets no tracker.
func TestBeadworkWiring(t *testing.T) {
	t.Parallel()
	h, checkout := privateHost(t, "a", "b")
	cfg, _, err := configFlags("note", nil, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	d := deps(cfg, h)
	if d.Beadwork == nil {
		t.Fatal("no beadwork tracker for a project with a private remote")
	}
	if _, err := d.Beadwork.Ready(t.Context(), "o/r", tracker.Filter{}); err != nil {
		t.Fatal(err)
	}
	if w := d.Beadwork.Warnings(); len(w) != 0 {
		t.Errorf("warnings %v", w)
	}
	if _, err := d.Beadwork.Ready(t.Context(), "o/other", tracker.Filter{}); err == nil || !strings.Contains(err.Error(), "no private tracker") {
		t.Errorf("a project with none: %v", err)
	}
	bwPath, _ := h.lookPath("bw")
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(bwPath), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.EvalSymlinks(checkout)
	if got, want := strings.Fields(string(calls)), []string{wd, "sync", wd, "ready", "--json"}; !slices.Equal(got, want) {
		t.Errorf("bw calls %q, want %q", got, want)
	}
	if deps(config.Config{}, h).Beadwork != nil {
		t.Error("a beadwork tracker with no private project")
	}
}

// TestPrivateRemoteMissing turns a project's private tracker off, with a warning, when its
// remote is not one of the checkout's: the command still runs, and no tracker is built for it.
func TestPrivateRemoteMissing(t *testing.T) {
	t.Parallel()
	h, checkout := privateHostRemotes(t, "git@h:o/r.git", "git@h:o/r-private.git", "origin")
	var out, errb bytes.Buffer
	if code := run([]string{"note", "open"}, &out, &errb, h); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	want := `o/r: private remote "priv" does not exist in ` + checkout + `, so its private tracker is off`
	if !strings.Contains(errb.String(), want) {
		t.Errorf("stderr %q, want %q", errb.String(), want)
	}
	cfg, _, err := configFlags("note", nil, &errb, h)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Projects.Repos["o/r"].Private != nil || cfg.Projects.PrivateOff["o/r"] != want[len("o/r: "):] {
		t.Errorf("projects = %+v", cfg.Projects)
	}
	if d := deps(cfg, h); d.Beadwork != nil {
		t.Error("a beadwork tracker for a project whose private tracker is off")
	}
}

// TestRitualRunner runs a check directly: exit 0 is nil, a non-zero exit carries standard error as
// an ExitError, and a program PATH lacks never starts.
func TestRitualRunner(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{}
	h.lookPath = func(name string) (string, error) {
		if name == "missing" {
			return "", errors.New("not found")
		}
		return "/bin/sh", nil
	}
	run := ritualRunner(h)
	if err := run(t.Context(), []string{"sh", "-c", "echo out; exit 0"}); err != nil {
		t.Errorf("in a directory: %v", err)
	}
	err := run(t.Context(), []string{"sh", "-c", "echo out; echo oops >&2; exit 3"})
	if exit := (*command.ExitError)(nil); !errors.As(err, &exit) || string(exit.Stderr) != "oops\n" {
		t.Errorf("exit 3: %v", err)
	}
	if err := run(t.Context(), []string{"missing"}); err == nil {
		t.Error("a missing program started")
	}
}

// ritualHost is a host whose config has one ritual with an argv action and one with a sentence,
// in a vault repo, and whose rex is a fake with one focused session.
func ritualHost(t *testing.T) (h host, vault string, fake *rextest.Fake) {
	t.Helper()
	h = testHost(t)
	repo := t.TempDir()
	vault = filepath.Join(repo, "worklog")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[vault]\nrepo = " + strconv.Quote(repo) + "\n" +
		"[[rituals]]\nname = \"gcloud\"\nscope = \"global\"\ncheck = [\"true\"]\naction = [\"gcloud\", \"auth\", \"login\"]\n" +
		"[[rituals]]\nname = \"claude\"\nscope = \"global\"\ncheck = [\"true\"]\naction = \"Log in with the browser.\"\n"
	if err := os.WriteFile(cfg, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	fake = rextest.New(t)
	fake.Edit(func(s *rextest.State) {
		s.Workspace("w1", "web")
		s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"})
		s.Focused = "w1/p1"
	})
	h.lookPath = func(name string) (string, error) {
		if name == "rex" {
			return fake.Bin, nil
		}
		return "", errors.New("not found")
	}
	h.exe = "/bin/worklog"
	return h, vault, fake
}

// TestRitualOpensATab opens one tab through the verb and through a ▶ button's send on a ritual
// record, and none for a missing record, a sentence action, a bad date or another vault.
func TestRitualOpensATab(t *testing.T) {
	t.Parallel()
	h, vault, fake := ritualHost(t)
	tab := "window run w1 ritual gcloud " + h.home + " /bin/worklog ritual --run"

	var out, errb bytes.Buffer
	if code := run([]string{"ritual", "--date", "2026-10-16", "gcloud"}, &out, &errb, h); code != 0 {
		t.Fatalf("ritual: code %d, stderr %q", code, errb.String())
	}
	if want := tab + " --date 2026-10-16 gcloud\n"; fake.Writes() != want {
		t.Errorf("ritual wrote:\n%s\nwant:\n%s", fake.Writes(), want)
	}

	// No record for ritual-gcloud yet: send must fail and open no tab.
	fake.ClearCalls()
	out.Reset()
	errb.Reset()
	if code := run([]string{"send", vault, "2026-10-16", "ritual-gcloud"}, &out, &errb, h); code != 1 || errb.Len() == 0 {
		t.Fatalf("send without record: code %d, stderr %q", code, errb.String())
	}
	if w := fake.Writes(); w != "" {
		t.Errorf("send without record opened a tab:\n%s", w)
	}

	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ritual-gcloud", "ritual-claude"} {
		rec := "---\nstate: TODO\nkind: ritual\ntitle: " + id + "\n---\n"
		if err := os.WriteFile(filepath.Join(vault, "items", id+".md"), []byte(rec), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fake.ClearCalls()
	out.Reset()
	errb.Reset()
	if code := run([]string{"send", vault, "2026-10-16", "ritual-gcloud"}, &out, &errb, h); code != 0 {
		t.Fatalf("send: code %d, stderr %q", code, errb.String())
	}
	if want := tab + " --date 2026-10-16 gcloud\n"; fake.Writes() != want {
		t.Errorf("send wrote:\n%s\nwant:\n%s", fake.Writes(), want)
	}

	fake.ClearCalls()
	for _, args := range [][]string{
		{"ritual", "claude"},
		{"ritual", "nope"},
		{"ritual", "--date", "tomorrow", "gcloud"},
		{"send", vault, "2026-10-16", "ritual-claude"},
		{"send", vault, "yesterday", "ritual-gcloud"},
		{"send", t.TempDir(), "2026-10-16", "ritual-gcloud"},
	} {
		errb.Reset()
		if code := run(args, &out, &errb, h); code != 1 || errb.Len() == 0 {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
	if w := fake.Writes(); w != "" {
		t.Errorf("a refused ritual opened a tab:\n%s", w)
	}
}

// TestSendRitualPrefixedIssue: an issue record whose id starts with "ritual-" (such as a repo
// named ritual-tools) is not taken for a ritual: its ▶ sends its prompt or jumps to its pane,
// and its refused-run choices reach choice handling.
func TestSendRitualPrefixedIssue(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	repo := t.TempDir()
	vault := filepath.Join(repo, "worklog")
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[vault]\nrepo = " + strconv.Quote(repo) + "\n" +
		"[harness.claude]\nkind = \"claude\"\n" +
		"[[model]]\nname = \"m\"\nchannels = [{ harness = \"claude\" }]\n" +
		"[tier_minimum]\ndefault = \"m\"\n" +
		"[projects.\"o/ritual-tools\"]\npath = \"/src/ritual-tools\"\n"
	if err := os.WriteFile(cfg, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := rextest.New(t)
	fake.Edit(func(s *rextest.State) {
		s.Workspace("w1", "ritual-tools")
		s.Agent(rex.Agent{Kind: "claude", Name: "ritual-tools-claude-m", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/ritual-tools", Status: rex.Idle})
		s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2"})
	})
	h.lookPath = func(name string) (string, error) {
		if name == "rex" {
			return fake.Bin, nil
		}
		return "", errors.New("not found")
	}
	h.exe = "/bin/worklog"

	write := func(id, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(vault, "items", id+".md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ritual-tools-7", "---\nstate: TODO\nkind: issue\ntitle: Fix thing\nrepo: o/ritual-tools\nref: o/ritual-tools#7\n---\n\n> [!prompt]- Prompt\n> ```qm-prompt id=ritual-tools-7 to=o/ritual-tools\n> /implement https://github.com/o/ritual-tools/issues/7\n> ```\n")
	write("ritual-tools-8", "---\nstate: WAITING\nkind: issue\ntitle: Refused thing\nrepo: o/ritual-tools\nref: o/ritual-tools#8\nws: /ws/x\nphase: refused\ngate: size\nsummary: 'publish refused: size: x'\n---\n")
	write("ritual-tools-9", "---\nstate: IN_PROGRESS\nkind: issue\ntitle: Prompted thing\nrepo: o/ritual-tools\npane: w1/p2\nblocked: true\n---\n")

	var out, errb bytes.Buffer
	if code := run([]string{"send", vault, "2026-10-16", "ritual-tools-7"}, &out, &errb, h); code != 0 {
		t.Fatalf("send issue: code %d, stderr %q", code, errb.String())
	}
	if w := fake.Writes(); !strings.Contains(w, "paste w1/p1 /implement https://github.com/o/ritual-tools/issues/7") || strings.Contains(w, "window run") {
		t.Errorf("send issue wrote:\n%s", w)
	}

	fake.ClearCalls()
	out.Reset()
	errb.Reset()
	if code := run([]string{"send", vault, "2026-10-16", "ritual-tools-9"}, &out, &errb, h); code != 0 {
		t.Fatalf("jump issue: code %d, stderr %q", code, errb.String())
	}
	if got := fake.Writes(); got != "focus w1/p2\n" {
		t.Errorf("jump issue wrote %q, want focus w1/p2", got)
	}

	fake.ClearCalls()
	out.Reset()
	errb.Reset()
	if code := run([]string{"send", vault, "2026-10-16", "ritual-tools-8"}, &out, &errb, h); code != 0 {
		t.Fatalf("review: code %d, stderr %q", code, errb.String())
	}
	if w := fake.Writes(); !strings.Contains(w, "window once w1 review ritual-tools-8 ") ||
		!strings.HasSuffix(w, "/bin/worklog review --hold --date 2026-10-16 ritual-tools-8\n") {
		t.Errorf("review wrote:\n%s", w)
	}

	// send-back reaches choice handling (refused by SendBack rather than as an invalid record id
	// or a missing ritual): on a non-refused record, and on a refused run whose checkout is gone.
	for _, tc := range []struct{ item, want string }{
		{"ritual-tools-7--send-back", "is no run the publisher stopped"},
		{"ritual-tools-8--send-back", "not sent back: the run's checkout"},
	} {
		fake.ClearCalls()
		out.Reset()
		errb.Reset()
		if code := run([]string{"send", vault, "2026-10-16", tc.item}, &out, &errb, h); code != 1 ||
			!strings.Contains(errb.String(), tc.want) {
			t.Errorf("%s: code %d, stderr %q, want %q", tc.item, code, errb.String(), tc.want)
		}
		if w := fake.Writes(); w != "" {
			t.Errorf("%s wrote:\n%s", tc.item, w)
		}
	}
}

func TestRitualUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"ritual"}, {"ritual", "a", "b"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "worklog ritual") {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestRitualAction runs the action directly, looked up on PATH, and reports its exit.
func TestRitualAction(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.environ = []string{}
	h.lookPath = func(name string) (string, error) {
		if name == "missing" {
			return "", errors.New("not found")
		}
		return "/bin/sh", nil
	}
	act := ritualAction(h)
	if err := act(t.Context(), "/", []string{"sh", "-c", `test "$PWD" = /`}); err != nil {
		t.Errorf("in a directory: %v", err)
	}
	if err := act(t.Context(), "", []string{"sh", "-c", "exit 3"}); err == nil {
		t.Error("exit 3 succeeded")
	}
	if err := act(t.Context(), "", []string{"missing"}); err == nil {
		t.Error("a missing program started")
	}
}

// `quota record` keeps a status line's usage for the account and ignores garbage: it prints
// nothing and exits 0, so a status line can pipe into it unconditionally (ADR 0020).
func TestQuotaRecord(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	record := func(in string, args ...string) (int, string) {
		h.stdin = strings.NewReader(in)
		var out, errb bytes.Buffer
		code := run(append([]string{"quota", "record"}, args...), &out, &errb, h)
		return code, out.String() + errb.String()
	}
	const sample = `{"rate_limits":{"five_hour":{"used_percentage":12.5,"resets_at":1766188800}}}`
	if code, out := record(sample, "--account", "claude"); code != 0 || out != "" {
		t.Fatalf("code %d, output %q", code, out)
	}
	r, err := quota.Load(cacheDir(h.getenv, h.home), "claude")
	if err != nil || !r.Taken.Equal(h.now()) || len(r.Windows) != 1 || r.Windows[0].Used != 0.125 {
		t.Fatalf("reading %+v, %v", r, err)
	}
	for _, in := range []string{"", "garbage", "{}", "\x00\xff"} {
		if code, out := record(in, "--account", "claude"); code != 0 || out != "" {
			t.Errorf("%q: code %d, output %q", in, code, out)
		}
	}
	if r2, _ := quota.Load(cacheDir(h.getenv, h.home), "claude"); len(r2.Windows) != 1 {
		t.Errorf("garbage replaced the reading: %+v", r2)
	}
	if code, _ := record(sample); code != 2 {
		t.Errorf("no --account: code %d, want 2", code)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"quota"}, &out, &errb, h); code != 2 {
		t.Errorf("bare quota: code %d", code)
	}
}

func TestQuotaMeterUsageCommand(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	now := h.now()
	reset := now.Add(150 * time.Minute)
	bin := t.TempDir()
	script := filepath.Join(bin, "claude-usage")
	body := "printf '{\"rate_limits\":{\"five_hour\":{\"used_percentage\":20,\"resets_at\":" + strconv.FormatInt(reset.Unix(), 10) + "}}}'\n"
	if err := exectest.WriteScript(script, body); err != nil {
		t.Fatal(err)
	}
	h.lookPath = func(name string) (string, error) {
		if name == "claude-usage" {
			return script, nil
		}
		return "", errors.New("not found: " + name)
	}
	cfg := config.Defaults()
	cfg.Account = map[string]config.Account{"claude": {UsageCommand: []string{"claude-usage"}}}
	m := quotaMeter(cfg, h)
	b := m.Budget(t.Context(), quota.Account{Name: "claude", Kind: quota.KindClaude})
	if b.State != quota.OnPace || b.Source != quota.SourceUsageCommand || len(b.Windows) != 1 || b.Windows[0].Used != 0.2 {
		t.Fatalf("budget = %+v", b)
	}
	r, err := quota.Load(cacheDir(h.getenv, h.home), "claude")
	if err != nil || len(r.Windows) != 1 || r.Windows[0].Used != 0.2 {
		t.Errorf("kept reading = %+v, %v", r, err)
	}
}

// TestQuotaMeterTokenCommand: a token_command's account is read from the host's usage endpoint.
func TestQuotaMeterTokenCommand(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":20,"resets_at":null}}`))
	}))
	t.Cleanup(srv.Close)
	h.usage = srv.URL
	script := filepath.Join(t.TempDir(), "claude-token")
	if err := exectest.WriteScript(script, "echo tok\n"); err != nil {
		t.Fatal(err)
	}
	h.lookPath = func(name string) (string, error) {
		if name == "claude-token" {
			return script, nil
		}
		return "", errors.New("not found: " + name)
	}
	cfg := config.Defaults()
	cfg.Account = map[string]config.Account{"claude": {TokenCommand: []string{"claude-token"}}}
	b := quotaMeter(cfg, h).Budget(t.Context(), quota.Account{Name: "claude", Kind: quota.KindClaude})
	if b.State != quota.OnPace || b.Source != quota.SourceTokenCommand || len(b.Windows) != 1 || b.Windows[0].Used != 0.2 {
		t.Fatalf("budget = %+v", b)
	}
}

// TestDashboardCommand writes the dashboard under the vault's directory, keeps an edited file,
// and replaces it with --force.
func TestDashboardCommand(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	vault := filepath.Join(h.cwd, "repo", "worklog")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	page := filepath.Join(vault, "Dashboard.md")
	if err := os.WriteFile(page, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"dashboard", "--vault", "repo"}, &out, &errb, h); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(vault, "Work items.base")); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(page); string(b) != "mine\n" {
		t.Errorf("the edited page was rewritten: %q", b)
	}
	if code := run([]string{"dashboard", "--vault", "repo", "--force"}, &out, &errb, h); code != 0 {
		t.Fatalf("force: code %d, stderr %q", code, errb.String())
	}
	if b, _ := os.ReadFile(page); string(b) == "mine\n" {
		t.Error("--force kept the edited page")
	}
	if code := run([]string{"dashboard", "extra"}, &out, &errb, h); code != 2 {
		t.Errorf("an argument: code %d, want 2", code)
	}
}

// TestMigrateCommand migrates the vault's latest note of the old layout, writes its records
// under items/, and changes nothing the second time.
func TestMigrateCommand(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	vault := filepath.Join(h.cwd, "repo", "worklog")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	old := "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Process\n\n- File a ticket\n"
	if err := os.WriteFile(filepath.Join(vault, "2026-10-16.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"migrate", "--vault", "repo"}, &out, &errb, h); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	if !strings.Contains(out.String(), `"id": "file-a-ticket"`) {
		t.Errorf("stdout %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(vault, "items", "file-a-ticket.md")); err != nil {
		t.Error(err)
	}
	out.Reset()
	if code := run([]string{"migrate", "--vault", "repo", "--date", "2026-10-16"}, &out, &errb, h); code != 0 || !strings.Contains(out.String(), `"changed": false`) {
		t.Errorf("second run: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	if code := run([]string{"migrate", "--vault", "repo", "--date", "nope"}, &out, &errb, h); code != 1 {
		t.Errorf("bad date: code %d", code)
	}
	if code := run([]string{"migrate", "extra"}, &out, &errb, h); code != 2 {
		t.Errorf("an argument: code %d, want 2", code)
	}
}

// reviewHost is a host with a vault holding IN_REVIEW record rv, whose PR is o/r#7, a fake rex
// with an idle worker in its pane, a fake tuicr that logs its arguments and prints comments, and
// a fake gh.
func reviewHost(t *testing.T, comments string, command string) (h host, vault, log string, fake *rextest.Fake) {
	t.Helper()
	h = testHost(t)
	repo := t.TempDir()
	vault = filepath.Join(repo, "worklog")
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := "---\nstate: IN_REVIEW\nkind: issue\ntitle: T\nrepo: o/r\npr: https://github.com/o/r/pull/7\npane: w1/p2\n---\n"
	if err := os.WriteFile(filepath.Join(vault, "items", "rv.md"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log = filepath.Join(bin, "log")
	script(t, bin, "tuicr", `echo "tuicr $*" >> `+log+"\n"+
		`if [ "$1" = review ]; then cat <<'EOF'
`+comments+"\nEOF\nfi\n")
	script(t, bin, "gh", `echo "gh $*" >> `+log+"\n"+
		`case "$*" in
"api repos/o/r") echo '{"default_branch":"main"}' ;;
"api --paginate repos/o/r/pulls?state=open&per_page=100") echo '[{"number":7,"html_url":"u","head":{"ref":"h","sha":"s","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]' ;;
esac
`)
	cfg := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[vault]\nrepo = " + strconv.Quote(repo) + "\n" + command
	if err := os.WriteFile(cfg, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	fake = rextest.New(t)
	fake.Edit(func(s *rextest.State) {
		s.Workspace("w1", "r")
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Cwd: "/src/r", Status: rex.Idle})
	})
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "rex":
			return fake.Bin, nil
		case "tuicr", "gh":
			return filepath.Join(bin, name), nil
		}
		return "", errors.New("not found")
	}
	h.exe = "/bin/worklog"
	return h, vault, log, fake
}

// TestReviewFlow: a send on the IN_REVIEW record opens the review tab; the tab's program runs
// the configured tuicr on the PR, finds no comments, asks, and merges on y.
func TestReviewFlow(t *testing.T) {
	t.Parallel()
	h, vault, log, fake := reviewHost(t, `[]`, "[review]\ncommand = [\"tuicr\"]\n")
	var out, errb bytes.Buffer
	if code := run([]string{"send", vault, "2026-10-16", "rv"}, &out, &errb, h); code != 0 {
		t.Fatalf("send: code %d, stderr %q", code, errb.String())
	}
	if want := "window run w1 review rv /src/r /bin/worklog review --date 2026-10-16 rv\n"; fake.Writes() != want {
		t.Fatalf("send wrote:\n%s\nwant:\n%s", fake.Writes(), want)
	}
	h.stdin = strings.NewReader("y\n")
	out.Reset()
	if code := run([]string{"review", "--date", "2026-10-16", "rv"}, &out, &errb, h); code != 0 {
		t.Fatalf("review: code %d, stderr %q", code, errb.String())
	}
	b, _ := os.ReadFile(log)
	want := "tuicr pr https://github.com/o/r/pull/7\ntuicr review comments --session gh:o/r/pr/7\n" +
		"gh api repos/o/r\ngh api --paginate repos/o/r/pulls?state=open&per_page=100\ngh pr merge 7 -R o/r --merge\n"
	if string(b) != want {
		t.Errorf("calls:\n%s\nwant:\n%s", b, want)
	}
	if !strings.Contains(out.String(), "merge https://github.com/o/r/pull/7? [y/N]") || !strings.Contains(out.String(), "merged") {
		t.Errorf("output %q", out.String())
	}
}

// TestReviewNoCommand: tuicr is the developer's to name, so none is an error that runs nothing, and
// a command that is not installed is named.
func TestReviewNoCommand(t *testing.T) {
	t.Parallel()
	h, _, log, _ := reviewHost(t, `[]`, "")
	var out, errb bytes.Buffer
	if code := run([]string{"review", "rv"}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "review.command") {
		t.Errorf("code %d, stderr %q", code, errb.String())
	}
	h, _, log2, _ := reviewHost(t, `[]`, "[review]\ncommand = [\"nope\"]\n")
	errb.Reset()
	if code := run([]string{"review", "rv"}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "nope") || !strings.Contains(errb.String(), "not found") {
		t.Errorf("code %d, stderr %q", code, errb.String())
	}
	for _, l := range []string{log, log2} {
		if b, err := os.ReadFile(l); err == nil {
			t.Errorf("something ran: %s", b)
		}
	}
}

func TestReviewUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"review"}, {"review", "a", "b"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "worklog review") {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// `worklog sandbox login` is gone: a sandboxed agy runs on playpen's session phantom (ADR 0025),
// so no login is kept, and the usage names no sandbox verb.
func TestNoSandboxVerb(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	if code := run([]string{"sandbox", "login", "agy"}, &out, &errb, testHost(t)); code != 2 || strings.Contains(errb.String(), "sandbox") {
		t.Errorf("code %d, stderr %q", code, errb.String())
	}
}

// A deprecated key loads, and `config check` names the key to use.
func TestConfigCheckDeprecated(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	f := filepath.Join(t.TempDir(), "old.toml")
	body := "[harness.box]\nkind = \"claude\"\nsandbox = \"playpen\"\n" +
		"[account.claude]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n" +
		"[[model]]\nname = \"m\"\nchannels = [{ harness = \"box\" }]\n[tier_minimum]\ndefault = \"m\"\n" +
		"[projects.\"o/r\"]\npublish = { review = true }\n"
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"config", "check", "--config", f}, &out, &errb, h); code != 0 || out.Len() != 0 ||
		!strings.Contains(errb.String(), `warning: projects."o/r".publish.review is deprecated`) ||
		!strings.Contains(errb.String(), `set projects."o/r".stages.review`) {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

func TestConfigCheck(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	h.lookPath = func(name string) (string, error) {
		t.Fatalf("config check looked up %q on PATH", name)
		return "", errors.New("unexpected")
	}

	// Missing default config is valid and prints nothing.
	var out, errb bytes.Buffer
	if code := run([]string{"config", "check"}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("missing default: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}

	// Valid file via --config (with ~ paths, a non-existent vault, a private tracker that
	// needs no git or checkout check, and sandbox_checkout = "workspace" on an existing git
	// directory so host and build sandbox give the same answer).
	dir := t.TempDir()
	gitRepo := t.TempDir()
	h.cwd = dir
	valid := filepath.Join(dir, "valid.toml")
	body := "[vault]\nrepo = \"~/does-not-exist\"\n[dashboard]\nsurfaces = [\"terminal\"]\n[projects.\"o/r\"]\npath = " + strconv.Quote(gitRepo) + "\nsandbox_checkout = \"workspace\"\nprivate = { remote = \"priv\" }\n"
	if err := os.WriteFile(valid, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{valid, "valid.toml"} {
		out.Reset()
		errb.Reset()
		if code := run([]string{"config", "check", "--config", arg}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
			t.Fatalf("--config %q: code %d, stdout %q, stderr %q", arg, code, out.String(), errb.String())
		}
	}

	// Invalid files print the loader's error on stderr, nothing on stdout, and exit 1.
	for _, tt := range []struct {
		name, body, want string
	}{
		{"unknown key", "bogus = 1\n", "unknown key bogus"},
		{"jira without credentials", "[projects.\"o/r\"]\njira = { project = \"acme/ENG\" }\n", "[jira.acme]"},
		{"removed tiers", "[tiers]\ndefault = \"claude\"\n", "[tiers] is gone"},
	} {
		f := filepath.Join(dir, tt.name+".toml")
		if err := os.WriteFile(f, []byte(tt.body), 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errb.Reset()
		if code := run([]string{"config", "check", "--config", f}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), tt.want) {
			t.Fatalf("%s: code %d, stdout %q, stderr %q, want %q", tt.name, code, out.String(), errb.String(), tt.want)
		}
	}

	// Missing --config file is an error.
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check", "--config", filepath.Join(dir, "missing.toml")}, &out, &errb, h); code != 1 || out.Len() != 0 || errb.Len() == 0 {
		t.Fatalf("missing --config: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}

	// Invalid default config file is caught when --config is omitted.
	def := filepath.Join(h.home, ".config", "quartermaster", "worklog.toml")
	if err := os.MkdirAll(filepath.Dir(def), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(def, []byte("bogus = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check"}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), "unknown key bogus") {
		t.Fatalf("bad default: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

// The spec's example config (§3, its first toml block) is one that `config check` passes, with
// nothing to warn of.
func TestConfigCheckSpecExample(t *testing.T) {
	t.Parallel()
	example := firstTOML(docs.Spec)
	if !strings.Contains(example, "\n[environment.box]") {
		t.Fatalf("not the example config of §3:\n%s", example)
	}
	if code, stderr := checkConfig(t, example); code != 0 || stderr != "" {
		t.Errorf("code %d, stderr %q", code, stderr)
	}
}

// The README's example of two machines is one that `config check` passes, with nothing to warn of. It
// is a part of a developer's config, so the notice of a key it has no reason to state is let through.
func TestConfigCheckReadmeExample(t *testing.T) {
	t.Parallel()
	example := firstTOML(quartermaster.README)
	if !strings.Contains(example, "[machine.") {
		t.Fatalf("not the example config of two machines:\n%s", example)
	}
	if code, stderr := checkConfig(t, example); code != 0 || strings.Contains(stderr, "warning:") {
		t.Errorf("code %d, stderr %q", code, stderr)
	}
}

// firstTOML is the first toml block of the markdown src, "" when it has none.
func firstTOML(src []byte) string {
	var block string
	_ = ast.Walk(goldmark.New().Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		b, ok := n.(*ast.FencedCodeBlock)
		if !ok || !entering || string(b.Language(src)) != "toml" {
			return ast.WalkContinue, nil
		}
		block = string(b.Lines().Value(src))
		return ast.WalkStop, nil
	})
	return block
}

// `config check` refuses what a dispatch would: each project whose environment lacks what it
// needs, by the environment it names or by its harness's sandbox, and each vm that misses a key.
func TestConfigCheckEnvironments(t *testing.T) {
	t.Parallel()
	code, stderr := checkConfig(t, `[harness.claude]
kind = "claude"
sandbox = "playpen"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[environment.box]
kind = "playpen"
[environment.far]
kind = "vm"
ssh_user = "devbox"
[environment.guest]
kind = "vm"
base = "github:me/guests#agent"
ssh_key = "/keys/guest"
ssh_user = "devbox"
memory_gb = 8
[environment.open]
kind = "host"
[projects."o/*"]
environment = "box"
[projects."o/nixy"]
needs = ["nix"]
[projects."o/open"]
environment = "open"
needs = ["nix"]
[projects."p/unnamed"]
needs = ["nix"]
[projects."p/guest"]
environment = "guest"
needs = ["nix"]
`)
	want := `worklog config check: environment "far", of kind vm, lacks base, ssh_key, memory_gb
worklog config check: projects."o/nixy" needs nix, which its environment "box", of kind playpen, does not allow: name an environment that does
worklog config check: projects."p/unnamed" needs nix, which the sandbox of harness claude does not allow: name an environment that does
`
	if code != 1 || stderr != want {
		t.Errorf("code %d, stderr:\n%s\nwant:\n%s", code, stderr, want)
	}
}

// `config check` names each project whose needs or isolations no machine of its pool has.
func TestConfigCheckMachines(t *testing.T) {
	t.Parallel()
	code, stderr := checkConfig(t, `[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[machine.ash]
capabilities = ["macos", "nix", "playpen", "host"]
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
capabilities = ["linux", "nix", "host"]
[projects."o/*"]
pool = ["shirka", "ash"]
isolation = ["playpen", "host"]
needs = ["linux", "nix"]
[projects."o/claude"]
needs = ["claude"]
[projects."o/boxed"]
isolation = ["playpen"]
[projects."p/unsaid"]
needs = ["linux"]
`)
	want := `worklog config check: projects."o/boxed": no machine of its pool can take it: shirka does not offer playpen; ash lacks linux, nix in playpen
worklog config check: projects."o/claude": no machine of its pool can take it: shirka lacks claude in host; ash lacks claude in playpen, and lacks claude in host
worklog config check: projects."p/unsaid": on harness claude, no machine of its pool can take it: ash lacks linux in host
`
	if code != 1 || stderr != want {
		t.Errorf("code %d, stderr:\n%s\nwant:\n%s", code, stderr, want)
	}

	// A tier whose harness no machine declares.
	code, stderr = checkConfig(t, `[harness.claude]
kind = "claude"
[harness.second]
kind = "claude"
account = "second"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[account.second]
model_minter = ["mint"]
github_minter = ["mint"]
[[model]]
name = "small"
channels = [{ harness = "claude" }]
[[model]]
name = "big"
channels = [{ harness = "second" }]
[tier_minimum]
default = "small"
architecture = "big"
[environment.guest]
kind = "vm"
base = "github:me/guests#agent"
ssh_key = "/keys/guest"
ssh_user = "devbox"
memory_gb = 8
[machine.ash]
capabilities = ["vm", "playpen", "host", "claude"]
[projects."o/guest"]
environment = "guest"
isolation = ["vm", "playpen"]
[projects."o/deep"]
isolation = ["host"]
`)
	want = `worklog config check: projects."o/deep": at tier architecture, no machine of its pool can take it: ash has no harness the run may start on in host
worklog config check: projects."o/guest": at tier architecture, no machine of its pool can take it: ash has no harness the run may start on in vm, and has no harness the run may start on in playpen
`
	if code != 1 || stderr != want {
		t.Errorf("code %d, stderr:\n%s\nwant:\n%s", code, stderr, want)
	}

	// A preferred boundary that the project's needs rule out where it is offered is a warning.
	code, stderr = checkConfig(t, `[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[machine.ash]
capabilities = ["nix", "playpen", "host"]
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
capabilities = ["nix", "host"]
[projects."o/*"]
pool = ["ash", "shirka"]
isolation = ["host"]
[projects."o/bare"]
isolation = ["playpen", "host"]
needs = ["nix"]
[projects."o/boxed"]
isolation = ["playpen", "host"]
[projects."o/chosen"]
isolation = ["host", "playpen"]
needs = ["nix"]
`)
	want = `worklog config check: warning: projects."o/bare": its runs on ash have no boundary: its isolation prefers playpen to host, but playpen there lacks nix, which it needs
`
	if code != 0 || !strings.HasPrefix(stderr, want) || strings.Count(stderr, "warning: ") != 1 {
		t.Errorf("code %d, stderr:\n%s\nwant:\n%s", code, stderr, want)
	}

	// A project whose identity has its fresh dispatches refused is a warning, as its sessions work: at every
	// tier, or at the one whose harness playpen cannot run.
	const identified = `[identity.work]
gh_config_dir = "/gh/work"
name = "W"
email = "w@example.com"
signing_key = "key"
[harness.claude]
kind = "claude"
sandbox = "playpen"
[harness.pi]
kind = "omp"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[tier_minimum]
default = "small"
architecture = "big"
[[model]]
name = "small"
channels = [{ harness = "claude" }]
[[model]]
name = "big"
`
	for body, want := range map[string]string{
		`channels = [{ harness = "claude" }]
[machine.ash]
capabilities = ["nix", "playpen", "host"]
[projects."o/*"]
identity = "work"
isolation = ["playpen", "host"]
needs = ["nix"]
[projects."o/default"]
identity = ""
`: `projects."o/*": its fresh dispatches at tier architecture, default are refused`,
		`channels = [{ harness = "pi" }]
[projects."o/*"]
identity = "work"
`: `projects."o/*": its fresh dispatches at tier architecture are refused`,
	} {
		code, stderr = checkConfigArgs(t, identified+body, "--file-only")
		if code != 0 || !strings.Contains(stderr, "worklog config check: warning: "+want+": its work is identity work's") || strings.Count(stderr, "fresh dispatches") != 1 {
			t.Errorf("code %d, stderr:\n%s\nwant %s", code, stderr, want)
		}
	}

	// What only a run on another machine wants: a directory there, a project that accepts its bare host, and
	// a harness that can be handed its tokens.
	code, stderr = checkConfig(t, `[harness.agy]
kind = "antigravity"
[[model]]
name = "m"
channels = [{ harness = "agy" }]
[tier_minimum]
default = "m"
[machine.ash]
[machine.shirka]
rex = "shirka"
capabilities = ["host"]
[projects."o/r"]
pool = ["shirka"]
isolation = ["host"]
`)
	for _, want := range []string{"set machine.shirka.workspace_root", "harness agy cannot run on another machine"} {
		if code != 1 || !strings.Contains(stderr, want) {
			t.Errorf("code %d, stderr:\n%s\nwant %q", code, stderr, want)
		}
	}
	code, stderr = checkConfig(t, "[harness.claude]\nkind = \"claude\"\n[account.claude]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n"+
		"[machine.shirka]\nrex = \"shirka\"\nworkspace_root = \"/work\"\ncapabilities = [\"host\"]\n[projects.\"o/r\"]\npool = [\"shirka\"]\n")
	if want := `say which with isolation = ["playpen"] or ["host"] on the project`; code != 1 || !strings.Contains(stderr, want) {
		t.Errorf("code %d, stderr:\n%s\nwant %q", code, stderr, want)
	}

	// A program of this machine's that another would look up by its name.
	const far = `[harness.claude]
kind = "claude"
sandbox = "playpen"
sandbox_command = "/opt/homebrew/bin/claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
capabilities = ["playpen", "claude"]
`
	const byName = "worklog config check: warning: harness claude: its sandboxed program /opt/homebrew/bin/claude is this machine's alone"
	if code, stderr := checkConfig(t, far); code != 0 || !strings.Contains(stderr, byName) {
		t.Errorf("code %d, stderr:\n%s", code, stderr)
	}
	if code, stderr := checkConfig(t, far+"[machine.shirka.harness.claude]\nsandbox_command = \"claude\"\n"); code != 0 || strings.Contains(stderr, byName) {
		t.Errorf("named there: code %d, stderr:\n%s", code, stderr)
	}
	const playpen = "[playpen]\ncommand = \"/here/playpen\"\n"
	const playpenByName = "worklog config check: warning: playpen.command /here/playpen is this machine's alone"
	if code, stderr := checkConfig(t, far+playpen); code != 0 || !strings.Contains(stderr, playpenByName) {
		t.Errorf("playpen: code %d, stderr:\n%s", code, stderr)
	}
	if code, stderr := checkConfig(t, far+"playpen_command = \"playpen\"\n"+playpen); code != 0 || strings.Contains(stderr, playpenByName) {
		t.Errorf("playpen named there: code %d, stderr:\n%s", code, stderr)
	}
	unread := strings.Replace(far, `"playpen", "claude"`, `"host", "claude"`, 1) + "[machine.shirka.harness.claude]\nsandbox_command = \"claude\"\n"
	if code, stderr := checkConfig(t, unread); code != 0 || !strings.Contains(stderr, "warning: machine.shirka.harness.claude has no effect") {
		t.Errorf("unread: code %d, stderr:\n%s", code, stderr)
	}

	code, stderr = checkConfig(t, "[projects.\"o/r\"]\nneeds = [\"linux\"]\n")
	if want := `projects."o/r" needs linux, which this machine is not known to have: declare it`; code != 1 || !strings.Contains(stderr, want) {
		t.Errorf("with no machine: code %d, stderr:\n%s", code, stderr)
	}
}

// checkConfig is `worklog config check` of body, which prints nothing on stdout and looks for no program.
func checkConfig(t *testing.T, body string) (code int, stderr string) {
	t.Helper()
	return checkConfigArgs(t, body)
}

// checkConfigArgs is checkConfig with more arguments.
func checkConfigArgs(t *testing.T, body string, args ...string) (code int, stderr string) {
	t.Helper()
	h := testHost(t)
	h.lookPath = func(name string) (string, error) {
		t.Errorf("config check looked up %q on PATH", name)
		return "", errors.New("unexpected")
	}
	f := filepath.Join(t.TempDir(), "worklog.toml")
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code = run(append([]string{"config", "check", "--config", f}, args...), &out, &errb, h)
	if out.Len() != 0 {
		t.Errorf("stdout %q", out.String())
	}
	return code, errb.String()
}

func TestConfigCheckUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"config"}, {"config", "nope"}, {"config", "check", "extra"}, {"config", "check", "--bogus"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost(t)); code != 2 || !strings.Contains(errb.String(), "worklog config check") {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// A ▶ on a record that waits in its pane, an agent at a prompt, jumps there instead of sending
// (spec §9.1); a refused run's does not, and one whose pane is gone sends as before.
func TestSendJumpsToAWaitingPane(t *testing.T) {
	t.Parallel()
	h, vault, fake := ritualHost(t)
	fake.Edit(func(s *rextest.State) {
		s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2"})
	})
	add := func(id, fm string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vault, "items", id+".md"), []byte("---\nkind: send\n"+fm+"---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	add("prompted", "state: IN_PROGRESS\npane: w1/p2\nblocked: true\n")
	add("refused", "state: WAITING\npane: w1/p2\npublish: refused\nsummary: 'publish refused: deny: x'\n")
	add("gone", "state: IN_PROGRESS\npane: w1/p9\nblocked: true\n")

	var out, errb bytes.Buffer
	if code := run([]string{"send", vault, "2026-10-16", "prompted"}, &out, &errb, h); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errb.String())
	}
	if got := fake.Writes(); got != "focus w1/p2\n" {
		t.Errorf("wrote %q", got)
	}
	fake.ClearCalls()
	run([]string{"send", vault, "2026-10-16", "refused"}, &out, &errb, h)
	if got := fake.Writes(); strings.Contains(got, "focus") {
		t.Errorf("a refused run's button focused its pane: %q", got)
	}
	fake.ClearCalls()
	out.Reset()
	errb.Reset()
	run([]string{"send", vault, "2026-10-16", "gone"}, &out, &errb, h)
	if strings.Contains(errb.String(), "jump") || strings.Contains(out.String(), "jumped") {
		t.Errorf("a gone pane did not fall back to the send: %q %q", out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"send", t.TempDir(), "2026-10-16", "prompted"}, &out, &errb, h); code != 1 {
		t.Errorf("another vault: code %d", code)
	}
}

// The ▶ of a run to review opens its review in a tab; another vault's link, an unknown choice and one of
// before open none. A review that fails waits to be read when its tab closes with it.
func TestSendReviewsARun(t *testing.T) {
	t.Parallel()
	h, vault, fake := ritualHost(t)
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	at := func(id string) string { return filepath.Join(vault, "items", id+".md") }
	add := func(id, gate string) {
		t.Helper()
		src := "---\nstate: WAITING\nkind: issue\ntitle: the thing\nrepo: o/web\nws: /ws/x\nphase: refused\ngate: " + gate +
			"\nsummary: 'publish refused: " + gate + ": x'\n---\n"
		if err := os.WriteFile(at(id), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	add("web-1", "size")
	add("web-2", "branch")

	send := func(vault, item string) (int, string) {
		fake.ClearCalls()
		var out, errb bytes.Buffer
		return run([]string{"send", vault, "2026-10-16", item}, &out, &errb, h), out.String() + errb.String()
	}
	if code, said := send(vault, "web-1"); code != 0 {
		t.Fatalf("code %d, %q", code, said)
	}
	if w := fake.Writes(); !strings.Contains(w, "window once w1 review web-1 ") ||
		!strings.HasSuffix(w, "/bin/worklog review --hold --date 2026-10-16 web-1\n") {
		t.Errorf("rex got %q", w)
	}
	for _, c := range []struct{ vault, item string }{
		{t.TempDir(), "web-1"}, {vault, "web-1--publish-anyway"}, {vault, "web-1--merge"}, {vault, "Web 1"},
		{t.TempDir(), "web-1--send-back"}, {vault, "web-9--send-back"},
	} {
		if code, said := send(c.vault, c.item); code != 1 || fake.Writes() != "" {
			t.Errorf("%s: code %d, %q, rex got %q", c.item, code, said, fake.Writes())
		}
	}

	// The issue of a repo named ritual-tools is no ritual, by its kind.
	add("ritual-tools-7", "size")
	if code, said := send(vault, "ritual-tools-7"); code != 0 || !strings.Contains(fake.Writes(), "review ritual-tools-7 ") {
		t.Errorf("code %d, %q, rex got %q", code, said, fake.Writes())
	}
	if _, said := send(vault, "web-2"); strings.Contains(fake.Writes(), "review") {
		t.Errorf("a gate nothing passes is reviewed: %q", said)
	}

	before, err := os.ReadFile(at("web-1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, hold := range []bool{false, true} { // no review.command is set
		h.stdin = strings.NewReader("\n")
		args := []string{"review", "web-1"}
		if hold {
			args = []string{"review", "--hold", "web-1"}
		}
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "review.command") ||
			strings.Contains(errb.String(), "press enter") != hold {
			t.Errorf("hold %v: code %d, %q %q", hold, code, out.String(), errb.String())
		}
	}
	if after, _ := os.ReadFile(at("web-1")); !bytes.Equal(after, before) {
		t.Errorf("the record changed:\n%s", after)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"publish", "--force", "--confirm", "web-1"}, &out, &errb, h); code == 0 {
		t.Error("--confirm is still taken")
	}
	// For scripts it asks nothing: here it finds no run.
	h.stdin = nil
	if code := run([]string{"publish", "--force", "web-1"}, &out, &errb, h); code == 0 || !strings.Contains(errb.String(), "worklog publish:") {
		t.Errorf("--force: code %d, %q %q", code, out.String(), errb.String())
	}
}

// config check refuses an identity with no gh login, naming the project, and says nothing of it when it is
// to check the file alone, as where the home-manager module builds it.
func TestConfigCheckIdentity(t *testing.T) {
	t.Parallel()
	body := "[identity.work]\ngh_config_dir = " + strconv.Quote(filepath.Join(t.TempDir(), "gone")) +
		"\nname = \"O\"\nemail = \"o@w.example\"\nsigning_key = \"k\"\n[projects.\"acme/*\"]\nidentity = \"work\"\n"
	code, stderr := checkConfig(t, body)
	if code != 1 || !strings.Contains(stderr, `projects."acme/*": identity work: its gh_config_dir `) || !strings.Contains(stderr, "does not exist") {
		t.Errorf("code %d, stderr %q", code, stderr)
	}
	f := filepath.Join(t.TempDir(), "worklog.toml")
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"config", "check", "--file-only", "--config", f}, &out, &errb, testHost(t)); code != 0 || strings.Contains(errb.String(), "gh_config_dir") {
		t.Errorf("--file-only: code %d, stderr %q", code, &errb)
	}
}

// TestJiraSitesKeepTheTokenOut: a failing api_token_command names its site, and nothing it printed on
// either stream, which may hold the token.
func TestJiraSitesKeepTheTokenOut(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	fails := script(t, t.TempDir(), "token", "echo ATATT_SECRET; echo ATATT_SECRET >&2; exit 3")
	works := script(t, t.TempDir(), "works", "echo ATATT_OK")
	h.lookPath = func(name string) (string, error) {
		return map[string]string{"fails": fails, "works": works}[name], nil
	}
	sites := jiraSites(config.Config{Jira: map[string]config.Jira{
		"acme":  {Email: "ann@example.com", APITokenCommand: []string{"fails"}},
		"other": {Email: "ann@example.com", APITokenCommand: []string{"works"}},
	}}, h)
	if _, err := sites["acme"].Token(t.Context()); err == nil || !strings.Contains(err.Error(), "jira.acme") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want the site named and none of the output", err)
	}
	if token, err := sites["other"].Token(t.Context()); err != nil || token != "ATATT_OK" || sites["other"].URL != "https://other.atlassian.net" {
		t.Errorf("token %q, %v, at %s", token, err, sites["other"].URL)
	}
}

// `config check` names a project that accepts a container on a machine that does not declare one, and passes one whose
// machine does, for its need of nix.
func TestConfigCheckContainer(t *testing.T) {
	t.Parallel()
	check := func(capabilities string) (int, string) {
		return checkConfig(t, `[dashboard]
surfaces = ["terminal"]
[harness.claude]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[environment.ship]
kind = "container"
base = "github:o/images#agent"
[machine.ash]
capabilities = ["macos", "host"]
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
capabilities = [`+capabilities+`]
[projects."o/r"]
environment = "ship"
pool = ["shirka"]
isolation = ["container"]
needs = ["nix"]
`)
	}
	if code, stderr := check(`"linux", "nix", "container", "claude"`); code != 0 || stderr != "" {
		t.Errorf("declared: code %d, stderr:\n%s", code, stderr)
	}
	want := `worklog config check: projects."o/r": no machine of its pool can take it: shirka does not offer container` + "\n"
	if code, stderr := check(`"linux", "nix", "host", "claude"`); code != 1 || stderr != want {
		t.Errorf("not declared: code %d, stderr:\n%s\nwant:\n%s", code, stderr, want)
	}
}
