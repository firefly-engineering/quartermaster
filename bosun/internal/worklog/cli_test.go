package worklog_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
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
	if want := (worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "a", State: "IN_PROGRESS", Ws: "/w/o/r/issue-7", Pane: "s/b"}); !slices.Contains(day.Items, want) {
		t.Errorf("items %+v lack %+v", day.Items, want)
	}

	// UpsertItem: an implementation item with a ref and a tier, and a triage item with a prompt
	// and none; both in TODO, with no marker.
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "r-9", Repo: "o/r", Bucket: worklog.AgentQueue, Title: "Fix the thing",
		Ref: "o/r#9", Tier: "design"}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "which-repo-eng-1", Repo: "o/r", Bucket: worklog.AgentQueue, Title: "Triage ENG-1: which repo?",
		Tier: "design", Prompt: &worklog.Prompt{To: "o/r", Text: "Triage it.\n\n- o/r"}}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []worklog.Item{
		{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "r-9", State: "TODO", Ref: "o/r#9", Tier: "design"},
		{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "which-repo-eng-1", State: "TODO", Tier: "design"},
	} {
		if !slices.Contains(day.Items, want) {
			t.Errorf("items %+v lack %+v", day.Items, want)
		}
	}

	// Dispatch: the worklog accepts the input and finds the item, then fails to start an agent,
	// as it has no rex and no checkout here (and this test never starts one). The item stays as
	// it was: TODO, with no marker.
	for id, mode := range map[string]string{"r-9": worklog.Fresh, "which-repo-eng-1": worklog.Session} {
		err := c.Dispatch(t.Context(), id, mode)
		if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
			strings.Contains(err.Error(), "mode") || strings.Contains(err.Error(), "unknown") {
			t.Errorf("dispatch %s %s: %v, want the worklog's failure to start an agent", id, mode, err)
		}
	}
	if err := c.Dispatch(t.Context(), "nope", worklog.Fresh); err == nil || !strings.Contains(err.Error(), "no record nope") {
		t.Errorf("dispatch of an item the note lacks: %v", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "r-9", State: "TODO", Ref: "o/r#9", Tier: "design"}) {
		t.Errorf("after the failed dispatch: %+v, %v", day.Items, err)
	}

	// A budget event with no project: upserted with neither repo nor bucket, read back as an
	// event record of no project, and closed by id: day_read lists open records only, so it then
	// leaves Day.
	if err := c.UpsertItem(t.Context(), worklog.NewItem{
		ID:    "bosun-budget",
		Title: "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes",
	}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil ||
		!slices.Contains(day.Items, worklog.Item{Bucket: worklog.Bosun, ID: "bosun-budget", State: "TODO"}) {
		t.Errorf("the budget event's item: %+v, %v", day.Items, err)
	}
	if err := c.Transition(t.Context(), "bosun-budget", "DONE", "cleared: GitHub's rate-limit budget recovered"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || slices.ContainsFunc(day.Items, func(i worklog.Item) bool { return i.ID == "bosun-budget" }) {
		t.Errorf("after the close: %+v, %v", day.Items, err)
	}
	if b, err := os.ReadFile(filepath.Join(vault, "items", "bosun-budget.md")); err != nil || !strings.Contains(string(b), "state: DONE") ||
		!strings.Contains(string(b), "cleared: GitHub") || !strings.Contains(string(b), "budget recovered") {
		t.Errorf("the budget event's record: %v\n%s", err, b)
	}

	// A private task: the item bosun makes for it, id the lowercased task id and the ref its
	// `beadwork:` link, is upserted as the record its ref names (`beadwork-bw-a1b2`, not bosun's
	// `bw-a1b2`: the client translates the one bosun uses), read back with that ref, and dispatched fresh as a ref the
	// worklog accepts: it gets as far as starting the agent, which fails here (no rex, no checkout).
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "bw-a1b2", Repo: "o/r", Bucket: worklog.AgentQueue, Title: "Make it fast",
		Ref: "beadwork:o/r/bw-a1b2", Tier: "design"}); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil ||
		!slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "beadwork-bw-a1b2", State: "TODO", Ref: "beadwork:o/r/bw-a1b2", Tier: "design"}) {
		t.Errorf("the private task's item: %+v, %v", day.Items, err)
	}
	err = c.Dispatch(t.Context(), "bw-a1b2", worklog.Fresh)
	if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
		strings.Contains(err.Error(), "mode") || strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "ref") {
		t.Errorf("dispatch of a private task's item: %v, want the worklog's failure to start an agent", err)
	}
	if day, err = c.Day(t.Context()); err != nil ||
		!slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "beadwork-bw-a1b2", State: "TODO", Ref: "beadwork:o/r/bw-a1b2", Tier: "design"}) {
		t.Errorf("after the failed dispatch of the private task: %+v, %v", day.Items, err)
	}

	// DispatchWith: an IN_REVIEW item with a checkout, and an instruction. The worklog takes the
	// input, finds the item and its checkout, then fails to start an agent as it has no rex here
	// (nothing real starts); the item stays IN_REVIEW with its marker.
	review := worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "ir", State: "IN_REVIEW", Pane: "s/d", Ws: "/w/o/r/issue-8"}
	if !slices.Contains(day.Items, review) {
		t.Errorf("items %+v lack %+v", day.Items, review)
	}
	err = c.DispatchWith(t.Context(), "ir", worklog.Fresh, "Fix `lint`:\n\n- https://github.com/o/r/pull/8#discussion_r1 (a \"quote\")")
	if err == nil || !strings.HasPrefix(err.Error(), "worklog note dispatch: ") || strings.Contains(err.Error(), "no work item") ||
		strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "instruction") || strings.Contains(err.Error(), "is IN_REVIEW") {
		t.Errorf("dispatch of an IN_REVIEW item with an instruction: %v, want the worklog's failure to start an agent", err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, review) {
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

	// Transition: the question, then its answer.
	if err := c.Transition(t.Context(), "which-repo-eng-1", "WAITING", "question: which repo?"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "which-repo-eng-1", State: "WAITING", Tier: "design"}) {
		t.Errorf("after WAITING: %+v, %v", day.Items, err)
	}
	if err := c.Transition(t.Context(), "which-repo-eng-1", "DONE", "answered: acme/ENG-1 belongs to o/r"); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(vault, "items", "which-repo-eng-1.md"))
	if err != nil || !strings.Contains(string(got), "Triage ENG-1: which repo?") || !strings.Contains(string(got), "answered: acme/ENG-1 belongs to o/r") {
		t.Errorf("record after the answer:\n%s", got)
	}

	// The item that asks, as the pass writes it: a title ending in the issue's URL, no ref, WAITING.
	if err := c.UpsertItem(t.Context(), worklog.NewItem{ID: "which-repo-eng-2", Repo: "o/r", Bucket: worklog.AgentQueue,
		Title: "ENG-2: lin 2 (https://linear.app/acme/issue/ENG-2)"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Transition(t.Context(), "which-repo-eng-2", "WAITING", "question: which repo?"); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || !slices.Contains(day.Items, worklog.Item{Repo: "o/r", Bucket: worklog.AgentQueue, ID: "which-repo-eng-2", State: "WAITING"}) {
		t.Errorf("the asking item: %+v, %v", day.Items, err)
	}

	// bosun's events, records of kind event: one upsert and one close. An unchanged one rewrites
	// nothing; a cleared one is DONE and no longer listed. The same event again finds the closed
	// record, which the worklog never reopens: the client says so (ErrClosed) where the note's
	// day gave a new `--2` item. day_read lists no closed record, so the recorder cannot number
	// past it; the move onto records (#318) has to read them.
	eventTitle := `bosun's dispatch pass failed for o/new: dispatch: o/new: "quoted" (parens): a, b; fix the cause, the next tick retries`
	eventFile := filepath.Join(vault, "items", "bosun-error-o-new.md")
	flush := func(raise func(events.Sink)) error {
		t.Helper()
		var out strings.Builder
		rec := events.New(&out)
		raise(rec)
		return rec.Flush(t.Context(), c)
	}
	if err := flush(func(s events.Sink) { s.Raise(events.Event{Kind: events.Error, Repo: "o/new", Title: eventTitle}) }); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := (worklog.Item{Repo: "o/new", Bucket: worklog.Decisions, ID: "bosun-error-o-new", State: "TODO"}); !slices.Contains(day.Items, want) || day.Titles["bosun-error-o-new"] != eventTitle {
		t.Errorf("event item: %+v, title %q", day.Items, day.Titles["bosun-error-o-new"])
	}
	before, err := os.ReadFile(eventFile)
	if err != nil || !strings.Contains(string(before), "kind: event") {
		t.Fatalf("the event's record: %v\n%s", err, before)
	}
	if err := flush(func(s events.Sink) { s.Raise(events.Event{Kind: events.Error, Repo: "o/new", Title: eventTitle}) }); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(eventFile); err != nil || string(after) != string(before) {
		t.Errorf("an unchanged event rewrote its record: %v\n%s", err, after)
	}
	if err := flush(func(s events.Sink) { s.Clear(events.Error, "o/new") }); err != nil {
		t.Fatal(err)
	}
	if day, err = c.Day(t.Context()); err != nil || slices.ContainsFunc(day.Items, func(i worklog.Item) bool { return i.ID == "bosun-error-o-new" }) {
		t.Errorf("after the clear: %+v, %v", day.Items, err)
	}
	if got, err = os.ReadFile(eventFile); err != nil || !strings.Contains(string(got), "state: DONE") || !strings.Contains(string(got), "cleared: the pass ran without failing") {
		t.Errorf("record after the clear (%v):\n%s", err, got)
	}
	if err := flush(func(s events.Sink) { s.Raise(events.Event{Kind: events.Error, Repo: "o/new", Title: eventTitle}) }); !errors.Is(err, worklog.ErrClosed) {
		t.Errorf("the event again: %v, want ErrClosed", err)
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
	if !slices.Equal(rs.States, wantStates) || rs.Harness("") != "claude" || rs.Harness("design") != "claude" {
		t.Errorf("rituals %+v, want %+v and every tier on claude", rs, wantStates)
	}
	if _, err := os.Stat(filepath.Join(vault, "items", "ritual-gcloud.md")); err != nil {
		t.Errorf("the due ritual's record: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vault, "items", "ritual-vpn.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a ritual that is not due has a record: %v", err)
	}

	// Linears: the worklog's config declares the Linear mapping, and the verb returns it.
	lcfg := filepath.Join(tmp, "linear.toml")
	ltoml := "[vault]\nrepo = " + strconv.Quote(repo) + "\ndir = \"worklog\"\n" +
		"[linear.acme]\napi_key_command = [\"k\"]\n" +
		"[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\", project = \"Checkout\" }\n" +
		"[projects.\"o/s\"]\nlinear = { team = \"acme/OPS\" }\n" +
		"[projects.\"o/t\"]\nworkspace = \"t\"\n"
	if err := os.WriteFile(lcfg, []byte(ltoml), 0o644); err != nil {
		t.Fatal(err)
	}
	ls, err := worklog.New(run, lcfg).Linears(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkout := "Checkout"
	if want := map[string]worklog.Linear{"o/r": {Team: "acme/ENG", Project: &checkout}, "o/s": {Team: "acme/OPS"}}; !reflect.DeepEqual(ls, want) {
		t.Errorf("linears %+v, want %+v", ls, want)
	}

	// Refresh: the worklog's refresh runs over the note. Its env has no PATH, so no gh, rex or jj
	// is found and nothing real is asked: the verb answers, with no change, and is no error.
	rf, err := c.Refresh(t.Context())
	if err != nil || rf.Applied != 0 {
		t.Errorf("refresh: %+v, %v, want no change and no error", rf, err)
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
	// Refresh reads the records, not the day's note: with no note it runs.
	if _, err := worklog.New(run, cfg2).Refresh(t.Context()); err != nil {
		t.Errorf("Refresh with no note: %v, want none", err)
	}
}
