package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// item_upsert's reopen brings a finished triage record back to TODO, so that the triaged issue
// can be implemented or triaged again.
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
}

// A finished record's kind cannot change; reopening it is how, and bosun reopens a DONE one only.
func TestItemUpsertOnAFinishedRecord(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	up := func(in string) (ItemUpsertOutput, error) { return d.itemUpsert(ctx, upsertJSON(t, in)) }
	finish := func(to string) {
		t.Helper()
		if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: to, Summary: "because"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := up(`{"ref":"acme/web#9","title":"flaky"}`); err != nil {
		t.Fatal(err)
	}
	finish("DONE")
	if _, err := up(`{"ref":"acme/web#9","kind":"triage"}`); err == nil || !strings.Contains(err.Error(), "reopen: true") {
		t.Errorf("a kind on a DONE record: %v", err)
	}
	if _, err := up(`{"ref":"acme/web#9","reopen":true,"reopened":"2026-10-02T10:00:00Z"}`); err == nil {
		t.Error("reopened without unattended")
	}
	out, err := up(`{"ref":"acme/web#9","reopen":true,"unattended":true,"reopened":"2026-10-02T10:00:00Z"}`)
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Record; r.State != "TODO" || r.Closed != "" || r.Summary != "" || r.Reopened != "2026-10-02T10:00:00Z" {
		t.Errorf("record %+v", r)
	}
	finish("DROPPED")
	if _, err := up(`{"ref":"acme/web#9","reopen":true,"unattended":true}`); err == nil || !strings.Contains(err.Error(), "bosun") {
		t.Errorf("bosun on a DROPPED record: %v", err)
	}
	if out, err = up(`{"ref":"acme/web#9","reopen":true}`); err != nil || out.Record.State != "TODO" || out.Record.Reopened == "" {
		t.Errorf("the developer on a DROPPED record: %+v, %v", out.Record, err)
	}
}

// A reopened record keeps its pr and branches only while the pr is open, and is not reopened
// when that cannot be told.
func TestItemUpsertReopenKeepsAnOpenPR(t *testing.T) {
	t.Parallel()
	pr := tracker.Ref{Repo: "acme/web", N: 12}
	for name, c := range map[string]struct {
		state       tracker.State
		fail        error
		kept, fails bool
	}{
		"open":       {state: tracker.Open, kept: true},
		"merged":     {state: tracker.Merged},
		"unreadable": {state: tracker.Open, fail: errors.New("boom"), fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := recordDeps(t)
			ctx := t.Context()
			if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"acme/web#9","title":"flaky"}`)); err != nil {
				t.Fatal(err)
			}
			if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: "DONE",
				Summary: "see https://github.com/acme/web/pull/12"}); err != nil {
				t.Fatal(err)
			}
			if _, err := d.records().Update(ctx, fixtureDate, "test", "web-9", func(r *record.Record) error {
				r.PR, r.Branches = "https://github.com/acme/web/pull/12", []string{"issue-9"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f := trackertest.New(t)
			f.Add(tracker.Issue{Ref: pr, State: c.state, PullRequest: true})
			if c.fail != nil {
				f.Fail(pr, c.fail)
			}
			out, err := d.itemUpsertWith(ctx, upsertJSON(t, `{"ref":"acme/web#9","reopen":true}`), f)
			if (err != nil) != c.fails {
				t.Fatal(err)
			}
			if !c.fails && (out.Record.PR != "") != c.kept {
				t.Errorf("record %+v", out.Record)
			}
			if !c.fails && (len(out.Record.Branches) != 0) != c.kept {
				t.Errorf("branches %v", out.Record.Branches)
			}
		})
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
