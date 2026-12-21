package tools

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Each write tool runs from the fixture note, as the day's note, to the expected bytes: the
// fixture with the tool's change spliced in, and nothing else.

// friday is the fixture's own day, at close.
var friday = time.Date(2026, 10, 16, 18, 5, 0, 0, time.UTC)

const fixtureDate = "2026-10-16"

// shellCommands sets up the ▶ buttons' command, with the id the fixture's buttons carry.
const shellCommands = `{"shell_commands":[{"id":"abc","platform_specific_commands":{"default":"worklog send {{vault_path}} {{_date}} {{_item}}"}}]}`

// fixtureDeps makes a vault holding the fixture note, on its own day, with buttons set up.
func fixtureDeps(t *testing.T, src string, jj bool) Deps {
	t.Helper()
	return newDeps(t, friday, map[string]string{fixtureDate + ".md": src, shellCommandsData: shellCommands}, jj)
}

// settled is the fixture as a write leaves it with no change of its own: two of its bucket
// icons are not the derived ones (spec §4.2).
func settled(t *testing.T) string {
	t.Helper()
	return settledFrom(t, string(readFixture(t)))
}

// settledFrom is src as a write leaves it, as settled is the fixture.
func settledFrom(t *testing.T, src string) string {
	t.Helper()
	for _, r := range [][2]string{{"#### ⬜ Your actions\n", yourActions}, {"#### 🔍 Agent queue\n", queue}} {
		if strings.Count(src, r[0]) != 1 {
			t.Fatalf("no %q in the fixture", r[0])
		}
		src = strings.Replace(src, r[0], r[1], 1)
	}
	return src
}

// edited is the settled fixture with each old string, which must occur once, replaced by its
// new one.
func edited(t *testing.T, oldNew ...string) string {
	t.Helper()
	return editedFrom(t, settled(t), oldNew...)
}

// editedFrom is src with each old string, which must occur once in it, replaced by its new one.
func editedFrom(t *testing.T, src string, oldNew ...string) string {
	t.Helper()
	for i := 0; i < len(oldNew); i += 2 {
		if c := strings.Count(src, oldNew[i]); c != 1 {
			t.Fatalf("%q occurs %d times in the base note", oldNew[i], c)
		}
		src = strings.Replace(src, oldNew[i], oldNew[i+1], 1)
	}
	return src
}

// checkNote compares the day's note with want, naming the first line they part on.
func (d Deps) checkNote(t *testing.T, want string) {
	t.Helper()
	if got := d.note(t, fixtureDate); got != want {
		t.Errorf("note differs:\n%s\ngot:\n%s", diffLine(want, got), got)
	}
}

func diffLine(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := range max(len(w), len(g)) {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return "line " + strconv.Itoa(i+1) + ":\n want " + wl + "\n  got " + gl
		}
	}
	return ""
}

const (
	statusLine  = "**17:40 UTC, close:** Friday. Web stack in review; infra waits on a credential.\n"
	queue       = "#### 🔄 Agent queue\n"
	yourActions = "#### 🔄 Your actions\n"
)

func TestStatusSet(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, settled(t), true)
	out, err := d.statusSet(t.Context(), StatusSetInput{Text: "Stack merged; infra still waits.", Label: "close"})
	if err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, statusLine, "**18:05 UTC, close:** Stack merged; infra still waits.\n"))
	if out.Status.Time != "18:05" || out.Status.Text != "**18:05 UTC, close:** Stack merged; infra still waits." ||
		!out.Committed || !out.Changed || out.Path == "" {
		t.Errorf("out %+v", out)
	}
	if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log, "worklog(2026-10-16): status_set: status at 18:05\n") {
		t.Errorf("commit %q", log)
	}

	// An explicit at wins over the clock; no label leaves it out.
	if _, err := d.statusSet(t.Context(), StatusSetInput{Text: "Closed.", At: "17:55"}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, statusLine, "**17:55 UTC:** Closed.\n"))

	for _, in := range []StatusSetInput{{Text: "x", At: "5pm"}, {Text: "x", At: "7:55"}, {Text: "a\nb"}, {Text: "x", Date: "16/10"}} {
		if _, err := d.statusSet(t.Context(), in); err == nil {
			t.Errorf("%+v: no error", in)
		}
	}
}

// TestStatusSetWritesMissing writes a status line under a title that has none.
func TestStatusSetWritesMissing(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, edited(t, statusLine+"\n", ""), false)
	if _, err := d.statusSet(t.Context(), StatusSetInput{Text: "Back."}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, statusLine, "**18:05 UTC:** Back.\n"))
}

func TestWriteNeedsANoteForOtherDates(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	for _, date := range []string{"2026-10-17", "2026-10-20"} {
		for name, call := range map[string]func() error{
			"status_set": func() error {
				_, err := d.statusSet(t.Context(), StatusSetInput{Date: date, Text: "x"})
				return err
			},
			"objective_set": func() error {
				_, err := d.objectiveSet(t.Context(), ObjectiveSetInput{Date: date, Objective: "A (o/r)", DoneWhen: "done"})
				return err
			},
			"part_write": func() error {
				_, err := d.partWrite(t.Context(), PartWriteInput{Date: date, Repo: "acme/web", N: 1, Kind: "Land", Icon: "✅"})
				return err
			},
			"process_set": func() error {
				_, err := d.processSet(t.Context(), ProcessSetInput{Date: date, Text: "Keep PRs small"})
				return err
			},
		} {
			if err := call(); err == nil || !strings.Contains(err.Error(), "no journal") {
				t.Errorf("%s (%s): err = %v, want no journal refusal", name, date, err)
			}
			if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", date+".md")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s (%s): created a journal on a refused write: %v", name, date, err)
			}
		}
	}
}

func TestLazyOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	prev := string(readFixture(t))
	commitCount := func(t *testing.T, d Deps) int {
		t.Helper()
		// Count commits after the initial "init" commit.
		out := d.jj(t, "log", "--no-graph", "-r", "root()..@-", "-T", `description.first_line() ++ "\n"`)
		var n int
		for line := range strings.Lines(out) {
			line = strings.TrimSpace(line)
			if line != "" && line != "init" && !strings.HasPrefix(line, "chore(vault): ignore ") {
				n++
			}
		}
		return n
	}

	t.Run("status_set", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, true)
		out, err := d.statusSet(ctx, StatusSetInput{Text: "Morning start.", Label: "unblock"})
		if err != nil {
			t.Fatal(err)
		}
		if !out.Opened || !out.Changed || !out.Committed {
			t.Fatalf("out = %+v, want opened, changed, committed", out)
		}
		if got := commitCount(t, d); got != 1 {
			t.Fatalf("commits = %d, want 1", got)
		}
		src := d.note(t, "2026-10-19")
		for _, want := range []string{
			"previous: \"[[2026-10-16]]\"",
			"**08:30 UTC, unblock:** Morning start.",
			objective1,
			objective4,
		} {
			if !strings.Contains(src, want) {
				t.Errorf("journal lacks %q:\n%s", want, src)
			}
		}
		// A second write on today's existing journal does not report opened.
		second, err := d.statusSet(ctx, StatusSetInput{Text: "Later."})
		if err != nil {
			t.Fatal(err)
		}
		if second.Opened {
			t.Fatalf("second write reported opened: %+v", second)
		}
	})

	t.Run("objective_set", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, true)
		out, err := d.objectiveSet(ctx, ObjectiveSetInput{Objective: "New goal (acme/web)", DoneWhen: "merged"})
		if err != nil {
			t.Fatal(err)
		}
		if !out.Opened || !out.Changed || !out.Committed || out.Row != 3 {
			t.Fatalf("out = %+v, want opened, changed, committed, row 3", out)
		}
		if got := commitCount(t, d); got != 1 {
			t.Fatalf("commits = %d, want 1", got)
		}
		src := d.note(t, "2026-10-19")
		for _, want := range []string{
			"**08:30 UTC, open:** Opened from 2026-10-16: 2 unmet objectives carried",
			objective1,
			objective4,
			"| New goal (acme/web) | merged | ⬜ |\n",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("journal lacks %q:\n%s", want, src)
			}
		}
	})

	t.Run("part_write", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, true)
		out, err := d.partWrite(ctx, PartWriteInput{
			Repo: "acme/web", N: 1, Kind: "Land", Title: "Auto-merged", Icon: "✅", Body: "- merged #12",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !out.Opened || !out.Created || !out.Changed || !out.Committed {
			t.Fatalf("out = %+v, want opened, created, changed, committed", out)
		}
		if got := commitCount(t, d); got != 1 {
			t.Fatalf("commits = %d, want 1", got)
		}
		src := d.note(t, "2026-10-19")
		for _, want := range []string{
			"projects:\n  - acme/web\n",
			"**08:30 UTC, open:** Opened from 2026-10-16: 2 unmet objectives carried",
			objective1,
			objective4,
			"## ✅ acme/web\n\n### ✅ Part 1 — Land: Auto-merged\n\n- merged #12\n",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("journal lacks %q:\n%s", want, src)
			}
		}
	})

	t.Run("process_set", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, true)
		out, err := d.processSet(ctx, ProcessSetInput{Text: "Keep PRs small"})
		if err != nil {
			t.Fatal(err)
		}
		if !out.Opened || !out.Changed || !out.Committed || len(out.Process) != 1 {
			t.Fatalf("out = %+v, want opened, changed, committed, 1 entry", out)
		}
		if got := commitCount(t, d); got != 1 {
			t.Fatalf("commits = %d, want 1", got)
		}
		src := d.note(t, "2026-10-19")
		for _, want := range []string{
			"**08:30 UTC, open:** Opened from 2026-10-16: 2 unmet objectives carried",
			objective1,
			objective4,
			"## Process\n\n- Keep PRs small\n",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("journal lacks %q:\n%s", want, src)
			}
		}
	})

	t.Run("explicit today date opens lazily", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
		out, err := d.statusSet(ctx, StatusSetInput{Date: "2026-10-19", Text: "Explicit today."})
		if err != nil || !out.Opened {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	})

	t.Run("whitespace-only note opens lazily", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev, "2026-10-19.md": " \n\t\n"}, false)
		out, err := d.partWrite(ctx, PartWriteInput{Repo: "acme/web", N: 1, Kind: "Human session", Icon: "🔄"})
		if err != nil || !out.Opened {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	})

	t.Run("failed edit leaves no journal", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
		if _, err := d.objectiveSet(ctx, ObjectiveSetInput{Row: 99, State: "DONE"}); err == nil {
			t.Fatal("expected error for row 99")
		}
		if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", "2026-10-19.md")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed edit left a journal: %v", err)
		}
	})

	t.Run("unparseable previous note refuses", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": "stray\n\n# Worklog — 2026-10-16\n"}, false)
		if _, err := d.statusSet(ctx, StatusSetInput{Text: "x"}); err == nil || !strings.Contains(err.Error(), "2026-10-16.md does not parse") {
			t.Fatalf("err = %v, want previous note parse error", err)
		}
		if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", "2026-10-19.md")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused write left a journal: %v", err)
		}
	})

	t.Run("day_open after lazy open adds nothing twice", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
		if _, err := d.partWrite(ctx, PartWriteInput{Repo: "acme/web", N: 1, Kind: "Agent batch", Title: "early", Icon: "🔄", Body: "- running"}); err != nil {
			t.Fatal(err)
		}
		// Refine one of the carried objectives before day_open runs.
		if _, err := d.objectiveSet(ctx, ObjectiveSetInput{Row: 1, DoneWhen: "PR merged", Reason: "narrowed"}); err != nil {
			t.Fatal(err)
		}
		opened, err := d.dayOpen(ctx, DayOpenInput{})
		if err != nil {
			t.Fatal(err)
		}
		if !opened.Prepared || opened.Added != 0 || len(opened.Objectives) != 2 || opened.Status.Label != "open" {
			t.Fatalf("day_open after lazy open: %+v", opened)
		}
		src := d.note(t, "2026-10-19")
		if strings.Count(src, "Ship the login page (acme/web)") != 1 || strings.Count(src, "Upgrade the runner (acme/infra)") != 1 {
			t.Fatalf("duplicate objectives:\n%s", src)
		}
		if !strings.Contains(src, "### 🔄 Part 1 — Agent batch: early") {
			t.Fatalf("day_open dropped the Part:\n%s", src)
		}
	})

	t.Run("reads stay reads", func(t *testing.T) {
		t.Parallel()
		d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
		read, err := d.dayRead(ctx, DayReadInput{})
		if err != nil || read.Note != nil {
			t.Fatalf("day_read: %+v, %v", read, err)
		}
		if _, err := d.attention(ctx, AttentionInput{}); err != nil {
			t.Fatalf("attention: %v", err)
		}
		if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", "2026-10-19.md")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read created a journal: %v", err)
		}
	})
}

const (
	objective1 = "| Ship the login page (acme/web) | [web#12](https://github.com/acme/web/issues/12) closed | 🔍 stack in review |\n"
	objective4 = "| Upgrade the runner (acme/infra) | runner on v3 | ⏳ waits on the vendor |\n"
)

func TestObjectiveSet(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, settled(t), false)
	ctx := t.Context()

	out, err := d.objectiveSet(ctx, ObjectiveSetInput{Objective: "Close the epic (acme/web)", DoneWhen: "#20 | #21 closed"})
	if err != nil {
		t.Fatal(err)
	}
	added := objective4 + "| Close the epic (acme/web) | #20 \\| #21 closed | ⬜ |\n"
	d.checkNote(t, edited(t, objective4, added))
	if out.Row != 5 || out.Objective.State != "TODO" || out.Objective.DoneWhen != "#20 \\| #21 closed" {
		t.Errorf("add: %+v", out)
	}

	// Refine: a new done-condition, stamped with the clock's time and the reason.
	refined := "| Ship the login page (acme/web) (refined 18:05 UTC: the PR is the unit) | [web#12](https://github.com/acme/web/pull/12) merged | 🔍 stack in review |\n"
	if _, err := d.objectiveSet(ctx, ObjectiveSetInput{
		Row: 1, DoneWhen: "[web#12](https://github.com/acme/web/pull/12) merged", Reason: "the PR is the unit",
	}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, objective4, added, objective1, refined))

	// Refine again, at a time the user gave: the stamp is replaced, not stacked.
	reworded := "| Ship the login page and its tests (acme/web) (refined 17:50 UTC: tests count) | [web#12](https://github.com/acme/web/pull/12) merged | 🔍 stack in review |\n"
	if _, err := d.objectiveSet(ctx, ObjectiveSetInput{
		Row: 1, Objective: "Ship the login page and its tests (acme/web)", Reason: "tests count", At: "17:50",
	}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, objective4, added, objective1, reworded))

	// Settle: the stamp stays when the objective does not change.
	out, err = d.objectiveSet(ctx, ObjectiveSetInput{Row: 1, State: "DONE", Progress: "merged"})
	if err != nil {
		t.Fatal(err)
	}
	settled := strings.Replace(reworded, "🔍 stack in review", "✅ merged", 1)
	d.checkNote(t, edited(t, objective4, added, objective1, settled))
	if out.Row != 1 || out.Objective.State != "DONE" {
		t.Errorf("settle: %+v", out)
	}

	for _, in := range []ObjectiveSetInput{
		{Row: 4, DoneWhen: "runner on v4"},                   // a refinement needs its reason
		{Row: 4, Reason: "why"},                              // a reason with nothing refined
		{Row: 4, State: "DONE", Progress: "v3", At: "17:00"}, // an at with nothing refined
		{Row: 4},                 // nothing to set
		{Row: 9, State: "DONE"},  // no such row
		{Row: -1, State: "DONE"}, // no such row
		{Row: 2, State: "DONE!"}, // no such state
		{Objective: "x (o/r)"},   // a new one needs done_when
		{Objective: "x (o/r)", DoneWhen: "y", State: "DROPPED"}, // a drop says why
		{Objective: "x (o/r)", DoneWhen: "y", Reason: "z"},      // nothing to refine
	} {
		if _, err := d.objectiveSet(ctx, in); err == nil {
			t.Errorf("%+v: no error", in)
		}
	}
	d.checkNote(t, edited(t, objective4, added, objective1, settled))
}

// SummarySepText is the separator as an error quotes it.
const SummarySepText = `" — "`
