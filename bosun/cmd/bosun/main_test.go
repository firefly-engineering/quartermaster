package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
)

func testHost(home string) host {
	return host{getenv: func(string) string { return "" }, home: home}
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

func TestTickTakesAndReleasesLock(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, testHost(home)); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	lockPath := filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock")
	release, err := pass.Lock(lockPath)
	if err != nil {
		t.Fatalf("lock not released after tick: %v", err)
	}
	release()
}

func TestTickWhileAnotherPassRuns(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	release, err := pass.Lock(filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, testHost(home)); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "another pass is running") {
		t.Fatalf("stdout = %q, want it to say another pass is running", out.String())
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
	if code := run([]string{"tick"}, &out, &errb, host{getenv: func(string) string { return "" }}); code != 1 {
		t.Fatalf("tick without home = %d, want 1", code)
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

// script writes an executable shell script into dir and returns its path.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestTickRunsMergePass runs the merge pass for a project with a policy, through a fake gh and
// a fake worklog on disk: no real GitHub, no merge, no vault.
func TestTickRunsMergePass(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
echo '{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}'
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n[projects.\"o/skipped\"]\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"worklog note --config /w/worklog.toml read {}", "gh api repos/o/r\n"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(string(calls), "skipped") {
		t.Errorf("a project with no policy was touched:\n%s", calls)
	}

	// A failing project is reported and makes the tick fail.
	bad := script(t, bin, "gh", "echo boom >&2; exit 1\n")
	h.lookPath = func(string) (string, error) { return bad, nil }
	errb.Reset()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "auto-merge o/r") {
		t.Fatalf("tick = %d %q, want 1 naming the project", code, errb.String())
	}
}

// TestTickWithoutPolicyLooksNothingUp needs neither gh nor the worklog.
func TestTickWithoutPolicyLooksNothingUp(t *testing.T) {
	t.Parallel()
	h := testHost(t.TempDir())
	h.lookPath = func(name string) (string, error) { return "", errors.New("looked up " + name) }
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
}
