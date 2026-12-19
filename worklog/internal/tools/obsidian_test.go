package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// obsidianFixture is the fixture note as Obsidian's table editor reformats it: every cell
// padded to its column's width, the separator row written as `| ----- | ----- |`, and a
// trailing row of blank cells under each table.
func obsidianFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "2026-10-16-obsidian.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustParse(t *testing.T, src string) *note.Note {
	t.Helper()
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return n
}

// TestObsidianReformatParses reads the same objectives and carry-over rows as the note
// before the reformat, and sees the blank rows as no rows.
func TestObsidianReformatParses(t *testing.T) {
	t.Parallel()
	want, got := mustParse(t, string(readFixture(t))), mustParse(t, obsidianFixture(t))

	cells := func(n *note.Note) (objs, carry [][]string) {
		for _, r := range n.Objectives.Rows {
			objs = append(objs, []string{r.Objective, r.DoneWhen, r.Progress, string(r.Icon)})
		}
		for _, r := range n.CarryOver.Rows {
			carry = append(carry, []string{r.Item, r.State, r.Verdict, r.RefNote, r.Ref})
		}
		return objs, carry
	}
	wo, wc := cells(want)
	go_, gc := cells(got)
	if len(wo) != 4 || len(wc) != 5 {
		t.Fatalf("the plain fixture has %d objectives and %d carry-over rows", len(wo), len(wc))
	}
	if !slices.EqualFunc(wo, go_, slices.Equal) {
		t.Errorf("objectives:\n got %q\nwant %q", go_, wo)
	}
	if !slices.EqualFunc(wc, gc, slices.Equal) {
		t.Errorf("carry-over:\n got %q\nwant %q", gc, wc)
	}
	if len(got.Objectives.Blank) != 1 || len(got.CarryOver.Blank) != 1 {
		t.Errorf("blank rows: objectives %v, carry-over %v", got.Objectives.Blank, got.CarryOver.Blank)
	}
}

// TestObjectiveSetOnObsidianReformat adds an objective to the reformatted note: it takes the
// blank row's place and nothing else changes, padding included.
func TestObjectiveSetOnObsidianReformat(t *testing.T) {
	t.Parallel()
	base := settledFrom(t, obsidianFixture(t))
	d := fixtureDeps(t, base, false)

	out, err := d.objectiveSet(t.Context(), ObjectiveSetInput{Objective: "Close the epic (acme/web)", DoneWhen: "done"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Row != 5 {
		t.Errorf("row %d, want 5", out.Row)
	}
	var blank string
	for _, l := range strings.Split(base, "\n") {
		if strings.HasPrefix(l, "|") && strings.Trim(l, "| ") == "" && strings.Contains(l, strings.Repeat(" ", 30)) {
			blank = l + "\n"
			break // the objectives table's: its first
		}
	}
	if blank == "" {
		t.Fatal("no blank row in the fixture")
	}
	want := strings.Replace(base, blank, "| Close the epic (acme/web) | done | ⬜ |\n", 1)
	d.checkNote(t, want)

	n := mustParse(t, d.note(t, fixtureDate))
	if len(n.Objectives.Blank) != 0 || len(n.Objectives.Rows) != 5 {
		t.Errorf("objectives after the write: %d rows, %d blank", len(n.Objectives.Rows), len(n.Objectives.Blank))
	}
	if len(n.CarryOver.Blank) != 1 {
		t.Errorf("the carry-over table is not the write's: %d blank rows", len(n.CarryOver.Blank))
	}
}

// TestObsidianBadRowStillFails keeps the error for a row that is not blank.
func TestObsidianBadRowStillFails(t *testing.T) {
	t.Parallel()
	src := strings.Replace(obsidianFixture(t), "✅ done ", "done    ", 1)
	_, err := note.Parse([]byte(src))
	if err == nil || !strings.Contains(err.Error(), "an objective's progress must start with a status icon") {
		t.Fatalf("Parse: %v", err)
	}
	line := 0
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, "Rotate the deploy key") {
			line = i + 1
		}
	}
	if !strings.Contains(err.Error(), "line "+strconv.Itoa(line)) {
		t.Errorf("the error does not name line %d: %v", line, err)
	}
}
