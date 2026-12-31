package worklog_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pulse"
	"github.com/firefly-engineering/quartermaster/bosun/internal/tick"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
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
		"| Ship the fix (o/r#9) | merged | 🔄 started |\n| Old (o/r#2) | merged | ✅ done |\n\n## ⬜ o/r\n\n### ✅ Part 1 — Human session: earlier\n\n- done\n"
	notePath := filepath.Join(vault, today+".md")
	if err := os.WriteFile(notePath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	// The work items are records (spec §4.5): files of items/, with the dispatch marker as keys.
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	for id, rec := range map[string]string{
		"a":                  "state: IN_PROGRESS\nkind: issue\ntitle: Go\nrepo: o/r\npane: s/b\nws: /w/o/r/issue-7\n",
		"b":                  "state: IN_PROGRESS\nkind: issue\ntitle: Session only\nrepo: o/r\npane: s/c\n",
		"ir":                 "state: IN_REVIEW\nkind: issue\ntitle: In review\nrepo: o/r\npane: s/d\nws: /w/o/r/issue-8\n",
		"r-6":                "state: IN_PROGRESS\nkind: issue\ntitle: Claimed\nrepo: o/r\nref: o/r#6\ncreated: 2026-01-02\n",
		"r-5":                "state: DONE\nkind: issue\ntitle: Finished\nrepo: o/r\nref: o/r#5\nclosed: 2026-01-02\n",
		"beadwork-bw-a1b2-1": "state: IN_PROGRESS\nkind: issue\ntitle: Child task\nrepo: o/r\nref: beadwork:o/r/bw-a1b2.1\npane: s/e\nws: /w/o/r/bw-a1b2-1\n",
	} {
		if err := os.WriteFile(filepath.Join(vault, "items", id+".md"), []byte("---\n"+rec+"---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	env := []string{"HOME=" + tmp} // the worklog reads nothing of the developer's
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		return command.Run(ctx, bin, "", env, args)
	}
	t.Run("record round trip", func(t *testing.T) { recordRoundTrip(t, run) })
	t.Run("obsidian off", func(t *testing.T) { tickWithObsidianOff(t, bin) })
	c := worklog.New(run, cfg)

	p, err := c.Project(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Branches) != 3 || !p.Branches["issue-7"] || !p.Branches["issue-8"] || !p.Branches["bw-a1b2-1"] || p.NextPart != 2 {
		t.Fatalf("project = %+v, want branches issue-7, issue-8 and bw-a1b2-1 and next Part 2", p)
	}
	if len(p.Refs) != 1 || p.Refs["bw-a1b2-1"] != "beadwork:o/r/bw-a1b2.1" {
		t.Fatalf("refs = %v, want only the child task's", p.Refs)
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
	if want := (worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "a", Title: "Go", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/o/r/issue-7", Pane: "s/b"}}); !has(day.Items, want) {
		t.Errorf("items %+v lack %+v", day.Items, want)
	}

	// UpsertItem: an implementation item with a ref and a tier, and a triage item with a prompt
	// and none; both in TODO, with no marker. The upsert returns the record's id.
	r9, err := c.UpsertItem(t.Context(), worklog.NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "Fix the thing",
		Ref: "o/r#9", Tier: "design"})
	if err != nil || r9.ID != "r-9" {
		t.Fatalf("upsert of a ref: %+v, %v", r9, err)
	}
	if _, err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "which-repo-eng-1", Repo: "o/r", Kind: vocab.KindTriage, Title: "Triage ENG-1: which repo?",
		Tier: "design", Prompt: &worklog.Prompt{To: "o/r", Text: "Triage it.\n\n- o/r"}}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantR9 := worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "r-9", Title: "Fix the thing", State: "TODO", Ref: "o/r#9", Tier: "design"}
	for _, want := range []worklog.Item{wantR9,
		{Repo: "o/r", Kind: vocab.KindTriage, ID: "which-repo-eng-1", Title: "Triage ENG-1: which repo?", State: "TODO", Tier: "design"},
	} {
		if !has(day.Items, want) {
			t.Errorf("items %+v lack %+v", day.Items, want)
		}
	}
	// A record is read by ref or id in any state; one that does not exist is none.
	if it, ok, err := c.Record(t.Context(), worklog.RecordBy{Ref: "o/r#9"}); err != nil || !ok || !same(it, wantR9) {
		t.Errorf("record by ref: %+v %v %v", it, ok, err)
	}
	if _, ok, err := c.Record(t.Context(), worklog.RecordBy{ID: "r-10"}); err != nil || ok {
		t.Errorf("record of none: %v %v", ok, err)
	}

	// Dispatch: the worklog accepts the input and finds the item, then fails to start an agent,
	// as it has no rex and no checkout here (and this test never starts one). The item stays as
	// it was: TODO, with no marker.
	for id, mode := range map[string]string{"r-9": worklog.Fresh, "which-repo-eng-1": worklog.Session} {
		err := c.Dispatch(t.Context(), id, mode)
		if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
			strings.Contains(err.Error(), "mode") || strings.Contains(err.Error(), "unknown") || errors.Is(err, worklog.ErrClaimed) {
			t.Errorf("dispatch %s %s: %v, want the worklog's failure to start an agent", id, mode, err)
		}
	}
	if err := c.Dispatch(t.Context(), "nope", worklog.Fresh); err == nil || !strings.Contains(err.Error(), "no record nope") {
		t.Errorf("dispatch of an item the note lacks: %v", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, wantR9) {
		t.Errorf("after the failed dispatch: %+v, %v", day.Items, err)
	}

	// A claimed record is refused by the worklog, and the client says so: IN_PROGRESS here, and
	// DONE below.
	if err := c.Dispatch(t.Context(), "r-6", worklog.Fresh); !errors.Is(err, worklog.ErrClaimed) || !strings.Contains(err.Error(), "r-6 is IN_PROGRESS") {
		t.Errorf("dispatch of an IN_PROGRESS record: %v, want ErrClaimed", err)
	}

	// A batch: written with its members, which read back as its own. One that someone claims
	// meanwhile refuses the batch's dispatch, and the client says so.
	r20, err := c.UpsertItem(t.Context(), worklog.NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "In a batch", Ref: "o/r#20"})
	if err != nil {
		t.Fatal(err)
	}
	batch := worklog.NewBatch{ID: "wave-1", Repo: "o/r", Title: "Wave 1", Tier: "design", Prompt: "/mass-implement o/r #9 #20", Members: []string{"r-9", r20.ID}}
	wave, err := c.UpsertBatch(t.Context(), batch)
	if want := (worklog.Item{Repo: "o/r", Kind: vocab.KindBatch, ID: "wave-1", Title: "Wave 1", State: "TODO", Tier: "design"}); err != nil || !same(wave, want) {
		t.Fatalf("upsert of a batch: %+v, %v", wave, err)
	}
	if it, ok, err := c.Record(t.Context(), worklog.RecordBy{ID: r20.ID}); err != nil || !ok || it.Batch != "wave-1" {
		t.Errorf("the batch's member: %+v %v %v", it, ok, err)
	}
	if _, err := c.Transition(t.Context(), r20.ID, "IN_PROGRESS", "by hand"); err != nil {
		t.Fatal(err)
	}
	if err := c.Dispatch(t.Context(), wave.ID, worklog.Fresh); !errors.Is(err, worklog.ErrClaimed) || !strings.Contains(err.Error(), "r-20") {
		t.Errorf("dispatch of a batch with a claimed member: %v, want ErrClaimed naming it", err)
	}
	// The batch is dropped and r-9 is as it was, but for the mark.
	if _, err := c.Transition(t.Context(), wave.ID, "DROPPED", "test"); err != nil {
		t.Fatal(err)
	}

	// A budget event with no project: upserted with no repo, read back as an event record of no
	// project, and closed by id: day_read lists open records only, so it then leaves Day.
	const budgetTitle = "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes"
	if _, err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "bosun-budget", Kind: vocab.KindEvent, Title: budgetTitle}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil ||
		!has(day.Items, worklog.Item{Kind: vocab.KindEvent, ID: "bosun-budget", Title: budgetTitle, State: "TODO"}) {
		t.Errorf("the budget event's item: %+v, %v", day.Items, err)
	}
	if _, err := c.Transition(t.Context(), "bosun-budget", "DONE", "cleared: GitHub's rate-limit budget recovered"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || slices.ContainsFunc(day.Items, func(i worklog.Item) bool { return i.ID == "bosun-budget" }) {
		t.Errorf("after the close: %+v, %v", day.Items, err)
	}
	if b, err := os.ReadFile(filepath.Join(vault, "items", "bosun-budget.md")); err != nil || !strings.Contains(string(b), "state: DONE") ||
		!strings.Contains(string(b), "cleared: GitHub") || !strings.Contains(string(b), "budget recovered") {
		t.Errorf("the budget event's record: %v\n%s", err, b)
	}
	// A closed record is read back by id and by ref, which day_read cannot do, and a dispatch of
	// it is refused.
	for _, by := range []worklog.RecordBy{{ID: "bosun-budget"}, {ID: "r-5"}, {Ref: "o/r#5"}} {
		if it, ok, err := c.Record(t.Context(), by); err != nil || !ok || it.State != "DONE" {
			t.Errorf("the closed record %+v: %+v %v %v", by, it, ok, err)
		}
	}
	if err := c.Dispatch(t.Context(), "r-5", worklog.Fresh); !errors.Is(err, worklog.ErrClaimed) || !strings.Contains(err.Error(), "r-5 is DONE") {
		t.Errorf("dispatch of a DONE record: %v, want ErrClaimed", err)
	}

	// A private task: the item bosun makes for it, with the ref its `beadwork:` link, is upserted
	// as the record its ref names (`beadwork-bw-a1b2`), which the upsert returns, read back with
	// that ref, and dispatched fresh as a ref the worklog accepts: it gets as far as starting the
	// agent, which fails here (no rex, no checkout).
	bw, err := c.UpsertItem(t.Context(), worklog.NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "Make it fast",
		Ref: "beadwork:o/r/bw-a1b2", Tier: "design"})
	wantBW := worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "beadwork-bw-a1b2", Title: "Make it fast", State: "TODO", Ref: "beadwork:o/r/bw-a1b2", Tier: "design"}
	if err != nil || !same(bw, wantBW) {
		t.Fatalf("the private task's record: %+v, %v", bw, err)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, wantBW) {
		t.Errorf("the private task's item: %+v, %v", day.Items, err)
	}
	err = c.Dispatch(t.Context(), bw.ID, worklog.Fresh)
	if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
		strings.Contains(err.Error(), "mode") || strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "ref") {
		t.Errorf("dispatch of a private task's item: %v, want the worklog's failure to start an agent", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, wantBW) {
		t.Errorf("after the failed dispatch of the private task: %+v, %v", day.Items, err)
	}

	// DispatchWith: an IN_REVIEW item with a checkout, and an instruction. The worklog takes the
	// input, finds the item and its checkout, then fails to start an agent as it has no rex here
	// (nothing real starts); the item stays IN_REVIEW with its marker.
	review := worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "ir", Title: "In review", State: "IN_REVIEW", Dispatch: &vocab.Marker{Pane: "s/d", Ws: "/w/o/r/issue-8"}}
	if !has(day.Items, review) {
		t.Errorf("items %+v lack %+v", day.Items, review)
	}
	err = c.DispatchWith(t.Context(), "ir", worklog.Fresh, "Fix `lint`:\n\n- https://github.com/o/r/pull/8#discussion_r1 (a \"quote\")")
	if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
		strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "instruction") || strings.Contains(err.Error(), "is IN_REVIEW") {
		t.Errorf("dispatch of an IN_REVIEW item with an instruction: %v, want the worklog's failure to start an agent", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, review) {
		t.Errorf("after the failed re-dispatch: %+v, %v", day.Items, err)
	}

	// The record of handled evidence: a Part written whole, read back in Day with its lines as
	// written, and rewritten in place by its number.
	record := "bosun re-dispatched these items.\n\n- ir check `build / lint (ubuntu)` @ abc123\n- ir comment https://github.com/o/r/pull/8#discussion_r1"
	for _, body := range []string{record, record + "\n- ir check `test` @ def456"} {
		if err := c.WritePart(t.Context(), worklog.Part{Repo: "o/r", N: 3, Kind: "Agent batch", Title: "Unblocked", Icon: "🔄", Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	var unblocked []worklog.Part
	for _, pt := range day.Parts {
		if pt.Title == "Unblocked" {
			unblocked = append(unblocked, pt)
		}
	}
	if len(unblocked) != 1 || unblocked[0].Repo != "o/r" || unblocked[0].N != 3 || unblocked[0].Kind != "Agent batch" ||
		!strings.Contains(unblocked[0].Body, "- ir check `build / lint (ubuntu)` @ abc123\n- ir comment https://github.com/o/r/pull/8#discussion_r1\n- ir check `test` @ def456") {
		t.Errorf("parts %+v", day.Parts)
	}

	// Transition: the question, then its answer. It returns the record as written, which is the
	// one read back, with the phase the worklog gave the move.
	asking := worklog.Item{Repo: "o/r", Kind: vocab.KindTriage, ID: "which-repo-eng-1", Title: "Triage ENG-1: which repo?", State: "WAITING", Tier: "design", Summary: "question: which repo?", Phase: "question"}
	moved, err := c.Transition(t.Context(), "which-repo-eng-1", "WAITING", "question: which repo?")
	if err != nil || !same(moved, asking) {
		t.Fatalf("the transition returned %+v, %v, want %+v", moved, err, asking)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, asking) {
		t.Errorf("after WAITING: %+v, %v", day.Items, err)
	}
	if _, err := c.Transition(t.Context(), "which-repo-eng-1", "DONE", "answered: acme/ENG-1 belongs to o/r"); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(vault, "items", "which-repo-eng-1.md"))
	if err != nil || !strings.Contains(string(got), "Triage ENG-1: which repo?") || !strings.Contains(string(got), "answered: acme/ENG-1 belongs to o/r") {
		t.Errorf("record after the answer:\n%s", got)
	}

	// The item that asks, as the pass writes it: a title ending in the issue's URL, no ref, WAITING.
	if _, err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "which-repo-eng-2", Repo: "o/r", Kind: vocab.KindTriage,
		Title: "ENG-2: lin 2 (https://linear.app/acme/issue/ENG-2)"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Transition(t.Context(), "which-repo-eng-2", "WAITING", "question: which repo?"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || !has(day.Items, worklog.Item{Repo: "o/r", Kind: vocab.KindTriage, ID: "which-repo-eng-2", Title: "ENG-2: lin 2 (https://linear.app/acme/issue/ENG-2)", State: "WAITING", Summary: "question: which repo?", Phase: "question"}) {
		t.Errorf("the asking item: %+v, %v", day.Items, err)
	}

	// The triage pass's writes: a triage record with its route and prompt, which the worklog takes
	// a session dispatch of (failing here only to start the agent), and, once DONE, reopens as the
	// issue's work.
	triage := worklog.NewItem{Repo: "o/r", Kind: vocab.KindTriage, Title: "New issue", Ref: "o/r#30", Tier: "design",
		Route: "/triage", Prompt: &worklog.Prompt{To: "o/r", Text: "/triage https://github.com/o/r/issues/30\n\n| quoted"}}
	r30, err := c.UpsertItem(t.Context(), triage)
	if err != nil || r30.ID != "r-30" || r30.Kind != vocab.KindTriage {
		t.Fatalf("upsert of a triage: %+v, %v", r30, err)
	}
	if err := c.Dispatch(t.Context(), r30.ID, worklog.Session); err == nil || strings.Contains(err.Error(), "not work to start") || errors.Is(err, worklog.ErrClaimed) {
		t.Errorf("session dispatch of a triage: %v, want the worklog's failure to start an agent", err)
	}
	if _, err := c.Transition(t.Context(), r30.ID, "DONE", "settled"); err != nil {
		t.Fatal(err)
	}
	again, err := c.UpsertItem(t.Context(), worklog.NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "New issue", Ref: "o/r#30", Reopen: true, Unattended: true})
	if want := (worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "r-30", Title: "New issue", State: "TODO", Ref: "o/r#30"}); err != nil || !same(again, want) {
		t.Errorf("reopen: %+v, %v", again, err)
	}

	// The pulse: the first writes the block into a page the dashboard has not made yet, a second
	// with nothing changed leaves the page's bytes as they were.
	page := filepath.Join(vault, "Dashboard.md")
	told := worklog.Pulse{Cap: 4, Budgets: []worklog.Budget{{Account: "work", Windows: []worklog.Window{
		{Name: "5h", Used: 0.4, Elapsed: 0.5, Reset: time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)}}}}}
	if r, err := c.Pulse(t.Context(), told); err != nil || r.Result != "written" || r.Verdict != "quick unblock" {
		t.Fatalf("first pulse: %+v, %v", r, err)
	}
	first, err := os.ReadFile(page)
	if err != nil || !strings.Contains(string(first), "[!warning] quick unblock") || !strings.Contains(string(first), "<svg ") || !strings.Contains(string(first), "work 5h: 40% used of 50% elapsed") {
		t.Fatalf("the page after the pulse (%v):\n%s", err, first)
	}
	if r, err := c.Pulse(t.Context(), told); err != nil || r.Result != "unchanged" {
		t.Fatalf("second pulse: %+v, %v", r, err)
	}
	if again, err := os.ReadFile(page); err != nil || string(again) != string(first) {
		t.Errorf("an unchanged pulse rewrote the page (%v):\n%s", err, again)
	}

	// bosun's events, records of kind event: one upsert and one close. An unchanged one rewrites
	// nothing; a cleared one is DONE and no longer listed. The same event again finds the closed
	// record, which the worklog never reopens: the recorder reads it by id (record_read) and
	// takes the next, `-again-2`, then `-again-3`.
	eventTitle := `bosun's dispatch pass failed for o/new: dispatch: o/new: "quoted" (parens): a, b; fix the cause, the next tick retries`
	eventFile := filepath.Join(vault, "items", "bosun-error-o-new.md")
	flush := func(raise func(events.Sink)) error {
		t.Helper()
		var out strings.Builder
		rec := events.New(&out)
		raise(rec)
		return rec.Flush(t.Context(), c)
	}
	raiseErr := func(s events.Sink) { s.Raise(events.Event{Kind: events.Error, Repo: "o/new", Title: eventTitle}) }
	clearErr := func(s events.Sink) { s.Clear(events.Error, "o/new") }
	if err := flush(raiseErr); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := (worklog.Item{Repo: "o/new", Kind: vocab.KindEvent, ID: "bosun-error-o-new", Title: eventTitle, State: "TODO"}); !has(day.Items, want) {
		t.Errorf("event item: %+v", day.Items)
	}
	before, err := os.ReadFile(eventFile)
	if err != nil || !strings.Contains(string(before), "kind: event") {
		t.Fatalf("the event's record: %v\n%s", err, before)
	}
	if err := flush(raiseErr); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(eventFile); err != nil || string(after) != string(before) {
		t.Errorf("an unchanged event rewrote its record: %v\n%s", err, after)
	}
	if err := flush(clearErr); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || slices.ContainsFunc(day.Items, func(i worklog.Item) bool { return i.ID == "bosun-error-o-new" }) {
		t.Errorf("after the clear: %+v, %v", day.Items, err)
	}
	if got, err = os.ReadFile(eventFile); err != nil || !strings.Contains(string(got), "state: DONE") || !strings.Contains(string(got), "cleared: the pass ran without failing") {
		t.Errorf("record after the clear (%v):\n%s", err, got)
	}
	// The event again, and again after its clear: a new record each time, the closed ones kept.
	for _, id := range []string{"bosun-error-o-new-again-2", "bosun-error-o-new-again-3"} {
		if err := flush(raiseErr); err != nil {
			t.Fatal(err)
		}
		if it, ok, err := c.Record(t.Context(), worklog.RecordBy{ID: id}); err != nil || !ok || it.State != "TODO" || it.Kind != vocab.KindEvent {
			t.Errorf("the event again, %s: %+v %v %v", id, it, ok, err)
		}
		if err := flush(clearErr); err != nil {
			t.Fatal(err)
		}
		if it, ok, err := c.Record(t.Context(), worklog.RecordBy{ID: id}); err != nil || !ok || it.State != "DONE" {
			t.Errorf("the event cleared, %s: %+v %v %v", id, it, ok, err)
		}
	}

	// Rituals: a config with a failing project ritual, a passing global one and a failing
	// harness one runs the real checks; the states and the [tiers] table come back, and the note
	// gets the due ritual's record.
	rcfg := filepath.Join(tmp, "rituals.toml")
	falseBin, err := exec.LookPath("false") // the checks are absolute: the worklog's env has no PATH
	if err != nil {
		t.Skip("false is not available")
	}
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true is not available")
	}
	rtoml := "[vault]\nrepo = " + strconv.Quote(repo) + "\ndir = \"worklog\"\n" +
		"[[rituals]]\nname = \"gcloud\"\nscope = \"project:o/r\"\ncheck = [" + strconv.Quote(falseBin) + "]\naction = \"Log in.\"\n" +
		"[[rituals]]\nname = \"vpn\"\nscope = \"global\"\ncheck = [" + strconv.Quote(trueBin) + "]\naction = \"Connect.\"\n" +
		"[[rituals]]\nname = \"login\"\nscope = \"harness:claude\"\ncheck = [" + strconv.Quote(falseBin) + "]\naction = \"Sign in.\"\n"
	if err := os.WriteFile(rcfg, []byte(rtoml), 0o644); err != nil {
		t.Fatal(err)
	}
	rs, err := worklog.New(run, rcfg).Rituals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantStates := []worklog.Ritual{
		{Name: "gcloud", Scope: "project:o/r", Due: true, Why: "check failed"},
		{Name: "vpn", Scope: "global"},
		{Name: "login", Scope: "harness:claude", Due: true, Why: "check failed"},
	}
	if !slices.Equal(rs.States, wantStates) || len(rs.Models) != 1 || rs.Models[0].Channels[0].Harness != "claude" || len(rs.Qualifying("design")) != 1 {
		t.Errorf("rituals %+v, want %+v and the one model on claude", rs, wantStates)
	}
	if _, err := os.Stat(filepath.Join(vault, "items", "ritual-gcloud.md")); err != nil {
		t.Errorf("the due ritual's record: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vault, "items", "ritual-vpn.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a ritual that is not due has a record: %v", err)
	}

	// Linears and perimeters: the worklog's config declares the Linear mapping and accounts, and the verb returns them.
	lcfg := filepath.Join(tmp, "linear.toml")
	ltoml := "[vault]\nrepo = " + strconv.Quote(repo) + "\ndir = \"worklog\"\n" +
		"[harness.claude]\nkind = \"claude\"\n" +
		"[harness.claude-work]\nkind = \"claude\"\naccount = \"work\"\n" +
		"[account.work]\nreserved = true\n" +
		"[[model]]\nname = \"default\"\nchannels = [{ harness = \"claude\" }, { harness = \"claude-work\" }]\n" +
		"[tier_minimum]\ndefault = \"default\"\n" +
		"[linear.acme]\napi_key_command = [\"k\"]\n" +
		"[projects.\"w/*\"]\naccounts = [\"work\"]\n" +
		"[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\", project = \"Checkout\" }\n" +
		"[projects.\"o/s\"]\nlinear = { team = \"acme/OPS\" }\n" +
		"[projects.\"o/t\"]\nworkspace = \"t\"\n"
	if err := os.WriteFile(lcfg, []byte(ltoml), 0o644); err != nil {
		t.Fatal(err)
	}
	pcs, err := worklog.New(run, lcfg).Projects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkout := "Checkout"
	if l, ok := pcs.LinearFor("o/r"); !ok || !reflect.DeepEqual(l, worklog.Linear{Team: "acme/ENG", Project: &checkout}) {
		t.Errorf("LinearFor(o/r) = %+v, %v", l, ok)
	}
	if l, ok := pcs.LinearFor("o/s"); !ok || !reflect.DeepEqual(l, worklog.Linear{Team: "acme/OPS"}) {
		t.Errorf("LinearFor(o/s) = %+v, %v", l, ok)
	}
	if _, ok := pcs.LinearFor("o/t"); ok {
		t.Errorf("LinearFor(o/t) unexpectedly found")
	}
	if got, want := pcs.AccountsFor("w/app"), []string{"work"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(w/app) = %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("unconfigured/app"), []string{"claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(unconfigured/app) = %q, want %q", got, want)
	}

	// Refresh: the worklog's refresh runs over the records. Its env has no PATH, so no gh, rex or jj
	// is found and nothing real is asked: the verb answers, with no change, and is no error.
	rf, err := c.Refresh(t.Context(), []string{""})
	if err != nil || rf.Applied != 0 {
		t.Errorf("refresh: %+v, %v, want no change and no error", rf, err)
	}

	// A day with no journal still has its records (ADR 0021): the read lists them with no
	// objectives or Parts, and what a tick does with them, the upsert of a pick or an event and
	// a transition, needs no journal either.
	empty := filepath.Join(tmp, "empty-repo")
	if err := os.MkdirAll(filepath.Join(empty, "worklog", "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(empty, "worklog", "items", "r-4.md"), []byte("---\nstate: TODO\nkind: issue\ntitle: Backlog\nrepo: o/r\nref: o/r#4\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg2 := filepath.Join(tmp, "empty.toml")
	if err := os.WriteFile(cfg2, []byte("[vault]\nrepo = "+strconv.Quote(empty)+"\ndir = \"worklog\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nc := worklog.New(run, cfg2)
	nday, err := nc.Day(t.Context())
	if err != nil {
		t.Fatalf("Day with no journal: %v, want the records", err)
	}
	if want := (worklog.Item{Repo: "o/r", Kind: vocab.KindIssue, ID: "r-4", Title: "Backlog", State: "TODO", Ref: "o/r#4"}); len(nday.Items) != 1 || !same(nday.Items[0], want) || len(nday.Objectives) != 0 || len(nday.Parts) != 0 {
		t.Errorf("Day with no journal: %+v, want the one record and nothing of the journal", nday)
	}
	// The merge pass reads the project from its records: an IN_REVIEW record's `pr` is watched
	// with no journal, and what became of it is said on the record's summary, still with none.
	if err := os.WriteFile(filepath.Join(empty, "worklog", "items", "r-5.md"), []byte("---\nstate: IN_REVIEW\nkind: issue\ntitle: Review\nrepo: o/r\nref: o/r#5\npr: https://github.com/o/r/pull/50\nws: /w/o/r/odd-name\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	proj, err := nc.Project(t.Context(), "o/r")
	if err != nil || proj.Section || !maps.Equal(proj.PRs, map[int]string{50: "o/r#5"}) || len(proj.Watched) != 1 || proj.Watched[0].ID != "r-5" {
		t.Errorf("Project with no journal: %+v, %v, want the PR of r-5 and no section", proj, err)
	}
	if _, err := nc.Transition(t.Context(), "r-5", "IN_REVIEW", "bosun merged #50"); err != nil {
		t.Errorf("summary with no journal: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(empty, "worklog", "items", "r-5.md")); err != nil || !strings.Contains(string(b), "bosun merged #50") {
		t.Errorf("r-5 after the merge: %q, %v, want its summary", b, err)
	}
	pick, err := nc.UpsertItem(t.Context(), worklog.NewItem{Repo: "o/r", Kind: vocab.KindIssue, Title: "Pick", Ref: "o/r#11"})
	if err != nil || pick.ID != "r-11" {
		t.Fatalf("upsert with no journal: %+v, %v", pick, err)
	}
	ev, err := nc.UpsertItem(t.Context(), worklog.NewItem{ID: "bosun-budget", Kind: vocab.KindEvent, Title: "Low"})
	if err != nil || ev.ID != "bosun-budget" {
		t.Fatalf("event with no journal: %+v, %v", ev, err)
	}
	if _, err := nc.Transition(t.Context(), ev.ID, "DONE", "cleared: ok"); err != nil {
		t.Errorf("transition with no journal: %v", err)
	}
	if nday, err = nc.Day(t.Context()); err != nil || len(nday.Items) != 3 {
		t.Errorf("Day after: %+v, %v, want the backlog record, the review and the pick, the event closed", nday, err)
	}
	if _, err := os.Stat(filepath.Join(empty, "worklog", time.Now().UTC().Format(time.DateOnly)+".md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a journal was created: %v", err)
	}
	// Refresh and rituals read the records, not the journal: with no journal they run.
	if _, err := nc.Refresh(t.Context(), nil); err != nil {
		t.Errorf("Refresh with no note: %v, want none", err)
	}
	if _, err := nc.Rituals(t.Context()); err != nil {
		t.Errorf("Rituals with no note: %v, want none", err)
	}
	// The first Part write of the day opens today's journal lazily and writes the Part in one call.
	if err := nc.WritePart(t.Context(), worklog.Part{Repo: "o/r", N: 1, Kind: "Agent batch", Title: "Unblocked", Icon: "🔄", Body: "- r-5 check `lint` @ abc123"}); err != nil {
		t.Fatalf("WritePart with no journal: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(empty, "worklog", time.Now().UTC().Format(time.DateOnly)+".md")); err != nil ||
		!strings.Contains(string(b), "### 🔄 Part 1 — Agent batch: Unblocked") {
		t.Errorf("lazily opened journal: %v\n%s", err, b)
	}
}

// same reports whether got is want, leaving out what these records have that a test need not name:
// the file, its link, the created date, the ▶ and the prompt. recordRoundTrip compares them all.
func same(got, want worklog.Item) bool {
	got.Path, got.Link, got.Created, got.Run, got.Prompt = "", "", "", "", nil
	return reflect.DeepEqual(got, want)
}

func has(items []worklog.Item, want worklog.Item) bool {
	return slices.ContainsFunc(items, func(it worklog.Item) bool { return same(it, want) })
}

// tickWithObsidianOff takes a tick's two steps that touch the dashboard's files, the projects and
// the pulse, against a worklog whose only surface is the terminal: Projects.md, the store's, is made,
// completed and read, and the pulse writes no page, fails nothing and has nothing to say.
func tickWithObsidianOff(t *testing.T, bin string) {
	home := t.TempDir()
	vault := filepath.Join(home, "worklog")
	if err := os.MkdirAll(filepath.Join(vault, "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "worklog.toml")
	if err := os.WriteFile(cfg, []byte("[vault]\nrepo = "+strconv.Quote(home)+"\n[dashboard]\nsurfaces = [\"terminal\"]\n[profile.work]\nprojects = [\"o/*\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := worklog.New(func(ctx context.Context, args ...string) ([]byte, error) {
		return command.Run(ctx, bin, "", []string{"HOME=" + home}, args)
	}, cfg)
	active := func() []string {
		t.Helper()
		var out strings.Builder
		set, err := tick.Projects(t.Context(), config.Config{Projects: map[string]config.Project{
			"o/on": {Dispatch: &config.Dispatch{Max: 1}}, "o/off": {Dispatch: &config.Dispatch{Max: 1}},
		}}, tick.Sources{Worklog: func() (tick.ProjectReader, error) { return c, nil }}, &out, events.New(&out))
		if err != nil {
			t.Fatal(err)
		}
		return slices.Sorted(maps.Keys(set.Config.Projects))
	}
	if got := active(); !slices.Equal(got, []string{"o/off", "o/on"}) {
		t.Errorf("the first tick's projects: %v", got)
	}
	file := filepath.Join(vault, "Projects.md")
	src, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(src), "o/off: true\n") {
		t.Fatalf("Projects.md after the first tick: %v\n%s", err, src)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(src), "o/off: true", "o/off: false", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := active(); !slices.Equal(got, []string{"o/on"}) {
		t.Errorf("the projects with o/off switched off: %v", got)
	}
	if p, err := c.Profile(t.Context()); err != nil || p.InForce() || p.Off() {
		t.Errorf("with nothing chosen: %+v, %v", p, err)
	}
	for _, name := range []string{"work", "off", "old"} {
		if err := os.WriteFile(file, []byte("---\nprofile: "+name+"\no/on: true\no/off: false\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		p, err := c.Profile(t.Context())
		if err != nil || p.Has("o/on") != (name == "work") || p.Off() != (name == "off") || (p.Unknown == "old") != (name == "old") {
			t.Errorf("%s chosen: %+v, %v", name, p, err)
		}
	}

	var out strings.Builder
	if err := (pulse.Pass{Notes: c, Cap: 4, Out: &out}).Run(t.Context()); err != nil || out.Len() != 0 {
		t.Errorf("the pulse: %v, said %q", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(vault, "Dashboard.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the pulse wrote Obsidian's page: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".local", "state", "quartermaster", "worklog", "pulse.json")); err != nil || !strings.Contains(string(b), `"cap": 4`) {
		t.Errorf("the pulse kept for the terminal: %v\n%s", err, b)
	}
}

// recordRoundTrip has the worklog that run runs encode records and the client decode them, and
// compares every field of a record. The open one sets every field but those that only the ticked action sets.
func recordRoundTrip(t *testing.T, run worklog.Runner) {
	repo := t.TempDir()
	items := filepath.Join(repo, "worklog", "items")
	if err := os.MkdirAll(items, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(repo, "worklog.toml")
	if err := os.WriteFile(cfg, []byte("[vault]\nrepo = "+strconv.Quote(repo)+"\ndir = \"worklog\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for id, rec := range map[string]string{
		"open-id": "---\nstate: IN_REVIEW\nkind: issue\ntitle: A title\nrepo: o/r\nref: o/r#7\nbatch: a-batch\ntier: design\nroute: /implement\n" +
			"labels: [bug]\nsummary: A summary\npr: https://github.com/o/r/pull/70\nlinks: [https://example.com/a]\nnext: 2\nrun: obsidian://run\n" +
			"pane: s/p\nws: /w/o/r/issue-7\nmodel: a-model\nharness: a-harness\nphase: published\nstage: publish\nrework: {outcome: reworked}\n" +
			"review_round: 1\nbranches: [bottom, top]\ncreated: 2026-01-01\nreopened: 2026-01-01T10:00:00Z\n---\n" +
			"> [!prompt]- Prompt sent to o/r\n> ```qm-prompt id=open-id to=o/r\n> Do it.\n> ```\n",
		"held-id":   "---\nstate: IN_PROGRESS\nkind: issue\nws: /w/o/r/issue-8\nphase: awaiting\nheld_reason: no agent\nheld_since: \"2026-01-01 10:00:00\"\nhold_overdue: true\n---\n",
		"closed-id": "---\nstate: DONE\nkind: action\nclosed: 2026-01-02\ndone: true\n---\n",
	} {
		if err := os.WriteFile(filepath.Join(items, id+".md"), []byte(rec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	open := worklog.Item{ID: "open-id", Path: "items/open-id.md", Link: "[[items/open-id|A title]]", State: "IN_REVIEW", Kind: vocab.KindIssue,
		Title: "A title", Repo: "o/r", Ref: "o/r#7", Batch: "a-batch", Tier: "design", Route: "/implement", Labels: []string{"bug"},
		Summary: "A summary", PR: "https://github.com/o/r/pull/70", Links: []string{"https://example.com/a"}, Next: 2, Run: "obsidian://run",
		Dispatch: &vocab.Marker{Pane: "s/p", Ws: "/w/o/r/issue-7", Model: "a-model", Harness: "a-harness"},
		Prompt:   &vocab.PromptBlock{To: "o/r", Body: "Do it.\n"},
		Phase:    vocab.PhasePublished, Stage: vocab.StagePublish, Rework: "reworked", ReviewRound: 1, Branches: []string{"bottom", "top"},
		Created: "2026-01-01", Reopened: "2026-01-01T10:00:00Z"}
	closed := worklog.Item{ID: "closed-id", Path: "items/closed-id.md", Link: "[[items/closed-id|closed-id]]", State: "DONE", Kind: vocab.KindAction,
		Action: true, Done: true, Closed: "2026-01-02"}
	held := worklog.Item{ID: "held-id", Path: "items/held-id.md", Link: "[[items/held-id|held-id]]", State: "IN_PROGRESS", Kind: vocab.KindIssue,
		Dispatch: &vocab.Marker{Ws: "/w/o/r/issue-8"}, Phase: vocab.PhaseAwaiting, HoldOverdue: true}
	for f := range reflect.TypeFor[worklog.Item]().Fields() {
		if reflect.ValueOf(open).FieldByIndex(f.Index).IsZero() && reflect.ValueOf(held).FieldByIndex(f.Index).IsZero() && reflect.ValueOf(closed).FieldByIndex(f.Index).IsZero() {
			t.Errorf("Item.%s is empty in every record, so nothing compares it: give it a value", f.Name)
		}
	}

	c := worklog.New(run, cfg)
	for _, want := range []worklog.Item{open, held, closed} {
		if got, ok, err := c.Record(t.Context(), worklog.RecordBy{ID: want.ID}); err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("record %s: ok %v, err %v\n got %+v\nwant %+v", want.ID, ok, err, got, want)
		}
	}
	if day, err := c.Day(t.Context()); err != nil || !reflect.DeepEqual(day.Items, []worklog.Item{open, held}) {
		t.Errorf("the day's items: err %v\n got %+v\nwant %+v", err, day.Items, open)
	}
	if p, err := c.Project(t.Context(), "o/r"); err != nil || !maps.Equal(p.PRs, map[int]string{70: "o/r#7"}) {
		t.Errorf("the project's PRs: %v, err %v, want 70 of o/r#7", p.PRs, err)
	}
}
