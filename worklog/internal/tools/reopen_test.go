package tools

import (
	"strings"
	"testing"
)

// item_upsert's reopen brings a finished triage record back to TODO, so that the triaged issue
// can be implemented or triaged again; it reopens nothing else.
func TestItemUpsertReopensATriage(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	up := func(in string) (ItemUpsertOutput, error) { return d.itemUpsert(ctx, upsertJSON(t, in)) }
	if _, err := up(`{"ref":"acme/web#9","title":"flaky","kind":"triage","tier":"design","route":"/triage","prompt":{"to":"acme/web","text":"triage it"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := up(`{"ref":"acme/web#9","reopen":true}`); err == nil || !strings.Contains(err.Error(), "DONE") {
		t.Errorf("an open record: %v", err)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "settled"}); err != nil {
		t.Fatal(err)
	}
	out, err := up(`{"ref":"acme/web#9","title":"flaky","kind":"issue","reopen":true}`)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Record
	if r.State != "TODO" || r.Kind != "issue" || r.Summary != "" || r.Closed != "" || r.Tier != "" || r.Route != "" || r.Prompt != nil || r.Dispatch != nil {
		t.Errorf("record %+v", r)
	}
	// An issue's finished record stays finished.
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "merged"}); err != nil {
		t.Fatal(err)
	}
	if _, err := up(`{"ref":"acme/web#9","reopen":true}`); err == nil || !strings.Contains(err.Error(), "triage") {
		t.Errorf("an issue's record: %v", err)
	}
}

// A finished triage is no claim on its issue: claiming it by hand makes the record the issue's.
func TestClaimTakesASettledTriage(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"acme/web#9","title":"flaky","kind":"triage"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.claim(ctx, ClaimInput{Item: "web-9"}); err == nil || !strings.Contains(err.Error(), "triage") {
		t.Errorf("an open triage: %v", err)
	}
	if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE", Summary: "settled"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.claim(ctx, ClaimInput{Item: "web-9"}); err != nil {
		t.Fatal(err)
	}
	got := d.recordFile(t, "web-9")
	if !strings.Contains(got, "state: IN_PROGRESS\n") || !strings.Contains(got, "kind: issue\n") {
		t.Errorf("record:\n%s", got)
	}
}

// A triage whose agent stalled is reopened in one step; one that asks something is not.
func TestItemUpsertReopensAStalledTriage(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	up := func(in string) (ItemUpsertOutput, error) { return d.itemUpsert(ctx, upsertJSON(t, in)) }
	if _, err := up(`{"ref":"acme/web#9","title":"flaky","kind":"triage","tier":"design","route":"/triage","prompt":{"to":"acme/web","text":"triage it"}}`); err != nil {
		t.Fatal(err)
	}
	move := func(to, summary string) {
		t.Helper()
		if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: to, Summary: summary}); err != nil {
			t.Fatal(err)
		}
	}
	move("IN_PROGRESS", "dispatched")
	move("WAITING", "question: which colour?")
	if _, err := up(`{"ref":"acme/web#9","reopen":true}`); err == nil || !strings.Contains(err.Error(), "stalled:") {
		t.Errorf("a question: %v", err)
	}
	move("WAITING", "stalled: triage agent idle in pane s/p")
	out, err := up(`{"ref":"acme/web#9","reopen":true}`)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Record
	if r.State != "TODO" || r.Kind != "triage" || r.Summary != "" || r.Tier != "" || r.Route != "" || r.Prompt != nil || r.Dispatch != nil {
		t.Errorf("record %+v", r)
	}
}
