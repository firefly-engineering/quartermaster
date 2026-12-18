package main

import (
	"bytes"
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
