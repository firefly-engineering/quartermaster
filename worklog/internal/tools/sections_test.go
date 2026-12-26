package tools

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// A note written before the day sections gains them by day_sections alone, once.
func TestDaySectionsOfAnEarlierNote(t *testing.T) {
	t.Parallel()
	const old = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n" +
		"| B (o/r) | b | ✅ done |\n\n## ✅ o/r\n\n### ✅ Part 1 — Land: x\n\n- done\n"
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": old}, true)
	if _, err := d.dayOpen(t.Context(), DayOpenInput{}); err != nil {
		t.Fatal(err)
	}
	if got := d.note(t, "2026-10-16"); got != old {
		t.Fatalf("opening today changed an earlier note:\n%s", got)
	}

	out, err := d.daySectionsAdd(t.Context(), DaySectionsInput{Date: "2026-10-16"})
	if err != nil || !out.Changed || !out.Committed {
		t.Fatalf("got %+v, %v", out, err)
	}
	got := d.note(t, "2026-10-16")
	if strings.Count(got, sections) != 1 || strings.Replace(got, sections, "", 1) != old {
		t.Fatalf("the sections are not all that was added:\n%s", got)
	}
	if !strings.Contains(got, "✅ done |\n"+sections+"\n## ✅ o/r\n") {
		t.Errorf("the sections are not right under the objectives:\n%s", got)
	}

	if out, err = d.daySectionsAdd(t.Context(), DaySectionsInput{Date: "2026-10-16"}); err != nil || out.Changed {
		t.Errorf("a second run: %+v, %v", out, err)
	}
	for _, date := range []string{"", "2026-10-15", "nope"} {
		if _, err := d.daySectionsAdd(t.Context(), DaySectionsInput{Date: date}); err == nil {
			t.Errorf("date %q is not refused", date)
		}
	}
}

// A note of the old layout takes them too, under its objectives.
func TestDaySectionsOfAnOldLayoutNote(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	if _, err := d.daySectionsAdd(t.Context(), DaySectionsInput{Date: "2026-10-16"}); err != nil {
		t.Fatal(err)
	}
	if got := d.note(t, "2026-10-16"); !strings.Contains(got, "waits on the vendor |\n"+sections+"\n## Next\n") {
		t.Errorf("note:\n%s", got)
	}
}

// Only the sections a note lacks are added, each in its place.
func TestAddDaySectionsFillsAGap(t *testing.T) {
	t.Parallel()
	const head = "# Worklog — 2026-10-19\n"
	src := []byte(head + "\n## Opened\n\nmine\n\n## 🔄 acme/web\n")
	n, err := note.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	_, out, err := addDaySections(n, src)
	want := head + "\n## Landed\n\n![[Work items.base#Landed]]\n\n## Opened\n\nmine\n\n" +
		"## Still moving\n\n![[Work items.base#Still moving]]\n\n## 🔄 acme/web\n"
	if err != nil || string(out) != want {
		t.Errorf("%v, got:\n%s", err, out)
	}
}

// The first Part of the day goes under the sections, and a note with them reads as before.
func TestDaySectionsWithAPart(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	if _, err := d.partWrite(t.Context(), PartWriteInput{Repo: "acme/web", N: 1, Kind: "Land", Icon: "✅", Body: "- done"}); err != nil {
		t.Fatal(err)
	}
	if got := d.note(t, "2026-10-19"); !strings.Contains(got, sections+"\n## ✅ acme/web\n") {
		t.Errorf("note:\n%s", got)
	}
	out, err := d.dayRead(t.Context(), DayReadInput{})
	if err != nil || len(out.Errors) != 0 || len(out.Note.Projects) != 1 {
		t.Errorf("day_read: %+v, %v", out, err)
	}
}
