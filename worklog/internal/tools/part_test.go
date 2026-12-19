package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
)

const (
	part1 = "### ✅ Part 1 — Agent batch: login page, done\n\n" +
		"- ✅ [web#12](https://github.com/acme/web/issues/12) login form, PR up.\n- [ ] Check the preview deploy by hand\n"
	part1End    = "- [ ] Check the preview deploy by hand\n"
	nextLogin   = "2. Review the login stack · 20 min · [[#^login-stack|details]]\n"
	infraRemain = "## ⏳ acme/infra\n\n### ⏳ What remains\n"
	processEnd  = "- [x] Clean the stale workspaces\n"
	sessionItem = "##### ⬜ [web#14](https://github.com/acme/web/issues/14): which session store?\n\n" +
		"Unblocks #15. Cost: 10 min. Route: `/grill-with-docs`.\n" +
		"[▶ grill in web](obsidian://shell-commands/?vault=worklog&execute=abc&_date=2026-10-16&_item=session-store) ^session-store\n\n" +
		"> [!prompt]- Prompt sent to web\n> ```herdr-prompt id=session-store to=web\n" +
		"> /grill-with-docs https://github.com/acme/web/issues/14\n> ```\n\n"
)

func TestPartWrite(t *testing.T) {
	t.Parallel()
	t.Run("a new Part, after the last one", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), true)
		out, err := d.partWrite(t.Context(), PartWriteInput{
			Repo: "acme/web", N: 2, Kind: "Land", Title: "stack merged", Icon: "✅", Body: "- merged [web#12](https://github.com/acme/web/pull/12)\n",
		})
		if err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, part1End, part1End+"\n### ✅ Part 2 — Land: stack merged\n\n- merged [web#12](https://github.com/acme/web/pull/12)\n"))
		if !out.Created || out.Repo != "acme/web" || out.Part.N != 2 || out.Part.Icon != "✅" ||
			out.Part.Body != "- merged [web#12](https://github.com/acme/web/pull/12)" {
			t.Errorf("out %+v", out)
		}
		if log := d.jj(t, "log", "--no-graph", "-r", "@-", "-T", "description"); !strings.HasPrefix(log,
			"worklog(2026-10-16): part_write: add acme/web, Part 2 — Land\n") {
			t.Errorf("commit %q", log)
		}
	})
	t.Run("a Part rewritten whole, with an anchor", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		out, err := d.partWrite(t.Context(), PartWriteInput{
			Repo: "acme/web", N: 1, Kind: "Agent batch", Title: "login page, in review", Icon: "🔍", Body: "Wave 1 is up. ^wave1",
		})
		if err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, part1, "### 🔍 Part 1 — Agent batch: login page, in review\n\nWave 1 is up. ^wave1\n"))
		if out.Created || out.Part.Title != "login page, in review" {
			t.Errorf("out %+v", out)
		}
	})
	t.Run("the first Part of a project, before What remains", func(t *testing.T) {
		t.Parallel()
		d := fixtureDeps(t, settled(t), false)
		if _, err := d.partWrite(t.Context(), PartWriteInput{Repo: "acme/infra", N: 1, Kind: "Human session", Title: "unblock", Icon: "🔄"}); err != nil {
			t.Fatal(err)
		}
		d.checkNote(t, edited(t, infraRemain, "## ⏳ acme/infra\n\n### 🔄 Part 1 — Human session: unblock\n\n### ⏳ What remains\n"))
	})
}

func TestPartWriteRefuses(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, settled(t), false)
	ok := PartWriteInput{Repo: "acme/web", N: 2, Kind: "Land", Icon: "✅"}
	with := func(f func(*PartWriteInput)) PartWriteInput { in := ok; f(&in); return in }
	for _, c := range []struct {
		in  PartWriteInput
		msg string
	}{
		{with(func(in *PartWriteInput) { in.Icon = "⬜" }), "part icon"},
		{with(func(in *PartWriteInput) { in.Kind = "Meeting" }), "part kind"},
		{with(func(in *PartWriteInput) { in.N = 0 }), "part number"},
		{with(func(in *PartWriteInput) { in.Title = "a\nb" }), "one line"},
		{with(func(in *PartWriteInput) { in.Body = "Done.\n\n## Elsewhere\n" }), "no heading"},
		{with(func(in *PartWriteInput) { in.Body = "- ✅ shipped ^shipped\n" }), "work item"},
		{with(func(in *PartWriteInput) { in.Body = "Again. ^login-stack\n" }), "duplicate"},
		// A box whose id the note holds elsewhere: action_upsert moves a manual action.
		{PartWriteInput{Repo: "acme/web", N: 1, Kind: "Land", Icon: "✅", Body: "- [ ] Approve the design doc ^design-doc"}, "duplicate"},
	} {
		if _, err := d.partWrite(t.Context(), c.in); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.msg)
		}
	}
	d.checkNote(t, settled(t))
}

// TestPartWriteKeepsTicks: a rewrite that unticks a box ticked in the Part is refused.
func TestPartWriteKeepsTicks(t *testing.T) {
	t.Parallel()
	d := fixtureDeps(t, edited(t, "- [ ] Check the preview deploy by hand", "- [x] Check the preview deploy by hand"), false)
	_, err := d.partWrite(t.Context(), PartWriteInput{Repo: "acme/web", N: 1, Kind: "Agent batch", Icon: "✅", Body: "- [ ] Check the preview deploy by hand"})
	if !errors.Is(err, engine.ErrUntick) {
		t.Errorf("err %v, want %v", err, engine.ErrUntick)
	}
}

func TestProcessSet(t *testing.T) {
	t.Parallel()
	const first = "- File a ticket for the slow CI cache\n"
	d := fixtureDeps(t, settled(t), false)
	ctx := t.Context()
	out, err := d.processSet(ctx, ProcessSetInput{Text: "Keep PRs small"})
	if err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, processEnd, processEnd+"- Keep PRs small\n"))
	if len(out.Process) != 2 || out.Process[1].Text != "Keep PRs small" {
		t.Errorf("out %+v", out)
	}
	if _, err := d.processSet(ctx, ProcessSetInput{Entry: 1, Text: "Ticket the slow CI cache"}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, processEnd, processEnd+"- Keep PRs small\n", first, "- Ticket the slow CI cache\n"))
	if _, err := d.processSet(ctx, ProcessSetInput{Entry: 1, Settle: true}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, processEnd, processEnd+"- Keep PRs small\n", first, ""))

	for _, in := range []ProcessSetInput{
		{Entry: 5, Text: "x"}, {Settle: true}, {Entry: 1, Settle: true, Text: "x"}, {Text: " "}, {Text: "[ ] a box"}, {Entry: -1, Text: "x"},
	} {
		if _, err := d.processSet(ctx, in); err == nil {
			t.Errorf("%+v: no error", in)
		}
	}
	d.checkNote(t, edited(t, processEnd, processEnd+"- Keep PRs small\n", first, ""))
}

// TestProcessSetDash adds an entry in place of Process's `- —`, and settles it back.
func TestProcessSetDash(t *testing.T) {
	t.Parallel()
	const process = "## Process\n\n- File a ticket for the slow CI cache\n- [ ] Ask about the cache budget\n" + processEnd
	d := fixtureDeps(t, edited(t, process, "## Process\n\n- —\n"), false)
	if _, err := d.processSet(t.Context(), ProcessSetInput{Text: "Keep PRs small"}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, process, "## Process\n\n- Keep PRs small\n"))
	if _, err := d.processSet(t.Context(), ProcessSetInput{Entry: 1, Settle: true}); err != nil {
		t.Fatal(err)
	}
	d.checkNote(t, edited(t, process, "## Process\n\n- —\n"))
}
