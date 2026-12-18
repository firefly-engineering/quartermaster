package worklog_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
)

// TestRealWorklog runs the client against the real worklog binary, built from this repo, on a
// vault in a temp directory and a temp config: the CLI contract, not a fake of it. The vault
// is no jj repo, so the worklog writes the note and skips the commit (spec §7).
func TestRealWorklog(t *testing.T) {
	t.Parallel()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not available to build the worklog")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "worklog")
	build := exec.CommandContext(t.Context(), goBin, "build", "-o", bin, "github.com/firefly-engineering/quartermaster/worklog/cmd/worklog")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the worklog: %v\n%s", err, out)
	}

	repo := filepath.Join(tmp, "vault-repo")
	vault := filepath.Join(repo, "worklog")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(tmp, "worklog.toml")
	if err := os.WriteFile(cfg, []byte("[vault]\nrepo = "+strconv.Quote(repo)+"\ndir = \"worklog\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	src := "# Worklog — " + today + "\n\n## ⬜ o/r\n\n### ✅ Part 1 — Human session: earlier\n\n- done\n\n### ⬜ What remains\n\n#### ⬜ Agent queue\n\n" +
		"##### 🔄 Go\n\nGo. <!-- qm pane=s/b ws=/w/o/r/issue-7 --> ^a\n\n" +
		"##### 🔄 Session only\n\nGo. <!-- qm pane=s/c --> ^b\n"
	notePath := filepath.Join(vault, today+".md")
	if err := os.WriteFile(notePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"HOME=" + tmp} // the worklog reads nothing of the developer's
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		return command.Run(ctx, bin, "", env, args)
	}
	c := worklog.New(run, cfg)

	p, err := c.Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Branches) != 1 || !p.Branches["issue-7"] || p.NextPart != 2 {
		t.Fatalf("project = %+v, want branch issue-7 only and next Part 2", p)
	}

	err = c.WritePart(t.Context(), worklog.Part{Repo: "o/r", N: p.NextPart, Kind: "Land", Title: "Auto-merged", Icon: "✅",
		Body: "bosun merged #7 with merge-async on #7.\n- [o/r#7](https://github.com/o/r/pull/7) — passed checks; revert `abc123`"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "### ✅ Part 2 — Land: Auto-merged") || !strings.Contains(string(got), "revert `abc123`") {
		t.Fatalf("note after the write:\n%s", got)
	}
	// It parses: read it back, the new Part is counted and the marker survives.
	if p, err = c.Project(t.Context(), "o/r"); err != nil || p.NextPart != 3 || !p.Branches["issue-7"] {
		t.Fatalf("read back: %+v, %v", p, err)
	}
}
