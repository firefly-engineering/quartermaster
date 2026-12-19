package tools

import (
	"encoding/json"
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

func TestWriteNeedsANote(t *testing.T) {
	t.Parallel()
	d := newDeps(t, friday, nil, false)
	if _, err := d.statusSet(t.Context(), StatusSetInput{Text: "x"}); err == nil || !strings.Contains(err.Error(), "day_open") {
		t.Errorf("err %v", err)
	}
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

const (
	sentBucket = "#### — Sent to other repos\n\n- —\n"
	infraChase = "#### ⏳ Outside input: chase\n\n- ⏳ Vendor credential for the v3 runner, asked Tuesday ^vendor-cred\n"
	loginStack = "- 🔍 [web#12](https://github.com/acme/web/pull/12) login stack, in review ^login-stack\n"
	wave2      = "- Wave 2 after the stack lands.\n"
)

// SummarySepText is the separator as an error quotes it.
const SummarySepText = `" — "`

const (
	row1 = "| Bring the build cache online (acme/infra) | offline | defer: hardware |\n"
	row2 = "| [web#9](https://github.com/acme/web/issues/9) flaky test | open | keep |\n"
	row5 = "| Write the onboarding doc \\| draft | started | |\n"
)

func TestCarryOverVerdict(t *testing.T) {
	t.Parallel()
	t.Run("defer", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		out, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 1, Verdict: "defer", Reason: "hardware still out"})
		if err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, row1, "| Bring the build cache online (acme/infra) | offline | defer: hardware still out |\n"))
		if out.Row.Verdict != "defer: hardware still out" || out.Kept != nil {
			t.Errorf("out %+v", out)
		}
	})
	t.Run("drop, a pipe in the item kept escaped", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		if _, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 5, Verdict: "drop", Reason: "superseded"}); err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, row5, "| Write the onboarding doc \\| draft | started | drop: superseded |\n"))
	})
	t.Run("keep moves it into its bucket", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		out, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 2, Verdict: "keep", Reason: "in scope",
			Item: &ItemFields{ID: "flaky", Repo: "acme/web", Bucket: "Agent queue", Route: new("/implement")}})
		if err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t,
			wave2, wave2+"- ⬜ [web#9](https://github.com/acme/web/issues/9) flaky test · Route: `/implement` ^flaky\n",
			row2, "| [web#9](https://github.com/acme/web/issues/9) flaky test | open | keep: in scope |\n"))
		if out.Kept == nil || out.Kept.Item.ID != "flaky" || out.Kept.Bucket != "Agent queue" {
			t.Errorf("out %+v", out)
		}
	})
	t.Run("keep takes a null ref, cost or route as absent", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		var in CarryOverVerdictInput
		if err := json.Unmarshal([]byte(`{"row": 2, "verdict": "keep", "item": {"id": "flaky", "repo": "acme/web",
			"bucket": "Agent queue", "ref": null, "cost": null, "route": null}}`), &in); err != nil {
			t.Fatal(err)
		}
		if _, err := d.carryOverVerdict(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t,
			wave2, wave2+"- ⬜ [web#9](https://github.com/acme/web/issues/9) flaky test ^flaky\n",
			row2, "| [web#9](https://github.com/acme/web/issues/9) flaky test | open | keep |\n"))
	})
	t.Run("keep with no title takes the old item's title, ref, cost and route", func(t *testing.T) {
		t.Parallel()
		const (
			old = "- ⬜ [web#9](https://github.com/acme/web/issues/9): flaky test · 20 min · Route: `/implement` — fails on CI ^flaky\n"
			row = "| [web#9](https://github.com/acme/web/issues/9): flaky test · 20 min · Route: `/implement` — fails on CI " +
				"(acme/web) [[2026-10-15#^flaky\\|^flaky]] | ⬜ TODO in Agent queue | |\n"
			kept = "| [web#9](https://github.com/acme/web/issues/9): flaky test · 20 min · Route: `/implement` — fails on CI " +
				"(acme/web) [[2026-10-15#^flaky\\|^flaky]] | ⬜ TODO in Agent queue | keep |\n"
		)
		prev := "# Worklog — 2026-10-15\n\n**18:00 UTC:** done.\n\n## ⬜ acme/web\n\n### ⬜ What remains\n\n" +
			"#### ⬜ Agent queue\n\n" + old + "\n## Process\n\n- —\n"
		for _, c := range []struct {
			name string
			cost *string
			want string
		}{
			{"all from the old item", nil, "- ⬜ [web#9](https://github.com/acme/web/issues/9): flaky test · 20 min · Route: `/implement` ^flaky\n"},
			{"a given cost wins", new("5 min"), "- ⬜ [web#9](https://github.com/acme/web/issues/9): flaky test · 5 min · Route: `/implement` ^flaky\n"},
		} {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				d := newDeps(t, friday, map[string]string{
					fixtureDate + ".md": edited(t, row2, row), "2026-10-15.md": prev, shellCommandsData: shellCommands,
				}, false)
				if _, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 2, Verdict: "keep",
					Item: &ItemFields{ID: "flaky", Repo: "acme/web", Bucket: "Agent queue", Cost: c.cost}}); err != nil {
					t.Fatal(err)
				}
				d.checkNote(t, edited(t, wave2, wave2+c.want, row2, kept))
			})
		}
	})
	t.Run("keep with no title of a row with no work item behind it takes the row text", func(t *testing.T) {
		t.Parallel()
		const row = "| Rotate the key (acme/web) [[2026-10-15#^rotate\\|^rotate]] | TODO, manual action in Your actions | |\n"
		prev := "# Worklog — 2026-10-15\n\n**18:00 UTC:** done.\n\n## ⬜ acme/web\n\n### ⬜ What remains\n\n" +
			"#### ⬜ Your actions\n\n- [ ] Rotate the key ^rotate\n\n## Process\n\n- —\n"
		d := newDeps(t, friday, map[string]string{
			fixtureDate + ".md": edited(t, row2, row), "2026-10-15.md": prev, shellCommandsData: shellCommands,
		}, false)
		if _, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 2, Verdict: "keep",
			Item: &ItemFields{ID: "rotate-key", Repo: "acme/web", Bucket: "Agent queue"}}); err != nil {
			t.Fatal(err)
		}
		if got := d.note(t, fixtureDate); !strings.Contains(got, wave2+
			"- ⬜ Rotate the key (acme/web) [[2026-10-15#^rotate\\|^rotate]] ^rotate-key\n") {
			t.Errorf("note:\n%s", got)
		}
	})
	t.Run("keep of an item already in the note records the verdict", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		if _, err := d.carryOverVerdict(t.Context(), CarryOverVerdictInput{Row: 1, Verdict: "keep",
			Item: &ItemFields{ID: "vendor-cred"}}); err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, row1, "| Bring the build cache online (acme/infra) | offline | keep |\n"))
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		for _, in := range []CarryOverVerdictInput{
			{Row: 1, Verdict: "keep"},
			{Row: 1, Verdict: "defer", Item: &ItemFields{ID: "x"}},
			{Row: 1, Verdict: "drop"},
			{Row: 1, Verdict: "maybe"},
			{Row: 6, Verdict: "defer"},
			{Row: 0, Verdict: "defer"},
			{Row: 1, Verdict: "keep", Item: &ItemFields{ID: "x", Repo: "acme/infra"}},
			{Row: 1, Verdict: "keep", Item: &ItemFields{ID: "x"}},
		} {
			if _, err := d.carryOverVerdict(t.Context(), in); err == nil {
				t.Errorf("%+v: no error", in)
			}
		}
		d.checkNote(t, settled(t))
	})
}
