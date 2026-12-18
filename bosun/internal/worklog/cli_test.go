package worklog_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	src := "# Worklog — " + today + "\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n" +
		"| Ship the fix (o/r#9) | merged | 🔄 started |\n| Old (o/r#2) | merged | ✅ done |\n\n## ⬜ o/r\n\n### ✅ Part 1 — Human session: earlier\n\n- done\n\n### ⬜ What remains\n\n#### ⬜ Agent queue\n\n" +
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

	// Day: the objectives with their states, and every item with its ref, tier and markers.
	day, err := c.Day(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(day.Objectives) != 2 || day.Objectives[0].State != "IN_PROGRESS" || !strings.Contains(day.Objectives[0].Text, "o/r#9") || day.Objectives[1].State != "DONE" {
		t.Errorf("objectives %+v", day.Objectives)
	}
	if want := (worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "a", State: "IN_PROGRESS", Ws: "/w/o/r/issue-7", Pane: "s/b"}); !slices.Contains(day.Items, want) {
		t.Errorf("items %+v lack %+v", day.Items, want)
	}

	// UpsertItem: an implementation item with a ref and a tier, and a triage item with a prompt
	// and none; both in TODO, with no marker.
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "r-9", Repo: "o/r", Bucket: worklog.AgentQueue, Title: "Fix the thing",
		Ref: "o/r#9", Tier: "design"}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "triage-eng-1", Repo: "o/r", Bucket: worklog.AgentQueue, Title: "Triage ENG-1: which repo?",
		Tier: "design", Prompt: &worklog.Prompt{To: "o/r", Text: "Triage it.\n\n- o/r"}}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []worklog.Item{
		{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "r-9", State: "TODO", Ref: "o/r#9", Tier: "design"},
		{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "triage-eng-1", State: "TODO", Tier: "design"},
	} {
		if !slices.Contains(day.Items, want) {
			t.Errorf("items %+v lack %+v", day.Items, want)
		}
	}

	// Dispatch: the worklog accepts the input and finds the item, then fails to start an agent,
	// as it has no rex and no checkout here (and this test never starts one). The item stays as
	// it was: TODO, with no marker.
	for id, mode := range map[string]string{"r-9": worklog.Fresh, "triage-eng-1": worklog.Session} {
		err := c.Dispatch(t.Context(), id, mode)
		if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
			strings.Contains(err.Error(), "mode") || strings.Contains(err.Error(), "unknown") {
			t.Errorf("dispatch %s %s: %v, want the worklog's failure to start an agent", id, mode, err)
		}
	}
	if err := c.Dispatch(t.Context(), "nope", worklog.Fresh); err == nil || !strings.Contains(err.Error(), "no work item ^nope") {
		t.Errorf("dispatch of an item the note lacks: %v", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "r-9", State: "TODO", Ref: "o/r#9", Tier: "design"}) {
		t.Errorf("after the failed dispatch: %+v, %v", day.Items, err)
	}

	// Transition: the question, then its answer.
	if err := c.Transition(t.Context(), "triage-eng-1", "WAITING", "question: which repo?"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "triage-eng-1", State: "WAITING", Tier: "design"}) {
		t.Errorf("after WAITING: %+v, %v", day.Items, err)
	}
	if err := c.Transition(t.Context(), "triage-eng-1", "DONE", "answered: acme/ENG-1 belongs to o/r"); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(notePath)
	if err != nil || !strings.Contains(string(got), "Triage ENG-1: which repo?") || !strings.Contains(string(got), "answered: acme/ENG-1 belongs to o/r") {
		t.Errorf("note after the answer:\n%s", got)
	}

	// The item that asks, as the pass writes it: a title ending in the issue's URL, no ref, WAITING.
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "triage-eng-2", Repo: "o/r", Bucket: worklog.AgentQueue,
		Title: "ENG-2: lin 2 (https://linear.app/acme/issue/ENG-2)"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Transition(t.Context(), "triage-eng-2", "WAITING", "question: which repo?"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "triage-eng-2", State: "WAITING"}) {
		t.Errorf("the asking item: %+v, %v", day.Items, err)
	}

	// A day with no note is ErrNoNote: the CLI's text is all there is to match.
	empty := filepath.Join(tmp, "empty-repo")
	if err := os.MkdirAll(filepath.Join(empty, "worklog"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg2 := filepath.Join(tmp, "empty.toml")
	if err := os.WriteFile(cfg2, []byte("[vault]\nrepo = "+strconv.Quote(empty)+"\ndir = \"worklog\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := worklog.New(run, cfg2).Day(t.Context()); !errors.Is(err, worklog.ErrNoNote) {
		t.Errorf("Day with no note: %v, want ErrNoNote", err)
	}
}
