package record

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

func TestPRIn(t *testing.T) {
	t.Parallel()
	for summary, want := range map[string]string{
		"[integral#672](https://github.com/sigma/integral/pull/672): CI green ([run](https://github.com/sigma/integral/actions/runs/5))": "https://github.com/sigma/integral/pull/672",
		"https://github.com/o/r/pull/376": "https://github.com/o/r/pull/376",
		"<https://github.com/o/r/pull/9>": "https://github.com/o/r/pull/9",
		"carries [r#671](https://github.com/o/r/issues/671) and [r#670](https://github.com/o/r/pull/670)": "https://github.com/o/r/pull/670",
		"`https://github.com/o/r/pull/1` in code":                                                         "",
		"[run](https://github.com/o/r/actions/runs/5)":                                                    "",
		"question: which tier?":                                                                           "",
		"":                                                                                                "",
	} {
		if got := PRIn(summary); got != want {
			t.Errorf("PRIn(%q) = %q, want %q", summary, got, want)
		}
	}
}

func TestMoveToReviewSetsPRFromTheSummary(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "x", State: note.InProgress}
	if err := r.Move(note.InReview, "[r#5](https://github.com/o/r/pull/5): CI green", "2026-12-20"); err != nil {
		t.Fatal(err)
	}
	if r.PR != "https://github.com/o/r/pull/5" {
		t.Errorf("pr = %q", r.PR)
	}
	kept := &Record{ID: "y", State: note.InProgress, PR: "o/r#4"}
	if err := kept.Move(note.InReview, "[r#5](https://github.com/o/r/pull/5)", "2026-12-20"); err != nil {
		t.Fatal(err)
	}
	if kept.PR != "o/r#4" {
		t.Errorf("a set pr was replaced: %q", kept.PR)
	}
}
