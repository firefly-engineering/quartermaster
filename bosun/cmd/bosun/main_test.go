package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func testHost(home string) host {
	return host{getenv: func(string) string { return "" }, home: home, jira: tracker.JiraURL,
		lookPath: func(name string) (string, error) { return "", errors.New("not found: " + name) }}
}

func TestVersion(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if code := run([]string{"version"}, &out, &out, testHost("")); code != 0 || out.String() != "dev\n" {
		t.Fatalf("version = %d %q", code, out.String())
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"nope"}, {"version", "x"}, {"tick", "x"}} {
		var out bytes.Buffer
		if code := run(args, &out, &out, testHost("")); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}
}

func TestTickMarksStartAndEnd(t *testing.T) {
	t.Parallel()
	cest := time.FixedZone("CEST", 2*3600)
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, cest) // 2026-12-23T08:00:00Z
	pid := os.Getpid()
	wantStart := fmt.Sprintf("tick-start 2026-12-23T08:00:00Z pid=%d", pid)

	clock := func(step time.Duration) func() time.Time {
		calls := 0
		return func() time.Time {
			calls++
			if calls == 1 {
				return t0
			}
			return t0.Add(step)
		}
	}

	t.Run("clean tick", func(t *testing.T) {
		t.Parallel()
		h := testHost(t.TempDir())
		h.now = clock(4 * time.Second)
		var out, errb bytes.Buffer
		code := run([]string{"tick"}, &out, &errb, h)
		if code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		want := []string{
			wantStart,
			"tick-end 2026-12-23T08:00:04Z duration=4s exit=0",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("stdout lines =\n%q\nwant:\n%q", lines, want)
		}
		if errb.Len() != 0 {
			t.Errorf("stderr = %q, want empty", errb.String())
		}
	})

	t.Run("failed pass", func(t *testing.T) {
		t.Parallel()
		cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
		if err := os.WriteFile(cfgFile, []byte("[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h := testHost(t.TempDir()) // which has no worklog
		h.now = clock(2500 * time.Millisecond)
		// Combined writer mirrors tick.log, where stdout and stderr land in one file.
		var combined bytes.Buffer
		code := run([]string{"tick", "--config", cfgFile}, &combined, &combined, h)
		if code != 1 {
			t.Fatalf("tick = %d, want 1:\n%s", code, combined.String())
		}
		lines := strings.Split(strings.TrimSuffix(combined.String(), "\n"), "\n")
		if len(lines) < 3 {
			t.Fatalf("expected start, error and end lines, got:\n%q", lines)
		}
		if lines[0] != wantStart {
			t.Errorf("first line = %q, want %q", lines[0], wantStart)
		}
		wantEnd := "tick-end 2026-12-23T08:00:02Z duration=2.5s exit=1"
		if lines[len(lines)-1] != wantEnd {
			t.Errorf("last line = %q, want %q", lines[len(lines)-1], wantEnd)
		}
		middle := strings.Join(lines[1:len(lines)-1], "\n")
		if !strings.Contains(middle, "bosun tick: projects: worklog: not found: worklog") {
			t.Errorf("middle lines = %q, want the failure", middle)
		}
	})

	t.Run("lock held", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		release, err := pass.Lock(filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		h := testHost(home)
		h.now = clock(50 * time.Millisecond)
		var out, errb bytes.Buffer
		code := run([]string{"tick"}, &out, &errb, h)
		if code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		want := []string{
			wantStart,
			"bosun: another pass is running; nothing to do",
			"tick-end 2026-12-23T08:00:00Z duration=50ms exit=0",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("stdout lines =\n%q\nwant:\n%q", lines, want)
		}
	})
}

// TestTickSaysWhyItIsDue: with a [pace] table a full tick's first line says why it is due, and a
// firing that is not due prints nothing.
func TestTickSaysWhyItIsDue(t *testing.T) {
	t.Parallel()
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(cfgFile, []byte("[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	h := testHost(t.TempDir())
	h.now = func() time.Time { return now }
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	want := fmt.Sprintf("tick-start 2026-12-24T10:00:00Z pid=%d reason=idle\n", os.Getpid())
	if !strings.HasPrefix(out.String(), want) {
		t.Errorf("stdout = %q, want it to start with %q", out.String(), want)
	}
	now = now.Add(30 * time.Second)
	out.Reset()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Errorf("a firing not due = %d, stdout %q, stderr %q, want nothing printed", code, out.String(), errb.String())
	}
}

func TestTickConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	bad := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(bad, []byte("bogus = 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", bad}, &out, &errb, testHost(home)); code != 1 || !strings.Contains(errb.String(), "unknown key bogus") {
		t.Fatalf("tick = %d %q, want 1 and an unknown key", code, errb.String())
	}
	if code := run([]string{"tick"}, &out, &errb, testHost("")); code != 1 {
		t.Fatalf("tick without home = %d, want 1", code)
	}
}

// TestTickRefusesLinearInBosunToml: the Linear team is declared in worklog.toml, so the old key
// fails the load and names the new home.
func TestTickRefusesLinearInBosunToml(t *testing.T) {
	t.Parallel()
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(cfgFile, []byte("[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, testHost(t.TempDir())); code != 1 ||
		!strings.Contains(errb.String(), "linear: moved to worklog.toml") {
		t.Fatalf("tick = %d %q, want 1 naming worklog.toml", code, errb.String())
	}
}

func TestDefaultConfigPath(t *testing.T) {
	t.Parallel()
	env := func(v string) func(string) string { return func(string) string { return v } }
	for _, tt := range []struct{ xdg, home, want string }{
		{"/x", "/h", "/x/quartermaster/bosun.toml"},
		{"", "/h", "/h/.config/quartermaster/bosun.toml"},
		{"rel", "/h", "/h/.config/quartermaster/bosun.toml"},
		{"", "", ""},
	} {
		if got := defaultConfigPath(env(tt.xdg), tt.home); got != tt.want {
			t.Errorf("defaultConfigPath(%q, %q) = %q, want %q", tt.xdg, tt.home, got, tt.want)
		}
	}
}

func TestConfigCheck(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		t.Fatalf("config check looked up %q on PATH", name)
		return "", errors.New("unexpected")
	}
	h.isDir = func(p string) bool {
		t.Fatalf("config check stated %q", p)
		return false
	}

	// Missing default config is valid, prints nothing, and creates no state directory.
	var out, errb bytes.Buffer
	if code := run([]string{"config", "check"}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("missing default: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(stateDir(home)); !os.IsNotExist(err) {
		t.Fatalf("config check touched state dir: %v", err)
	}

	// Valid file via --config (with ~, wildcard, private tracker, dispatch and auto_merge).
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.toml")
	body := "[projects]\nroot = \"~/src\"\n[dispatch]\nmax = 2\n" +
		"[projects.\"o/*\".dispatch]\nmax = 1\n" +
		"[projects.\"o/r\"]\nprivate = { remote = \"priv\" }\n"
	if err := os.WriteFile(valid, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check", "--config", valid}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("valid --config: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(stateDir(home)); !os.IsNotExist(err) {
		t.Fatalf("config check touched state dir: %v", err)
	}

	// No home directory still works when the config has no ~ (no state directory needed).
	noTilde := filepath.Join(dir, "notilde.toml")
	if err := os.WriteFile(noTilde, []byte("[projects]\nroot = \"/src\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check", "--config", noTilde}, &out, &errb, testHost("")); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("no home without ~: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}

	// Invalid files print the loader's error on stderr, nothing on stdout, and exit 1.
	for _, tt := range []struct {
		name, body, want string
	}{
		{"unknown key", "bogus = 1\n", "unknown key bogus"},
		{"copied jira", "[projects.\"o/r\"]\njira = { project = \"acme/ENG\" }\n", "jira: declare it in worklog.toml"},
		{"moved linear", "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n", "linear: moved to worklog.toml"},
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

	// Relative and missing --config are errors.
	for _, arg := range []string{"rel.toml", filepath.Join(dir, "missing.toml")} {
		out.Reset()
		errb.Reset()
		if code := run([]string{"config", "check", "--config", arg}, &out, &errb, h); code != 1 || out.Len() != 0 || errb.Len() == 0 {
			t.Fatalf("--config %q: code %d, stdout %q, stderr %q", arg, code, out.String(), errb.String())
		}
	}

	// Invalid default config file is caught when --config is omitted.
	def := filepath.Join(home, ".config", "quartermaster", "bosun.toml")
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

func TestConfigCheckUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"config"}, {"config", "nope"}, {"config", "check", "extra"}, {"config", "check", "--bogus"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost("")); code != 2 || errb.Len() == 0 {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}
