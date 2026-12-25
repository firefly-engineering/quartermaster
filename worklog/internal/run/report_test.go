package run

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// sandboxedWS is a checkout whose report file holds report ("" writes none).
func sandboxedWS(t *testing.T, report string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		if err := os.MkdirAll(filepath.Join(ws, publish.ReportDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

const waitingReport = `{"state":"WAITING","summary":"question: [which](https://x.example) db?"}`

// A symlinked report, or one bigger than the cap, is refused without being read through.
func TestReadReportFileRefusals(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, "")
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(waitingReport), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, publish.ReportDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, publish.ReportFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := readReportFile(ws); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("err %v", err)
	}
	big := sandboxedWS(t, strings.Repeat("x", publish.MaxReportSize*2))
	data, err := readReportFile(big)
	if err != nil || len(data) != publish.MaxReportSize+1 {
		t.Errorf("read %d bytes, %v", len(data), err)
	}
	if _, err := publish.ParseReport(data, nil); err == nil {
		t.Error("oversized report parsed")
	}
}

// The clone's own config is the worker's: a core.fsmonitor in it must never run, and its bookmark
// is still found.
func TestBookmarkCheckNeverRunsTheCloneConfig(t *testing.T) {
	t.Parallel()
	gitExe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	ws := filepath.Join(root, "o", "r", "issue-1")
	project := filepath.Join(root, "main")
	marker := filepath.Join(root, "marker")
	script := filepath.Join(root, "fsmonitor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{ws, project} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := exectest.VCSEnv(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), gitExe, args...)
		cmd.Dir, cmd.Env = ws, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "x")
	git("branch", "feat")
	git("config", "core.fsmonitor", script)
	d := Deps{Git: Command("git", hosttools.Program(gitExe, env)), Projects: config.Projects{Root: root}}
	if err := d.bookmarkOf(t.Context(), ws, "feat"); err != nil {
		t.Errorf("feat: %v", err)
	}
	if err := d.bookmarkOf(t.Context(), ws, "nope"); err == nil {
		t.Error("nope accepted")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the clone's fsmonitor ran")
	}
}
