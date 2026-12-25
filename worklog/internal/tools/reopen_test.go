package tools

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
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
	if _, err := up(`{"ref":"acme/web#9","reopen":true}`); err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Errorf("a question: %v", err)
	}
	// Rewording a question is not a stall; a second dispatch that stalls is.
	move("WAITING", "stalled: reworded")
	if _, err := up(`{"ref":"acme/web#9","reopen":true}`); err == nil {
		t.Error("a reworded question reopened")
	}
	move("IN_PROGRESS", "dispatched again")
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

// item_upsert's reopen and refresh's reopen clear the exact same fields on a finished triage
// record.
func TestReopenTriageAndRefreshClearSameFields(t *testing.T) {
	t.Parallel()
	const body = "notes to keep\n"
	src := func(id string, n int) string {
		r := &record.Record{
			ID:           id,
			State:        note.Done,
			Kind:         record.KindTriage,
			Title:        "needs triage",
			Repo:         "acme/web",
			Ref:          tracker.Ref{Repo: "acme/web", N: n},
			Tier:         "design",
			Route:        "/triage",
			Summary:      "left triage: labelled ready-for-human",
			Links:        []string{"https://example.com"},
			Pane:         "w1/p1",
			Model:        "opus",
			Harness:      "claude",
			Blocked:      true,
			LeftTriage:   true,
			WaitingSince: "2026-10-01 10:00:00",
			Created:      "2026-10-01",
			Closed:       "2026-10-02",
			Body:         body,
		}
		if err := r.SetPrompt("acme/web", "/triage https://github.com/acme/web/issues/"+strconv.Itoa(n)); err != nil {
			t.Fatal(err)
		}
		b, err := r.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	d := vaultDeps(t, map[string]string{
		"web-1": src("web-1", 1),
		"web-2": src("web-2", 2),
	})
	ctx := t.Context()

	// Reopen web-1 via item_upsert.
	if _, err := d.itemUpsert(ctx, upsertJSON(t, `{"ref":"acme/web#1","reopen":true}`)); err != nil {
		t.Fatal(err)
	}

	// Reopen web-2 via refresh (triageOp.apply).
	d.Config.Projects = config.Projects{Repos: map[string]config.Project{"acme/web": {}}}
	d.Host.Rex = rextest.New(t).Client()
	d.Host.GH = ghExec(func(_ context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		issue := func(n string) string {
			return `{"number":` + n + `,"state":"open","title":"needs triage","html_url":"https://github.com/acme/web/issues/` + n +
				`","repository_url":"https://api.github.com/repos/acme/web"}`
		}
		switch {
		case call == "api rate_limit":
			return nil, errors.New("no budget")
		case strings.HasPrefix(call, "api graphql "):
			return ghBatch(t, map[string]string{"acme/web#1": issue("1"), "acme/web#2": issue("2")}, args)
		case strings.HasPrefix(call, "api --paginate search/issues?"):
			return []byte(`{"total_count":2,"items":[` + issue("1") + "," + issue("2") + `]}`), nil
		}
		t.Errorf("gh %s", call)
		return nil, errors.New("unexpected")
	})
	if _, err := d.refresh(ctx, RefreshInput{}); err != nil {
		t.Fatal(err)
	}

	r1, r2 := d.rec(t, "web-1"), d.rec(t, "web-2")
	for _, r := range []*record.Record{r1, r2} {
		p, err := r.Prompt()
		if err != nil {
			t.Fatal(err)
		}
		if r.State != note.Todo || r.Kind != record.KindTriage || r.Title != "needs triage" ||
			r.Summary != "" || len(r.Links) != 0 || r.Closed != "" ||
			r.Tier != "" || r.Route != "" || r.Pane != "" || r.Model != "" || r.Harness != "" ||
			r.Blocked || r.LeftTriage || r.Acked || r.WaitingSince != "" || p != nil || strings.TrimSpace(r.Body) != "notes to keep" {
			t.Errorf("%s not cleanly reopened: %+v, prompt=%v, body=%q", r.ID, r, p, r.Body)
		}
	}
	// Assert every field (other than record identity and run URL) matches between the two paths.
	if r1.State != r2.State || r1.Kind != r2.Kind || r1.Title != r2.Title || r1.Repo != r2.Repo ||
		r1.Tier != r2.Tier || r1.Route != r2.Route || !slices.Equal(r1.Labels, r2.Labels) ||
		r1.Summary != r2.Summary || !slices.Equal(r1.Links, r2.Links) || r1.Closed != r2.Closed ||
		r1.Pane != r2.Pane || r1.Model != r2.Model || r1.Harness != r2.Harness ||
		r1.Blocked != r2.Blocked || r1.LeftTriage != r2.LeftTriage || r1.Acked != r2.Acked ||
		r1.WaitingSince != r2.WaitingSince || r1.Body != r2.Body {
		t.Errorf("reopenTriage and refresh reopen diverged:\n  item_upsert: %+v\n  refresh:     %+v", r1, r2)
	}
}

// A triage whose agent is gone is reopened as a stalled one is.
func TestItemUpsertReopensAnExitedTriage(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	up := func(in string) (ItemUpsertOutput, error) { return d.itemUpsert(ctx, upsertJSON(t, in)) }
	if _, err := up(`{"ref":"acme/web#9","title":"flaky","kind":"triage"}`); err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]string{{"IN_PROGRESS", "dispatched"}, {"WAITING", "worker exited: pane s/p is gone"}} {
		if _, err := d.itemTransition(ctx, ItemTransitionInput{Item: "web-9", To: m[0], Summary: m[1]}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := up(`{"ref":"acme/web#9","reopen":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Record.State != "TODO" {
		t.Errorf("record %+v", out.Record)
	}
}

// A triage record turned into an issue gives up its agent's pane, kept for refresh to close its
// tab.
func TestItemUpsertTurningATriageIntoAnIssueKeepsItsPane(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	ctx := t.Context()
	up := func(in string) {
		t.Helper()
		if _, err := d.itemUpsert(ctx, upsertJSON(t, in)); err != nil {
			t.Fatal(err)
		}
	}
	up(`{"ref":"acme/web#9","title":"flaky","kind":"triage"}`)
	if _, err := d.records().Update(ctx, "2026-10-01", "test", "web-9", func(r *record.Record) error {
		r.Pane = "w1/p1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	up(`{"ref":"acme/web#9","kind":"issue"}`)
	r, err := d.records().Get("web-9")
	if err != nil {
		t.Fatal(err)
	}
	if r.Pane != "" || !slices.Equal(r.OldPanes, []string{"w1/p1"}) {
		t.Errorf("pane %q, old panes %q", r.Pane, r.OldPanes)
	}
}
