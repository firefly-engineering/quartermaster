package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// journalSrc is a day's journal: a status line and one project's Part.
const journalSrc = "# Worklog — 2026-10-16\n\n**09:00 UTC:** open.\n\n## 🔄 acme/web\n\n### 🔄 Part 1 — Agent batch: wave 1\n\n- started the batch\n"

// recordDeps is a vault with a journal, in a jj repo, and buttons set up.
func recordDeps(t *testing.T) Deps {
	t.Helper()
	return newDeps(t, friday, map[string]string{fixtureDate + ".md": journalSrc, shellCommandsData: shellCommands}, true)
}

func (d Deps) recordFile(t *testing.T, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items", id+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (d Deps) hasRecord(id string) bool {
	_, err := os.Stat(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items", id+".md"))
	return err == nil
}

// lastCommit is the latest commit's description and the files it changed.
func (d Deps) lastCommit(t *testing.T) (msg string, files []string) {
	t.Helper()
	c := d.commits(t)
	if len(c) == 0 {
		t.Fatal("no commit")
	}
	return c[len(c)-1].Msg, c[len(c)-1].Files
}

func str(s string) *string { return &s }

// upsert decodes in as the MCP and CLI do, so a null is told from an absent field.
func upsertJSON(t *testing.T, s string) ItemUpsertInput {
	t.Helper()
	var in ItemUpsertInput
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestItemUpsertCreatesARecord(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	out, err := d.itemUpsert(t.Context(), ItemUpsertInput{
		Repo: "acme/web", Ref: str("#9"), Title: "flaky login test", Tier: str("design"), Route: str("/implement"), Labels: []string{"bug"},
		Prompt: &PromptInput{To: "acme/web", Text: "/implement https://github.com/acme/web/issues/9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := out.Record
	if !out.Created || r.ID != "web-9" || r.Path != "items/web-9.md" || r.State != "TODO" || r.Ref != "acme/web#9" ||
		r.Created != fixtureDate || r.Link != "[[items/web-9|flaky login test]]" || r.Prompt == nil || r.Prompt.To != "acme/web" ||
		!strings.HasPrefix(r.Run, "obsidian://shell-commands/?vault=worklog&execute=abc") || !strings.HasSuffix(r.Run, "&_item=web-9") ||
		!out.Committed || !strings.HasSuffix(out.Path, "items/web-9.md") || len(out.Warnings) != 0 {
		t.Fatalf("out %+v", out)
	}
	got := d.recordFile(t, "web-9")
	for _, want := range []string{"state: TODO\n", "title: flaky login test\n", "repo: acme/web\n", "ref: acme/web#9\n", "tier: design\n",
		"route: /implement\n", "created: 2026-10-16\n", "run: obsidian://shell-commands/", "```", "/implement https://github.com/acme/web/issues/9"} {
		if !strings.Contains(got, want) {
			t.Errorf("record lacks %q:\n%s", want, got)
		}
	}
	if msg, files := d.lastCommit(t); !strings.HasPrefix(msg, "worklog(2026-10-16): item_upsert: create web-9\n") ||
		!slices.Equal(files, []string{"worklog/items/web-9.md"}) {
		t.Errorf("commit %q %v", msg, files)
	}
	// No bucket in what the tool takes or gives.
	b, _ := json.Marshal(out)
	if bytes.Contains(bytes.ToLower(b), []byte("bucket")) {
		t.Errorf("a bucket in the output: %s", b)
	}
	if err := json.Unmarshal([]byte(`{"repo":"acme/web","bucket":"Agent queue","title":"x","id":"x"}`), new(ItemUpsertInput)); err == nil {
		t.Error("a bucket is accepted")
	}
}

func TestItemUpsertUpdates(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#9","title":"flaky","route":"/implement","tier":"design","labels":["bug"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "IN_PROGRESS"}); err != nil {
		t.Fatal(err)
	}
	// A field left out stays, and so do the state and the rank; the ref finds the record.
	out, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"acme/web#9","title":"flaky login"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Created || out.Record.Title != "flaky login" || out.Record.State != "IN_PROGRESS" || out.Record.Route != "/implement" ||
		out.Record.Tier != "design" || !slices.Equal(out.Record.Labels, []string{"bug"}) {
		t.Fatalf("out %+v", out)
	}
	// null clears; [] clears the labels.
	out, err = d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9","route":null,"tier":null,"labels":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.Route != "" || out.Record.Tier != "" || len(out.Record.Labels) != 0 || out.Record.Ref != "acme/web#9" {
		t.Fatalf("out %+v", out)
	}
	// Free notes, then a prompt, then null drops the prompt; the link stays, an open record's
	// action being a discussion then.
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9","body":"Notes the agent keeps.","prompt":{"to":"acme/web","text":"do it"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := d.recordFile(t, "web-9"); !strings.Contains(got, "Notes the agent keeps.") || !strings.Contains(got, "do it") || !strings.Contains(got, "run: ") {
		t.Fatalf("record:\n%s", got)
	}
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9","body":"Better notes."}`)); err != nil {
		t.Fatal(err)
	}
	out, err = d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9","prompt":null}`))
	if err != nil {
		t.Fatal(err)
	}
	got := d.recordFile(t, "web-9")
	if out.Record.Prompt != nil || out.Record.Run == "" || strings.Contains(got, "do it") || !strings.Contains(got, "run:") || !strings.Contains(got, "Better notes.") {
		t.Fatalf("record:\n%s\n%+v", got, out.Record)
	}
	// Nothing to change writes nothing.
	out, err = d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9"}`))
	if err != nil || out.Changed {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestItemUpsertRefuses(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#9","title":"flaky"}`)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ in, msg string }{
		{`{"title":"x"}`, "needs a ref"},
		{`{"id":"ok"}`, "needs a title"},
		{`{"id":"Bad_ID","title":"x"}`, "id"},
		{`{"ref":"acme/web#10"}`, "needs a title"},
		{`{"repo":"acme/web","ref":"#10","title":"x","id":"other"}`, "not derived from ref"},
		{`{"ref":"acme/web#9","id":"other"}`, "the ref names"},
		{`{"id":"web-9","ref":"acme/web#10"}`, "cannot change"},
		{`{"id":"web-9","state":"DONE"}`, "item_transition"},
		{`{"id":"x","title":"x","tier":"nonesuch"}`, "unknown tier"},
		{`{"id":"x","title":"x","repo":"nope"}`, "owner/repo"},
		{`{"id":"x","title":"a\nb"}`, "one line"},
		{`{"id":"x","title":"x","ref":"ENG-4"}`, "ref"},
		{`{"id":"x","kind":"issue","title":"x","prompt":{"to":"","text":"y"}}`, "prompt"},
		{`{"id":"x","title":"x","date":"16/10"}`, "not a date"},
		{`{"id":"x","title":"x"}`, "needs a kind"},
		{`{"id":"x","title":"x","kind":"chore"}`, "want one of"},
		{`{"id":"x","title":"x","kind":"action"}`, "action_upsert"},
	} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, c.in)); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: %v, want %q", c.in, err, c.msg)
		}
	}
	if d.hasRecord("x") || d.hasRecord("ok") || d.hasRecord("other") || d.hasRecord("web-10") {
		t.Error("a refused upsert wrote a record")
	}
	// A manual action is action_upsert's.
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "call-bank", Text: "Call the bank"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"call-bank","title":"x"}`)); err == nil || !strings.Contains(err.Error(), "action_upsert") {
		t.Errorf("an action: %v", err)
	}
}

func TestItemUpsertWarnsWithoutButton(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	out, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"id":"no-button","kind":"issue","title":"x","route":"/grill-with-docs"}`))
	if err != nil || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "/grill-with-docs") || !out.Changed {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestItemUpsertTwoOwners(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	a, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"ref":"a/web#12","title":"A"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"ref":"b/web#12","title":"B"}`))
	if err != nil {
		t.Fatal(err)
	}
	if a.Record.ID != "web-12" || b.Record.ID != "b-web-12" || a.Record.Repo != "a/web" {
		t.Errorf("%s %s", a.Record.ID, b.Record.ID)
	}
}

func TestItemUpsertTitleCleanup(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()

	// Create strips a leading link to the record's own ref and its `: ` separator.
	out, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"o/r#768","title":"[#768](https://github.com/o/r/issues/768): fix x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.Title != "fix x" {
		t.Fatalf("create with : separator: got title %q, want %q", out.Record.Title, "fix x")
	}

	// Update by id (without resending ref) strips a case-insensitive self-link with ` — `.
	out, err = d.itemUpsert(ctx, upsertJSON(t, `{"id":"r-768","title":"[r#768](https://github.com/O/R/issues/768) — fix y"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.Title != "fix y" {
		t.Fatalf("update with — separator: got title %q, want %q", out.Record.Title, "fix y")
	}

	// A leading link to a different issue is kept verbatim.
	const other = "[#769](https://github.com/o/r/issues/769): fix x"
	out, err = d.itemUpsert(ctx, upsertJSON(t, `{"ref":"o/r#768","title":"`+other+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.Title != other {
		t.Fatalf("other issue link: got %q, want %q", out.Record.Title, other)
	}

	// Linear and beadwork refs strip their own leading link too.
	lin, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"acme/ENG-412","title":"[ENG-412](https://linear.app/acme/issue/ENG-412/slug): linear fix"}`))
	if err != nil || lin.Record.Title != "linear fix" {
		t.Fatalf("linear: %v %+v", err, lin)
	}
	bw, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"beadwork:o/r/bw-a1b2","title":"[bw-a1b2](beadwork:o/r/bw-a1b2): private fix"}`))
	if err != nil || bw.Record.Title != "private fix" {
		t.Fatalf("beadwork: %v %+v", err, bw)
	}

	// Clearing ref in the same update means the link no longer points to the record's ref.
	const keptAfterNull = "[#768](https://github.com/o/r/issues/768): keep me"
	cleared, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"r-768","ref":null,"title":"`+keptAfterNull+`"}`))
	if err != nil || cleared.Record.Title != keptAfterNull {
		t.Fatalf("ref null: %v %+v", err, cleared)
	}

	// A title that would be left empty is refused on both create and update.
	for _, title := range []string{
		"[#770](https://github.com/o/r/issues/770)",
		"[#770](https://github.com/o/r/issues/770): ",
		"[#770](https://github.com/o/r/issues/770) — ",
	} {
		if _, err := d.itemUpsert(ctx, ItemUpsertInput{Ref: str("o/r#770"), Title: title}); err == nil {
			t.Errorf("create with empty-after-strip title %q succeeded, want error", title)
		}
	}
	if d.hasRecord("r-770") {
		t.Error("a refused create wrote a record")
	}

	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"o/r#771","title":"original"}`)); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{
		"[#771](https://github.com/o/r/issues/771)",
		"[#771](https://github.com/o/r/issues/771): ",
		"[#771](https://github.com/o/r/issues/771) — ",
	} {
		if _, err := d.itemUpsert(ctx, ItemUpsertInput{ID: "r-771", Title: title}); err == nil {
			t.Errorf("update with empty-after-strip title %q succeeded, want error", title)
		}
	}
	if r, err := d.records().Get("r-771"); err != nil || r.Title != "original" {
		t.Fatalf("refused update changed title: %v %+v", err, r)
	}
}

func TestItemTransition(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#9","title":"flaky"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.nextSet(ctx, NextSetInput{IDs: []string{"web-9"}}); err != nil {
		t.Fatal(err)
	}
	out, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "IN_PROGRESS"})
	if err != nil || out.From != "TODO" || out.To != "IN_PROGRESS" || out.Item.State != "IN_PROGRESS" || out.Item.Closed != "" || out.Item.Next != 1 {
		t.Fatalf("%v %+v", err, out)
	}
	if msg, files := d.lastCommit(t); !strings.HasPrefix(msg, "worklog(2026-10-16): item_transition: web-9 TODO to IN_PROGRESS\n") ||
		!slices.Equal(files, []string{"worklog/items/web-9.md"}) {
		t.Errorf("commit %q %v", msg, files)
	}
	// Illegal moves and missing evidence are refused, and write nothing.
	for _, c := range []struct {
		to, summary, msg string
	}{
		{"WAITING", "", "reason"},
		{"TODO", "x", "illegal"},
		{"DONE", "", "reason"},
		{"BLOCKED", "", "state"},
		{"IN_REVIEW", "a\nb", "one line"},
	} {
		if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: c.to, Summary: c.summary}); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("to %s: %v, want %q", c.to, err, c.msg)
		}
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "nope", To: "DONE"}); !errors.Is(err, errNoRecord) {
		t.Errorf("no such record: %v", err)
	}
	// Restating rewrites the summary only.
	out, err = d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "IN_REVIEW", Summary: "PR up: https://github.com/acme/web/pull/20"})
	if err != nil || out.Item.Summary != "PR up: web#20" || out.Item.PR != "https://github.com/acme/web/pull/20" {
		t.Fatalf("%v %+v", err, out)
	}
	out, err = d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "IN_REVIEW", Summary: "CI green"})
	if err != nil || out.From != "IN_REVIEW" || out.Item.Summary != "CI green" {
		t.Fatalf("%v %+v", err, out)
	}
	// Closing sets closed and takes it out of Next.
	out, err = d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "merged"})
	if err != nil || out.Item.Closed != fixtureDate || out.Item.Next != 0 || out.Item.State != "DONE" {
		t.Fatalf("%v %+v", err, out)
	}
	if got := d.recordFile(t, "web-9"); strings.Contains(got, "next:") || !strings.Contains(got, "closed: 2026-10-16") {
		t.Errorf("record:\n%s", got)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "TODO"}); err == nil {
		t.Error("a DONE record reopened")
	}
}

func TestItemTransitionManualAction(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "call-bank", Text: "Call the bank"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []ItemTransitionInput{
		{Item: "call-bank", To: "IN_PROGRESS"},
		{Item: "call-bank", To: "DONE", Summary: "done"},
	} {
		if _, err := d.itemTransition(ctx, c); err == nil || !strings.Contains(err.Error(), "manual action") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	out, err := d.itemTransition(ctx, ItemTransitionInput{Item: "call-bank", To: "DONE"})
	if err != nil || !out.Item.Done || !out.Item.Action || out.Item.Closed != fixtureDate {
		t.Fatalf("%v %+v", err, out)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "call-bank", To: "DONE"}); err == nil {
		t.Error("a ticked box ticked again")
	}
	if got := d.recordFile(t, "call-bank"); !strings.Contains(got, "done: true") {
		t.Errorf("record:\n%s", got)
	}
}

// TestItemTransitionIntoPart writes the record and the journal in one commit.
func TestItemTransitionIntoPart(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#9","title":"flaky login test"}`)); err != nil {
		t.Fatal(err)
	}
	out, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "merged: PR 20", Part: 1})
	if err != nil {
		t.Fatal(err)
	}
	line := "- ✅ [[items/web-9|flaky login test]] — merged: PR 20"
	if out.Part == nil || !out.Part.Linked || out.Part.Line != line || out.Part.Repo != "acme/web" || out.Part.Part != 1 {
		t.Fatalf("part %+v", out.Part)
	}
	if got, want := d.note(t, fixtureDate), journalSrc+line+"\n"; got != want {
		t.Errorf("journal:\n%s\nwant\n%s", got, want)
	}
	msg, files := d.lastCommit(t)
	if !strings.HasPrefix(msg, "worklog(2026-10-16): item_transition: web-9 TODO to DONE: merged: PR 20, into Part 1\n") ||
		!slices.Equal(files, []string{"worklog/2026-10-16.md", "worklog/items/web-9.md"}) {
		t.Errorf("commit %q %v", msg, files)
	}
	// Restating a closed record into the Part again adds no second link.
	out, err = d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Part: 1})
	if err != nil || out.Part == nil || out.Part.Linked || d.note(t, fixtureDate) != journalSrc+line+"\n" {
		t.Fatalf("%v %+v\n%s", err, out.Part, d.note(t, fixtureDate))
	}
}

// TestItemTransitionIntoPartRefuses writes neither file when the journal cannot take the link.
func TestItemTransitionIntoPartRefuses(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	for _, in := range []string{
		`{"repo":"acme/web","ref":"#9","title":"a"}`,
		`{"repo":"acme/api","ref":"#3","title":"b"}`,
		`{"id":"norepo","kind":"issue","title":"c"}`,
	} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, in)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		item string
		part int
		msg  string
	}{
		{"web-9", 2, "no Part 2"},
		{"api-3", 1, "no section for acme/api"},
		{"norepo", 1, "no repo"},
		{"web-9", -1, "1 or more"},
	} {
		_, err := d.itemTransition(ctx, ItemTransitionInput{Item: c.item, To: "DONE", Summary: "x", Part: c.part})
		if err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s part %d: %v, want %q", c.item, c.part, err, c.msg)
		}
	}
	if !strings.Contains(d.recordFile(t, "web-9"), "state: TODO") || d.note(t, fixtureDate) != journalSrc {
		t.Error("a refused transition wrote a file")
	}
	if err := os.Remove(filepath.Join(d.Config.Vault.Repo, "worklog", fixtureDate+".md")); err != nil {
		t.Fatal(err)
	}
	// Past date with no journal refuses without creating one.
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Date: "2026-10-15", Item: "web-9", To: "DONE", Summary: "x", Part: 1}); err == nil ||
		!strings.Contains(err.Error(), "no journal") || !strings.Contains(d.recordFile(t, "web-9"), "state: TODO") {
		t.Errorf("past date with no journal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", "2026-10-15.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("past date created a journal: %v", err)
	}
	// Today with no journal opens in memory, finds no project section for the Part, and writes neither file.
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "x", Part: 1}); err == nil ||
		!strings.Contains(err.Error(), "no section for acme/web") || !strings.Contains(d.recordFile(t, "web-9"), "state: TODO") {
		t.Errorf("today with no journal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.Config.Vault.Repo, "worklog", fixtureDate+".md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refused transition created a journal: %v", err)
	}
}

func TestPartWriteCreatesTheProjectSection(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	if _, err := d.partWrite(t.Context(), PartWriteInput{Repo: "acme/api", N: 1, Kind: "Land", Icon: "✅", Title: "merged", Body: "- shipped\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"repo":"acme/api","ref":"#3","title":"b"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemTransition(t.Context(), ItemTransitionInput{Item: "api-3", To: "DONE", Summary: "x", Part: 1}); err != nil {
		t.Fatal(err)
	}
	got := d.note(t, fixtureDate)
	if !strings.Contains(got, "## ✅ acme/api\n\n### ✅ Part 1 — Land: merged\n\n- shipped\n- ✅ [[items/api-3|b]] — x\n") {
		t.Errorf("journal:\n%s", got)
	}
}

func TestActionUpsert(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	out, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "call-bank", Text: "Call the bank", Repo: "acme/web"})
	if err != nil || !out.Created || !out.Action.Action || out.Action.Done || out.Action.Title != "Call the bank" || out.Action.State != "TODO" {
		t.Fatalf("%v %+v", err, out)
	}
	if got := d.recordFile(t, "call-bank"); !strings.Contains(got, "done: false\n") {
		t.Errorf("record:\n%s", got)
	}
	out, err = d.actionUpsert(ctx, ActionUpsertInput{ID: "call-bank", Text: "Call the bank back", Repo: "acme/api"})
	if err != nil || out.Created || out.Action.Title != "Call the bank back" || out.Action.Repo != "acme/api" {
		t.Fatalf("%v %+v", err, out)
	}
	// Rewording a ticked action keeps its box ticked.
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "call-bank", To: "DONE"}); err != nil {
		t.Fatal(err)
	}
	if out, err = d.actionUpsert(ctx, ActionUpsertInput{ID: "call-bank", Text: "Called"}); err != nil || !out.Action.Done {
		t.Fatalf("%v %+v", err, out)
	}
	for _, c := range []struct {
		in  ActionUpsertInput
		msg string
	}{
		{ActionUpsertInput{ID: "new-one"}, "needs its text"},
		{ActionUpsertInput{ID: "Bad Id", Text: "x"}, "id"},
		{ActionUpsertInput{ID: "x", Text: "a\nb"}, "one line"},
		{ActionUpsertInput{ID: "x", Text: "x", Repo: "nope"}, "owner/repo"},
	} {
		if _, err := d.actionUpsert(ctx, c.in); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.msg)
		}
	}
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"a-ticket","kind":"issue","title":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "a-ticket", Text: "x"}); err == nil || !strings.Contains(err.Error(), "item_upsert") {
		t.Errorf("a work item: %v", err)
	}
}

func ids(vs []RecordView) []string {
	out := []string{}
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}

func TestNextSet(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c", "d"} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"`+id+`","kind":"issue","title":"`+id+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	out, err := d.nextSet(ctx, NextSetInput{IDs: []string{"c", "a"}})
	if err != nil || !slices.Equal(ids(out.Next), []string{"c", "a"}) || out.Next[0].Next != 1 || out.Next[1].Next != 2 || len(out.Cleared) != 0 {
		t.Fatalf("%v %+v", err, out)
	}
	if msg, files := d.lastCommit(t); !strings.HasPrefix(msg, "worklog(2026-10-16): next_set: Next: c, a\n") || len(files) != 2 {
		t.Errorf("commit %q %v", msg, files)
	}
	// Exactly the named records are ranked: the others lose theirs, in one commit.
	out, err = d.nextSet(ctx, NextSetInput{IDs: []string{"d", "a"}})
	if err != nil || !slices.Equal(ids(out.Next), []string{"d", "a"}) || !slices.Equal(out.Cleared, []string{"c"}) {
		t.Fatalf("%v %+v", err, out)
	}
	if _, files := d.lastCommit(t); !slices.Equal(files, []string{"worklog/items/c.md", "worklog/items/d.md"}) {
		t.Errorf("files %v", files)
	}
	ranked := map[string]int{}
	rs, err := d.records().List(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		ranked[r.ID] = r.Next
	}
	if want := map[string]int{"a": 2, "b": 0, "c": 0, "d": 1}; !equalMaps(ranked, want) {
		t.Errorf("ranks %v, want %v", ranked, want)
	}
	// Unchanged ranks write nothing.
	if out, err = d.nextSet(ctx, NextSetInput{IDs: []string{"d", "a"}}); err != nil || out.Changed {
		t.Errorf("%v %+v", err, out)
	}
	// Empty clears Next.
	if out, err = d.nextSet(ctx, NextSetInput{}); err != nil || len(out.Next) != 0 || !slices.Equal(out.Cleared, []string{"a", "d"}) {
		t.Fatalf("%v %+v", err, out)
	}
	b, _ := json.Marshal(out)
	if !bytes.Contains(b, []byte(`"next":[]`)) {
		t.Errorf("next is not an empty list: %s", b)
	}
}

func equalMaps(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestNextSetRefuses(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"id":"`+id+`","kind":"issue","title":"`+id+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.nextSet(ctx, NextSetInput{IDs: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "b", To: "DROPPED", Summary: "no"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ids []string
		msg string
	}{
		{[]string{"b"}, "finished"},
		{[]string{"nope"}, "no such record"},
		{[]string{"a", "a"}, "twice"},
		{[]string{"a", "a1", "a2", "a3", "a4", "a5"}, "at most 5"},
	} {
		if _, err := d.nextSet(ctx, NextSetInput{IDs: c.ids}); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%v: %v, want %q", c.ids, err, c.msg)
		}
	}
	// a refused call changes no rank.
	if r, err := d.records().Get("a"); err != nil || r.Next != 1 {
		t.Errorf("%v %+v", err, r)
	}
}

func TestNextSetWarnsWithoutButton(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	if _, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"id":"nb","kind":"issue","title":"x","route":"/grill"}`)); err != nil {
		t.Fatal(err)
	}
	out, err := d.nextSet(t.Context(), NextSetInput{IDs: []string{"nb"}})
	if err != nil || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "nb") {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestDayReadHoldsRecords(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	for _, in := range []string{
		`{"repo":"acme/web","ref":"#9","title":"nine"}`,
		`{"repo":"acme/api","ref":"#3","title":"three"}`,
		`{"repo":"acme/web","ref":"#4","title":"four"}`,
		`{"id":"old","kind":"issue","title":"old"}`,
	} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, in)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "old", To: "DONE"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "box", Text: "tick me"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "ticked", Text: "ticked"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "ticked", To: "DONE"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.nextSet(ctx, NextSetInput{IDs: []string{"web-9"}}); err != nil {
		t.Fatal(err)
	}
	out, err := d.dayRead(ctx, DayReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Note.Date != fixtureDate || out.Note.Status == nil || len(out.Note.Projects) != 1 || len(out.Errors) != 0 {
		t.Errorf("note %+v", out)
	}
	// Open records only: ranked first, then by project and id; finished ones and ticked boxes not.
	if got, want := ids(out.Records), []string{"web-9", "box", "api-3", "web-4"}; !slices.Equal(got, want) {
		t.Errorf("records %v, want %v", got, want)
	}
	if out.Records[0].Next != 1 || out.Records[0].Title != "nine" {
		t.Errorf("%+v", out.Records[0])
	}
}

// TestDayReadOldNote reads a note of the old layout for history.
func TestDayReadOldNote(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	out, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-16"})
	if err != nil || out.Note.Date != "2026-10-16" || len(out.Note.Projects) != 2 || len(out.Records) != 0 {
		t.Fatalf("%v %+v", err, out)
	}
}

func TestAttentionReadsRecords(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t,
		rexAgent("claude", "web-1", "blocked", "/src/web", 1),
		rexAgent("omp", "stray", "blocked", "/src/other", 3),
	)
	d := sendDeps(t, nil, h)
	d.Config.Rituals = nil
	ctx := t.Context()
	for _, in := range []string{
		`{"repo":"acme/web","ref":"#20","title":"rotate the key","labels":[]}`,
		`{"repo":"acme/web","ref":"#22","title":"port the cache","tier":"design"}`,
		`{"repo":"acme/web","ref":"#23","title":"wait"}`,
		`{"repo":"acme/web","ref":"#24","title":"idle worker"}`,
		`{"repo":"acme/web","ref":"#16","title":"drop IE11?","kind":"decision"}`,
		`{"repo":"acme/web","ref":"#30","title":"flaky test","kind":"triage"}`,
		`{"repo":"acme/web","ref":"#33","title":"triaged","kind":"triage"}`,
		`{"id":"ritual-login","title":"login","kind":"ritual"}`,
		`{"id":"bosun-budget","title":"budget low","kind":"event"}`,
		`{"repo":"acme/web","ref":"#40","title":"plain"}`,
		`{"repo":"acme/web","ref":"#41","title":"under review"}`,
		`{"repo":"acme/web","ref":"#42","title":"reviewer refused"}`,
		`{"repo":"acme/web","ref":"#43","title":"closed tab"}`,
	} {
		if _, err := d.itemUpsert(ctx, upsertJSON(t, in)); err != nil {
			t.Fatal(err)
		}
	}
	move := func(id, to, summary string) {
		t.Helper()
		if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: id, To: to, Summary: summary}); err != nil {
			t.Fatal(err)
		}
	}
	move("web-20", "WAITING", "question: which vault?")
	move("web-22", "WAITING", "stuck: the agent cannot build it")
	move("web-23", "WAITING", "vendor is slow")
	move("web-24", "WAITING", "stalled: the worker went idle")
	move("web-33", "DONE", "left triage: closed")
	move("bosun-budget", "WAITING", "resets 15:00")
	move("web-43", "WAITING", "worker exited: pane w1/p9 is gone")
	// A run waiting on the publisher's reviewer is not listed; one it refused is.
	move("web-41", "IN_PROGRESS", "dispatched")
	if _, err := d.records().Update(ctx, fixtureDate, "t", "web-41", func(r *record.Record) error { r.Phase = record.PhaseReview; return nil }); err != nil {
		t.Fatal(err)
	}
	move("web-42", "WAITING", "publish refused: review: the reviewer's blocking recommendations: a.go:1: a new network call")
	if _, err := d.records().Update(ctx, fixtureDate, "t", "web-42", func(r *record.Record) error {
		r.WS, r.Gate = "/ws/web-42", publish.GateReview
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.records().Update(ctx, fixtureDate, "t", "web-20", func(r *record.Record) error { r.Pane = "w1/p1"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "box", Text: "an action"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := RunVerb(ctx, All(d), "attention", nil, &out); err != nil {
		t.Fatal(err)
	}
	var got AttentionOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	wantIn := []InSessionView{
		{Pane: "w1/p1", Agent: "claude", Name: "web-1", Workspace: "web", Item: "web-20", Project: "acme/web", Title: "rotate the key"},
		{Pane: "w1/p3", Agent: "omp", Name: "stray", Workspace: "web"},
	}
	if !slices.Equal(got.InSession, wantIn) {
		t.Errorf("in_session:\n%+v\nwant\n%+v", got.InSession, wantIn)
	}
	wantAsync := []AsyncView{
		{Item: "bosun-budget", Title: "budget low", State: "WAITING", Why: "event", Text: "resets 15:00"},
		{Project: "acme/web", Item: "web-16", Title: "drop IE11?", State: "TODO", Why: "decision"},
		{Project: "acme/web", Item: "web-20", Title: "rotate the key", State: "WAITING", Why: "question", Text: "which vault?", Pane: "w1/p1"},
		{Project: "acme/web", Item: "web-22", Title: "port the cache", State: "WAITING", Why: "stuck", Text: "the agent cannot build it", Tier: "design", Ref: "acme/web#22"},
		{Project: "acme/web", Item: "web-24", Title: "idle worker", State: "WAITING", Why: "stalled", Text: "the worker went idle"},
		{Project: "acme/web", Item: "web-30", Title: "flaky test", State: "TODO", Why: "triage", Ref: "acme/web#30"},
		{Project: "acme/web", Item: "web-42", Title: "reviewer refused", State: "WAITING", Why: "review before publishing", Text: "review: the reviewer's blocking recommendations: a.go:1: a new network call",
			Choices: []string{"review", "send back"}},
		{Project: "acme/web", Item: "web-43", Title: "closed tab", State: "WAITING", Why: "exited", Text: "pane w1/p9 is gone"},
		{Item: "ritual-login", Title: "login", State: "TODO", Why: "ritual"},
	}
	slices.SortFunc(got.Async, func(a, b AsyncView) int { return strings.Compare(a.Item, b.Item) })
	slices.SortFunc(wantAsync, func(a, b AsyncView) int { return strings.Compare(a.Item, b.Item) })
	if !reflect.DeepEqual(got.Async, wantAsync) {
		t.Errorf("async:\n%+v\nwant\n%+v", got.Async, wantAsync)
	}
	if len(got.Warnings) != 0 {
		t.Errorf("warnings %v", got.Warnings)
	}
	if w := h.Writes(); w != "" {
		t.Errorf("attention wrote to rex:\n%s", w)
	}
}

func TestAttentionWithoutRex(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, nil, newFakeRex(t))
	d.Host.Rex = rex.Client{}
	if _, err := d.itemUpsert(t.Context(), upsertJSON(t, `{"id":"dec","title":"d","kind":"decision"}`)); err != nil {
		t.Fatal(err)
	}
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.InSession) != 0 || len(out.Async) != 1 {
		t.Fatalf("%v %+v", err, out)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "rex not found") {
		t.Errorf("warnings %v", out.Warnings)
	}
}

// TestRecordToolsSchemas checks no bucket is in any record tool's schema, over MCP.
func TestRecordToolsSchemas(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	Register(s, All(d))
	cs := connect(t, s)
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if !slices.Contains([]string{"item_upsert", "item_transition", "action_upsert", "next_set", "day_read", "attention"}, tl.Name) {
			continue
		}
		in, _ := json.Marshal(tl.InputSchema)
		out, _ := json.Marshal(tl.OutputSchema)
		if tl.Name == "day_read" {
			// Its note is the journal, or an old note read for history, which has buckets.
			out = nil
		}
		for _, b := range [][]byte{in, out} {
			if bytes.Contains(bytes.ToLower(b), []byte("bucket")) {
				t.Errorf("%s: a bucket in its schema: %s", tl.Name, b)
			}
		}
	}
	// A null prompt over MCP drops it: the schema must let it through.
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "item_upsert", Arguments: map[string]any{"id": "x", "kind": "issue", "title": "x", "prompt": map[string]any{"to": "acme/web", "text": "go"}}})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "item_upsert", Arguments: map[string]any{"id": "x", "prompt": nil, "ref": nil, "tier": nil}})
	if err != nil || res.IsError {
		t.Fatalf("null fields: %v %+v", err, res)
	}
	if got := d.recordFile(t, "x"); strings.Contains(got, "go\n") {
		t.Errorf("the prompt stayed:\n%s", got)
	}
}

// A record's kind is its kind property: a ref makes an issue, an action_upsert an action, and a
// label named like a kind means nothing.
func TestKindProperty(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	out, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#9","title":"flaky","labels":["decision"]}`))
	if err != nil || out.Record.Kind != "issue" || !strings.Contains(d.recordFile(t, "web-9"), "kind: issue\n") {
		t.Fatalf("%v %+v", err, out.Record)
	}
	if out, err = d.itemUpsert(ctx, upsertJSON(t, `{"id":"web-9","kind":"decision"}`)); err != nil || out.Record.Kind != "decision" {
		t.Fatalf("update kind: %v %+v", err, out.Record)
	}
	if _, err := d.actionUpsert(ctx, ActionUpsertInput{ID: "box", Text: "call"}); err != nil {
		t.Fatal(err)
	}
	if got := d.recordFile(t, "box"); !strings.Contains(got, "kind: action\n") || !strings.Contains(got, "done: false\n") {
		t.Errorf("action file:\n%s", got)
	}
	// A labelled issue is not a decision: attention reads kind.
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"repo":"acme/web","ref":"#10","title":"x","labels":["decision","triage"]}`)); err != nil {
		t.Fatal(err)
	}
	att, err := d.attention(ctx, AttentionInput{})
	if err != nil || len(att.Async) != 1 || att.Async[0].Item != "web-9" || att.Async[0].Why != "decision" {
		t.Errorf("%v %+v", err, att.Async)
	}
}
