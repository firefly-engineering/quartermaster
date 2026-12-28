package refresh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// What the reconciler does with the runs it has settled, end to end. How a run is settled is
// package run's to test: nothing here publishes.

// sandboxedWS is a checkout whose report file holds report ("" writes none).
func sandboxedWS(t *testing.T, report string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-1")
	if err := os.MkdirAll(filepath.Join(ws, publish.ReportDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// boxedBy says a record's run is sandboxed by its harness's sandbox key alone (dispatch.Boxed).
func boxedBy(harnesses map[string]config.Harness) func(*record.Record) bool {
	cfg := config.Config{Harness: harnesses}
	return func(r *record.Record) bool { return dispatch.Boxed(cfg, r) }
}

func sandboxedReconciler(t *testing.T) Reconciler {
	return Reconciler{Rex: rextest.New(t).Client(), Git: noGit, Projects: config.Projects{Root: "/src"},
		Run: run.Settings{Published: boxedBy(map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}})}}
}

// The runs are settled once and reported among the other changes in record-id order, a batch
// after its members; what the plan applies is only the rest.
func TestRefreshReportsTheRunsItSettled(t *testing.T) {
	t.Parallel()
	const asks = `{"state":"WAITING","summary":"question: which db?"}`
	v := newVault(t)
	v.add("a-batch", "state: IN_PROGRESS\nkind: batch\ntitle: b\nharness: box\nws: "+sandboxedWS(t, asks)+"\n")
	v.add("b-member", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\nbatch: a-batch\n")
	v.add("c-closed", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\n")
	v.add("d-asks", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, asks)+"\n")
	v.add("e-silent", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, "")+"\n")
	rec := sandboxedReconciler(t)
	rec.Tracker = tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
		"o/r#1": {out: issue("OPEN", "", "")}, "o/r#2": {out: issue("CLOSED", "COMPLETED", byPR)}}}).run)

	plan := v.gather(rec)
	if r := v.get("d-asks"); r.State != note.Waiting || r.Phase != record.PhaseQuestion || r.Report == "" {
		t.Errorf("the run did not write its record: %+v", r)
	}
	if r := v.get("c-closed"); r.State != note.InProgress {
		t.Errorf("the plan's own change is written before it is applied: %+v", r)
	}
	applied, skipped, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range applied {
		got = append(got, a.Item+" "+a.To)
	}
	if want := []string{"c-closed DONE", "d-asks WAITING", "a-batch WAITING"}; !slices.Equal(got, want) {
		t.Errorf("applied %q, want %q", got, want)
	}
	if applied[1].Summary != "question: which db?" || applied[1].Report == "" || !applied[1].Settled {
		t.Errorf("applied %+v", applied[1])
	}
	if !slices.ContainsFunc(skipped, func(s Skipped) bool { return s.Item == "e-silent" && s.Reason == "no report yet" }) {
		t.Errorf("skipped %+v", skipped)
	}

	before := v.all()
	if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
		t.Errorf("refreshed again: applied %+v", applied)
	}
}

// A record that holds a report hash still moves on a later refresh: its PR merging makes it DONE.
func TestRecordWithReportStillMoves(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\nharness: box\nws: "+sandboxedWS(t, "")+"\nreport: abc\npublish: awaiting\n")
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", "")}}}
	rec := sandboxedReconciler(t)
	rec.Tracker = tracker.NewGitHub(gh.run)
	applied, skipped := v.run(rec)
	if len(applied) != 1 || applied[0].To != "DONE" {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	if r := v.get("w"); r.State != note.Done {
		t.Errorf("record %+v", r)
	}
}

// The follow-ups a record still owes are filed before any record is checked, and reported after
// the other changes.
func TestRefreshFilesOwedFollowupsFirst(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("a", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\n")
	v.add("z", "state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\n")
	if _, err := v.store.Update(t.Context(), date, "test", "z", func(r *record.Record) error {
		r.Followups = []record.Followup{{Key: "h/1", Repo: "o/r", Title: "found", Body: "b\nmarker\n", Pending: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	filer := trackertest.New(t)
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)}}}
	rec := sandboxedReconciler(t)
	rec.Run.Filer = filer
	rec.Tracker = tracker.NewGitHub(func(ctx context.Context, args ...string) ([]byte, error) {
		if len(filer.Filed()) != 1 {
			t.Error("a record was checked before the follow-ups were filed")
		}
		return gh.run(ctx, args...)
	})
	applied, _ := v.run(rec)
	if len(applied) != 2 || applied[0].Item != "a" || applied[1].Item != "z" || len(applied[1].Followups) != 1 {
		t.Fatalf("applied %+v", applied)
	}
	if f := v.get("z").Followups; len(f) != 1 || f[0].URL != applied[1].Followups[0] || f[0].Pending {
		t.Errorf("record %+v", f)
	}
}

// A record that reads but cannot be written is skipped with why, and stops no other's.
func TestRefreshSkipsARunItCannotWrite(t *testing.T) {
	t.Parallel()
	const asks = `{"state":"WAITING","summary":"question: which db?"}`
	v := newVault(t)
	v.add("a", "state: IN_PROGRESS\nkind: issue\ntitle: t\nlabels: [\"\"]\nharness: box\nws: "+sandboxedWS(t, asks)+"\n")
	v.add("b", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, asks)+"\n")
	applied, skipped := v.run(sandboxedReconciler(t))
	if len(applied) != 1 || applied[0].Item != "b" || applied[0].To != "WAITING" {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || skipped[0].Item != "a" || !strings.Contains(skipped[0].Reason, "label") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A refresh that fails once runs are settled names them in its error: they are written.
func TestInterruptedNamesTheSettledRuns(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("d", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, `{"state":"WAITING","summary":"question: which db?"}`)+"\n")
	failed := errors.New("vault down")
	err := v.gather(sandboxedReconciler(t)).Interrupted(failed)
	if !errors.Is(err, failed) || err.Error() != "vault down (already written: d WAITING)" {
		t.Errorf("err %v", err)
	}
	if err := v.gather(sandboxedReconciler(t)).Interrupted(failed); err != failed {
		t.Errorf("nothing written: err %v", err)
	}
}

// A run lock that cannot be had stops the refresh with why.
func TestRefreshStopsWhenARunCannotBeSettled(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, "")+"\n")
	recs, err := v.store.List(nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := sandboxedReconciler(t)
	rec.Run.Store, rec.Run.Date = v.store, date
	ctx, cancel := context.WithCancel(t.Context())
	unlock, err := v.store.Engine.LockRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	cancel()
	if plan := rec.Gather(ctx, recs); !errors.Is(plan.Err(), context.Canceled) {
		t.Errorf("err %v, want canceled", plan.Err())
	}
}

// checkout makes an empty directory that reads as a sandboxed run's clone, or, for a project, a
// checkout, of kind .jj or .git.
func checkout(t *testing.T, path, kind string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, kind, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A clone whose commits cannot be fetched stays, and its record is skipped with why.
func TestRefreshSkipsFailedCloneFetch(t *testing.T) {
	t.Parallel()
	ws := checkout(t, filepath.Join(t.TempDir(), "o", "r", "issue-1"), ".jj")
	project := checkout(t, filepath.Join(t.TempDir(), "r"), ".jj")
	v := newVault(t)
	v.add("i1", "state: DONE\nkind: issue\nref: o/r#1\nws: "+ws+"\nclosed: 2026-10-01\n")
	_, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rextest.New(t).Client(),
		Git: func(_ context.Context, args ...string) ([]byte, error) {
			if args[0] == "init" { // the repository the run's commits are handed over in
				return nil, os.MkdirAll(filepath.Join(args[len(args)-1], "objects", "info"), 0o755)
			}
			return nil, nil
		},
		Run:      run.Settings{PublisherDir: t.TempDir()},
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}},
		JJ: func(_ context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, "fetch") {
				return nil, errors.New("network down")
			}
			return nil, nil
		}})
	if len(skipped) != 1 || skipped[0].Item != "i1" || !strings.Contains(skipped[0].Reason, "network down") ||
		!strings.Contains(skipped[0].Reason, "retried next refresh") {
		t.Errorf("skipped %+v", skipped)
	}
	if _, err := os.Lstat(ws); err != nil {
		t.Errorf("the clone is gone: %v", err)
	}
	if r := v.get("i1"); r.WS != ws {
		t.Errorf("ws dropped: %+v", r)
	}
}

// A refresh sweeps the fetch-back branches of the runs that are over, one whose checkout it
// removes itself included, and keeps a live run's.
func TestRefreshSweepsStaleBranches(t *testing.T) {
	t.Parallel()
	project := checkout(t, filepath.Join(t.TempDir(), "r"), ".git")
	v := newVault(t)
	v.add("over", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nws: /ws/o/r/over-1\nclosed: 2026-10-01\n")
	v.add("live", "state: IN_REVIEW\nkind: issue\nrepo: o/r\nref: o/r#2\nws: /ws/o/r/live-1\n")
	var deleted []string
	git := func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "for-each-ref"):
			return []byte("refs/heads/qm/over-1/feat\nrefs/heads/qm/live-1/feat\nrefs/heads/qm/orphan/feat\n"), nil
		case slices.Contains(args, "update-ref"):
			deleted = append(deleted, args[len(args)-1])
		}
		return nil, nil
	}
	v.run(Reconciler{Rex: rextest.New(t).Client(), Git: git,
		Tracker:  tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#2": {out: issue("OPEN", "", "")}}}).run),
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}}})
	if want := []string{"refs/heads/qm/over-1/feat", "refs/heads/qm/orphan/feat"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %q, want %q", deleted, want)
	}
}

// The checkout a rework left spare goes once its run is published and the run's tab is closed,
// and the run's own once the record is finished.
func TestRefreshRemovesTheSpareCheckout(t *testing.T) {
	t.Parallel()
	const own, spare = "/ws/o/r/issue-1+rework", "/ws/o/r/issue-1"
	v := newVault(t)
	v.add("r-1", "state: IN_REVIEW\nkind: issue\nref: o/r#1\npr: o/r#5\nphase: published\npane: w1/p1\nws: "+own+"\nspare_ws: "+spare+"\n")
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	replies := map[string]reply{"o/r#1": {out: issue("OPEN", "", "")}}
	rec := Reconciler{Rex: rx.Client(), Git: noGit, Projects: config.Projects{Root: "/src"},
		Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: replies}).run)}

	applied, _ := v.run(rec)
	if r := v.get("r-1"); r.Pane != "" || r.SpareWS != spare || rx.Writes() != "close w1/t1\n" {
		t.Fatalf("applied %+v, record %+v", applied, r)
	}
	applied, _ = v.run(rec)
	if r := v.get("r-1"); r.SpareWS != "" || r.WS != own || len(applied) != 1 || applied[0].Workspace != spare {
		t.Fatalf("applied %+v, record %+v", applied, r)
	}
	replies["o/r#1"] = reply{out: issue("CLOSED", "COMPLETED", byPR)}
	applied, _ = v.run(rec)
	if r := v.get("r-1"); r.State != note.Done || r.WS != "" || len(applied) != 1 || applied[0].Workspace != own {
		t.Fatalf("applied %+v, record %+v", applied, r)
	}
}

// A rework's spare checkout on another machine, all its record has left once the run's own is removed or the
// record is reopened, is removed there, and stays on the record until it is.
func TestRefreshRemovesTheSpareCheckoutElsewhere(t *testing.T) {
	t.Parallel()
	const spare = "/ws/o/r/issue-1"
	for name, fm := range map[string]string{"published": "state: IN_REVIEW\npr: o/r#5\nphase: published\n", "reopened": "state: TODO\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("r-1", fm+"kind: issue\nref: o/r#1\nmachine: shirka\nspare_environment: +none\nspare_ws: "+spare+"\n")
			here, there := environmenttest.New(t), environmenttest.New(t)
			cfg := config.Config{Machine: map[string]config.Machine{"shirka": {Rex: "shirka"}}}
			rec := Reconciler{Rex: rextest.New(t).Client(), Machines: map[string]rex.Client{"shirka": rextest.New(t).Client()},
				Git: noGit, Projects: config.Projects{Root: "/src"},
				Tracker:     tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("OPEN", "", "")}}}).run),
				Environment: environment.Set{Default: here, Away: cfg.Elsewhere, Elsewhere: map[string]environment.There{"shirka": {Host: there}}}}
			rec.Run.Away = func(r *record.Record, ws string) bool { return dispatch.Away(cfg, r, ws) }

			there.Leave("machine shirka is not reachable")
			applied, skipped := v.run(rec)
			if r := v.get("r-1"); r.SpareWS != spare || r.Machine != "shirka" || len(applied) != 0 || !strings.Contains(fmt.Sprint(skipped), "not reachable; retried next refresh") {
				t.Fatalf("not reachable: applied %+v, skipped %+v, record %+v", applied, skipped, r)
			}
			there.Leave()
			applied, _ = v.run(rec)
			if r := v.get("r-1"); r.SpareWS != "" || r.Machine != "" || len(applied) != 1 || applied[0].Workspace != spare {
				t.Fatalf("applied %+v, record %+v", applied, r)
			}
			if got := there.Removed(); len(got) != 2 || got[1].Path != spare {
				t.Errorf("removed there: %+v", got)
			}
		})
	}
}
