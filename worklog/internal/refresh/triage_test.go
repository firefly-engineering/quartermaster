package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

func ghRef(n int) tracker.Ref { return tracker.Ref{Repo: "o/r", N: n} }

// repos is the configuration of the projects o/r, plus those named.
func repos(more ...string) config.Projects {
	p := config.Projects{Repos: map[string]config.Project{"o/r": {}}}
	for _, m := range more {
		p.Repos[m] = config.Project{}
	}
	return p
}

// triageRun gathers and applies one refresh of v over the fake trackers router, and returns what
// was applied and skipped, and the warnings.
func triageRun(t *testing.T, v *vault, router tracker.Router, projects config.Projects) (applied []Applied, skipped []Skipped, warns []string) {
	t.Helper()
	return triageRunWatched(t, v, router, projects, nil)
}

// triageRunWatched is triageRun with the issues of open records read through watch, as the
// worklog's own refresh reads them.
func triageRunWatched(t *testing.T, v *vault, router tracker.Router, projects config.Projects, watch *Watch) (applied []Applied, skipped []Skipped, warns []string) {
	t.Helper()
	plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rextest.New(t).Client(), Projects: projects, Watch: watch})
	applied, skipped, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	return applied, skipped, plan.Warnings()
}

func ids(applied []Applied) []string {
	var out []string
	for _, a := range applied {
		out = append(out, a.Item+" "+a.From+">"+a.To)
	}
	return out
}

const disclaimer = tracker.TriageDisclaimer + "\n\nmore please"

// Each candidate rule adds one TODO record of kind triage with the issue's ref and title, its id
// derived from the ref; an issue that is no candidate adds none.
func TestTriageCandidatesBecomeRecords(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "no label"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "needs triage — now", Labels: []string{"bug", "needs-triage"}})
	gh.Add(tracker.Issue{Ref: ghRef(3), Title: "replied", Labels: []string{"needs-info"}, Author: "ann",
		Comments: []tracker.Comment{{Author: "bot", Text: disclaimer}, {Author: "ann", Text: "here"}}})
	gh.Add(tracker.Issue{Ref: ghRef(4), Title: "waiting", Labels: []string{"needs-info"}, Author: "ann",
		Comments: []tracker.Comment{{Author: "bot", Text: disclaimer}}})
	gh.Add(tracker.Issue{Ref: ghRef(5), Title: "ready", Labels: []string{"ready-for-agent"}})
	gh.Add(tracker.Issue{Ref: ghRef(6), Title: "human", Labels: []string{"ready-for-human"}})
	gh.Add(tracker.Issue{Ref: ghRef(7), Title: "closed", State: tracker.Closed})
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/other", N: 8}, Title: "elsewhere"})
	v := newVault(t)
	applied, _, warns := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"r-1 >TODO", "r-2 >TODO", "r-3 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 0 {
		t.Errorf("warnings %q", warns)
	}
	for id, title := range map[string]string{"r-1": "no label", "r-2": "needs triage - now", "r-3": "replied"} {
		r := v.get(id)
		if r.Kind != record.KindTriage || r.State != note.Todo || r.Title != title || r.Repo != "o/r" || r.Created != date ||
			r.Ref != ghRef(int(id[2]-'0')) {
			t.Errorf("%s is %+v", id, r)
		}
	}
	for _, id := range []string{"r-4", "r-5", "r-7"} {
		if _, err := v.store.Get(id); err == nil {
			t.Errorf("a non-candidate was written: %s", id)
		}
	}
	if got := gh.OwnerQueries(); len(got) != 1 || got[0].Owner != "o" || !got[0].Since.IsZero() || len(gh.Triages()) != 0 {
		t.Errorf("owner searches %+v, per-project calls %q", got, gh.Triages())
	}
}

// An unchanged candidate rewrites nothing, and a second refresh changes no byte.
func TestTriageIsIdempotent(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "no label"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "gone soon", Labels: []string{"needs-triage"}})
	v := newVault(t)
	applied, _, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if len(applied) != 2 {
		t.Fatalf("applied %+v", applied)
	}
	before := v.all()
	applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if v.all() != before || len(applied) != 0 {
		t.Errorf("a second refresh applied %+v:\n%s", applied, v.all())
	}
	// The issue leaves triage: its record is DONE, and a third refresh leaves that alone too.
	_ = gh.SetLabel(t.Context(), ghRef(2), "ready-for-agent", true)
	_ = gh.SetLabel(t.Context(), ghRef(2), "needs-triage", false)
	applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"r-2 TODO>DONE"}; !slices.Equal(ids(applied), want) {
		t.Fatalf("applied %q", ids(applied))
	}
	if r := v.get("r-2"); r.State != note.Done || !r.LeftTriage || r.Summary != "left triage: labelled ready-for-agent" || r.Closed != date {
		t.Errorf("r-2 is %+v", r)
	}
	closed := v.all()
	applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if v.all() != closed || len(applied) != 0 {
		t.Errorf("a refresh after the move applied %+v", applied)
	}
}

// A record leaves triage, DONE with a summary naming why, when its issue closes, is labelled
// past triage, or waits on its reporter; it is touched only when it is a triage record of a
// ref the project's trackers cover.
func TestTriageClosesRecordsThatLeave(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), State: tracker.Closed, Reason: tracker.NotPlanned})
	gh.Add(tracker.Issue{Ref: ghRef(2), Labels: []string{"wontfix"}})
	gh.Add(tracker.Issue{Ref: ghRef(3), Labels: []string{"needs-info"}, Author: "ann",
		Comments: []tracker.Comment{{Author: "bot", Text: disclaimer}}})
	gh.Add(tracker.Issue{Ref: ghRef(4), Title: "four, still to triage"})
	gh.Add(tracker.Issue{Ref: ghRef(5), State: tracker.Closed})
	gh.Add(tracker.Issue{Ref: ghRef(6), State: tracker.Closed})
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/other", N: 7}, State: tracker.Closed})
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\n")
	v.add("r-2", "state: IN_PROGRESS\nkind: triage\nrepo: o/r\nref: o/r#2\ntitle: two\n")
	v.add("r-3", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#3\ntitle: three\nsummary: waiting on someone\n")
	v.add("r-4", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#4\ntitle: four, still to triage\n")
	v.add("mine", "state: TODO\nkind: action\ntitle: a note of the user's own\ndone: false\n")
	v.add("other-7", "state: TODO\nkind: triage\nrepo: o/r\nref: o/other#7\ntitle: another repo's\n")
	v.add("r-5", "state: DONE\nkind: triage\nrepo: o/r\nref: o/r#5\ntitle: five\nsummary: done by the user\nclosed: 2026-10-01\n")
	v.add("r-6", "state: TODO\nkind: issue\nrepo: o/r\nref: o/r#6\ntitle: six, an issue's own record\n")
	applied, _, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	want := []Applied{
		{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "DONE", Summary: "left triage: closed as not planned"}},
		{Applied: run.Applied{Item: "r-2", Ref: "o/r#2", From: "IN_PROGRESS", To: "DONE", Summary: "left triage: labelled wontfix"}},
		{Applied: run.Applied{Item: "r-3", Ref: "o/r#3", From: "WAITING", To: "DONE", Summary: "left triage: waiting on the reporter (needs-info)"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v\nwant %+v", applied, want)
	}
	for _, id := range []string{"r-1", "r-2", "r-3"} {
		if r := v.get(id); !r.LeftTriage {
			t.Errorf("%s did not record left_triage: %+v", id, r)
		}
	}
	for id, state := range map[string]note.State{"r-4": note.Todo, "mine": note.Todo, "other-7": note.Todo, "r-5": note.Done, "r-6": note.Todo} {
		if r := v.get(id); r.State != state || r.LeftTriage {
			t.Errorf("%s was touched: %+v", id, r)
		}
	}
	if r := v.get("r-5"); r.Summary != "done by the user" {
		t.Errorf("r-5 %+v", r)
	}
}

// A record's project need not be named by the config for the record to be closed: bosun's triage
// pass and item_upsert make records in projects reached by convention. No candidate of such a
// project is added.
func TestTriageClosesRecordsOfUnnamedProjects(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Labels: []string{"bug", "ready-for-agent"}})
	gh.Add(tracker.Issue{Ref: ghRef(2), Labels: []string{"needs-triage"}})
	gh.Add(tracker.Issue{Ref: ghRef(3), Title: "no record"})
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\nlabels: [needs-triage]\n")
	v.add("r-2", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#2\ntitle: two\n")
	applied, skipped, _ := triageRun(t, v, tracker.Router{GitHub: gh}, config.Projects{})
	want := []Applied{
		{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "DONE", Summary: "left triage: labelled ready-for-agent"}},
		{Applied: run.Applied{Item: "r-2", Ref: "o/r#2", From: "TODO", To: "TODO", Summary: "relabelled: needs-triage"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) || len(skipped) != 0 {
		t.Errorf("applied %+v, skipped %+v\nwant %+v", applied, skipped, want)
	}
	if got := v.get("r-1").Labels; !slices.Equal(got, []string{"bug", "ready-for-agent"}) {
		t.Errorf("r-1 labels %q", got)
	}
	if got := gh.Triages(); len(got) != 0 {
		t.Errorf("triage calls %q", got)
	}
	before := v.all()
	if applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, config.Projects{}); v.all() != before || len(applied) != 0 {
		t.Errorf("a second refresh applied %+v", applied)
	}
}

// A refresh never reopens what the user finished, but reopens a record it closed itself when its
// issue needs triage again (a reporter's reply), and retitles a renamed issue.
func TestTriageReopensItsOwnRecords(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "needs triage again"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "user done"})
	gh.Add(tracker.Issue{Ref: ghRef(3), Title: "renamed"})
	gh.Add(tracker.Issue{Ref: ghRef(4), Title: "dropped by the user"})
	v := newVault(t)
	v.add("r-1", "state: DONE\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: old\ntier: design\nroute: /triage\nsummary: 'left triage: labelled wontfix'\nlinks: [https://example.com]\npane: w1/p1\nmodel: opus\nharness: claude\nclosed: 2026-10-01\n")
	if _, err := v.store.Update(t.Context(), date, "test", "r-1", func(r *record.Record) error {
		r.Body = "free notes\n"
		return r.SetPrompt("o/r", "/triage https://github.com/o/r/issues/1")
	}); err != nil {
		t.Fatal(err)
	}
	v.add("r-2", "state: DONE\nkind: triage\nrepo: o/r\nref: o/r#2\ntitle: user done\nsummary: handled by hand\nclosed: 2026-10-01\n")
	v.add("r-3", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#3\ntitle: old name\n")
	v.add("r-4", "state: DROPPED\nkind: triage\nrepo: o/r\nref: o/r#4\ntitle: dropped by the user\nsummary: not now\nclosed: 2026-10-01\n")
	applied, _, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	want := []Applied{
		{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "DONE", To: "DONE"}}, // the finished triage's pane, gone from rex
		{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "DONE", To: "TODO", Summary: "needs triage again: needs triage again"}},
		{Applied: run.Applied{Item: "r-3", Ref: "o/r#3", From: "TODO", To: "TODO", Summary: "retitled: renamed"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v\nwant %+v", applied, want)
	}
	r1 := v.get("r-1")
	p1, err := r1.Prompt()
	if err != nil {
		t.Fatal(err)
	}
	if r1.State != note.Todo || r1.LeftTriage || r1.Summary != "" || len(r1.Links) != 0 || r1.Closed != "" || r1.Title != "needs triage again" ||
		r1.Tier != "" || r1.Route != "" || r1.Pane != "" || r1.Model != "" || r1.Harness != "" || r1.Blocked || p1 != nil ||
		strings.TrimSpace(r1.Body) != "free notes" {
		t.Errorf("r-1 %+v, prompt=%v, body=%q", r1, p1, r1.Body)
	}
	if r := v.get("r-3"); r.Title != "renamed" || r.State != note.Todo {
		t.Errorf("r-3 %+v", r)
	}
	if r := v.get("r-2"); r.State != note.Done || r.Summary != "handled by hand" {
		t.Errorf("r-2 %+v", r)
	}
	if r := v.get("r-4"); r.State != note.Dropped || r.Title != "dropped by the user" {
		t.Errorf("r-4 %+v", r)
	}
}

// A DONE triage record that left triage is still reopened by refresh after its summary is
// reworded, because refresh reads `left_triage`, not the summary.
func TestTriageReopensAfterRewordedSummary(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "bug", Labels: []string{"ready-for-agent"}})
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: bug\n")
	applied, _, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"r-1 TODO>DONE"}; !slices.Equal(ids(applied), want) {
		t.Fatalf("close applied %q", ids(applied))
	}
	if r := v.get("r-1"); !r.LeftTriage || r.Summary != "left triage: labelled ready-for-agent" {
		t.Fatalf("after close: %+v", r)
	}
	if raw := v.raw("r-1"); !strings.Contains(raw, "\nleft_triage: true\n") {
		t.Fatalf("close did not write left_triage key on disk:\n%s", raw)
	}
	// Reword the summary by hand; the record keeps `left_triage: true`.
	if _, err := v.store.Update(t.Context(), date, "test", "r-1", func(r *record.Record) error {
		return r.Move(note.Done, "triaged by the team", date)
	}); err != nil {
		t.Fatal(err)
	}
	if r := v.get("r-1"); !r.LeftTriage || r.Summary != "triaged by the team" {
		t.Fatalf("after reword: %+v", r)
	}
	// The issue returns to triage: refresh reopens it despite the reworded summary.
	_ = gh.SetLabel(t.Context(), ghRef(1), "ready-for-agent", false)
	_ = gh.SetLabel(t.Context(), ghRef(1), "needs-triage", true)
	applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"r-1 DONE>TODO"}; !slices.Equal(ids(applied), want) {
		t.Fatalf("reopen applied %q, want %q", ids(applied), want)
	}
	if r := v.get("r-1"); r.State != note.Todo || r.LeftTriage || r.Summary != "" {
		t.Errorf("after reopen: %+v", r)
	}
}

// A ref another kind of record already tracks is not added a second time, and an id taken by
// other refs is reported, not overwritten.
func TestTriageSkipsTrackedAndTakenIds(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "in the queue already"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "taken id"})
	v := newVault(t)
	v.add("r-1", "state: IN_PROGRESS\nkind: issue\nrepo: o/r\nref: o/r#1\ntitle: in the queue already\n")
	v.add("r-2", "state: TODO\nkind: issue\nrepo: a/r\nref: a/r#2\ntitle: another owner's\n")
	v.add("o-r-2", "state: TODO\nkind: issue\nrepo: b/r\nref: b/r#2\ntitle: a third owner's\n")
	before := v.all()
	applied, skipped, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v:\n%s", applied, v.all())
	}
	if i := slices.IndexFunc(skipped, func(s Skipped) bool { return s.Ref == "o/r#2" }); i < 0 || !strings.Contains(skipped[i].Reason, "taken by another ref") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A project with a Linear team lists the team, not the repo; a project with a private tracker
// lists it too, by labels alone; each record's id comes from its ref.
func TestTriageLinearAndPrivate(t *testing.T) {
	t.Parallel()
	lin := trackertest.New(t)
	eng := func(n int) tracker.Ref { return tracker.Ref{Workspace: "acme", Team: "ENG", N: n} }
	lin.Add(tracker.Issue{Ref: eng(1), Title: "in the triage state", StateType: "triage", Labels: []string{"ready-for-agent"}})
	lin.Add(tracker.Issue{Ref: eng(2), Title: "bare"})
	lin.Add(tracker.Issue{Ref: eng(3), Title: "started", StateType: "started", Labels: []string{"ready-for-agent"}})
	lin.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "OPS", N: 4}, Title: "another team"})
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(9), Title: "a repo issue, which a Linear project does not list"})
	bw := trackertest.New(t)
	task := func(id string) tracker.Ref { return tracker.Ref{Repo: "o/r", Task: id} }
	bw.Add(tracker.Issue{Ref: task("bw-a1b2"), Title: "private bare"})
	bw.Add(tracker.Issue{Ref: task("bw-c3d4"), Title: "private triage", Labels: []string{"needs-triage"}})
	bw.Add(tracker.Issue{Ref: task("bw-e5f6"), Title: "private ready", Labels: []string{"ready-for-agent"}})
	bw.Add(tracker.Issue{Ref: task("bw-g7h8"), Title: "private needs-info", Labels: []string{"needs-info"},
		Comments: []tracker.Comment{{Author: "anyone", Text: "free text"}}})
	projects := config.Projects{Repos: map[string]config.Project{"o/r": {
		Linear: &config.LinearTeam{Team: "acme/ENG"}, Private: &private.Config{Remote: "private"}}}}
	v := newVault(t)
	applied, _, warns := triageRun(t, v, tracker.Router{GitHub: gh, Linear: lin, Beadwork: bw}, projects)
	if want := []string{"acme-eng-1 >TODO", "acme-eng-2 >TODO", "beadwork-bw-a1b2 >TODO", "beadwork-bw-c3d4 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 0 || len(gh.Triages()) != 0 {
		t.Errorf("warnings %q, gh asked %q", warns, gh.Triages())
	}
	if !slices.Equal(lin.Triages(), []string{"acme/ENG"}) || !slices.Equal(bw.Triages(), []string{"o/r"}) {
		t.Errorf("linear asked %q, bw asked %q", lin.Triages(), bw.Triages())
	}
	if r := v.get("acme-eng-1"); r.Ref != eng(1) || r.Title != "in the triage state" || r.Repo != "o/r" || r.Kind != record.KindTriage {
		t.Errorf("acme-eng-1 %+v", r)
	}
	if r := v.get("beadwork-bw-c3d4"); r.Ref != task("bw-c3d4") || r.Title != "private triage" {
		t.Errorf("beadwork-bw-c3d4 %+v", r)
	}
}

// A tracker that fails is a warning naming the project; the others' candidates are written, and
// the failed tracker's records are not closed.
func TestTriageFailureWarns(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "closed, but its tracker cannot be listed", State: tracker.Closed})
	gh.FailTriage("o/r", errors.New("gh: rate limited"))
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, Title: "private bare"})
	web := trackertest.New(t)
	web.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/web", N: 3}, Title: "web issue"})
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: closed\n")
	projects := config.Projects{Repos: map[string]config.Project{"o/r": {Private: &private.Config{Remote: "private"}}, "o/web": {}}}
	router := tracker.Router{GitHub: perProject{gh, web}, Beadwork: bw}
	applied, _, warns := triageRun(t, v, router, projects)
	if want := []string{"beadwork-bw-a1b2 >TODO", "web-3 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 1 || warns[0] != "o/r: triage candidates from gh: gh: rate limited" {
		t.Errorf("warnings %q", warns)
	}
	if r := v.get("r-1"); r.State != note.Todo {
		t.Errorf("a record of the failed tracker moved: %+v", r)
	}
}

// perProject answers Triage from the first of its fakes that knows the project, as one GitHub does
// for every repo; the other methods are the first's.
type perProject struct{ a, b *trackertest.Fake }

func (p perProject) pick(project string) *trackertest.Fake {
	if project == "o/web" {
		return p.b
	}
	return p.a
}

func (p perProject) Triage(ctx context.Context, project string) ([]tracker.Issue, error) {
	return p.pick(project).Triage(ctx, project)
}

func (p perProject) Issue(ctx context.Context, ref tracker.Ref) (tracker.Issue, error) {
	return p.pick(ref.Repo).Issue(ctx, ref)
}

func (p perProject) Ready(ctx context.Context, project string, f tracker.Filter) ([]tracker.Issue, error) {
	return p.pick(project).Ready(ctx, project, f)
}

func (p perProject) Comment(ctx context.Context, ref tracker.Ref, body string) error {
	return p.pick(ref.Repo).Comment(ctx, ref, body)
}

func (p perProject) SetLabel(ctx context.Context, ref tracker.Ref, label string, on bool) error {
	return p.pick(ref.Repo).SetLabel(ctx, ref, label, on)
}

func (p perProject) SetState(ctx context.Context, ref tracker.Ref, s tracker.State, r tracker.Reason) error {
	return p.pick(ref.Repo).SetState(ctx, ref, s, r)
}

// A missing tracker is a warning too, and a Reconciler with no Sources lists nothing.
func TestTriageUnavailable(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	applied, _, warns := triageRun(t, v, tracker.Router{Beadwork: trackertest.New(t)}, repos())
	if len(applied) != 0 || len(warns) != 1 || warns[0] != "o/r: triage candidates from gh: gh: not available" {
		t.Errorf("applied %+v, warnings %q", applied, warns)
	}
	plan := v.gather(Reconciler{Rex: rextest.New(t).Client(), Projects: repos()})
	if len(plan.triage) != 0 || len(plan.Warnings()) != 0 {
		t.Errorf("a Reconciler with no Sources triaged: %+v", plan)
	}
}

// A triage record and the issue record for the same ref are one record: the triage record keeps
// its place when bosun makes the issue ready, and a refresh then leaves it alone, since it is
// the issue's now.
func TestTriageRecordBecomesTheIssueRecord(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(6), Title: "six"})
	v := newVault(t)
	applied, _, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"r-6 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Fatalf("applied %q", ids(applied))
	}
	// The issue is picked: its record is an issue now, and in progress.
	if _, err := v.store.Update(t.Context(), date, "test", "r-6", func(r *record.Record) error {
		r.Kind, r.State, r.Summary = record.KindIssue, note.InProgress, "dispatched"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := v.all()
	_ = gh.SetLabel(t.Context(), ghRef(6), "ready-for-agent", true)
	applied, _, _ = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if v.all() != before || len(applied) != 0 {
		t.Errorf("applied %+v:\n%s", applied, v.all())
	}
}

// searchEndpoint is what the owner-wide triage search of owner asks gh for.
func searchEndpoint(owner string) string {
	return "search/issues?advanced_search=true&per_page=100&q=" + url.QueryEscape("user:"+owner+
		" is:issue archived:false state:open -label:ready-for-agent -label:ready-for-human -label:wontfix")
}

func searchItem(repo string, n int, title string, labels ...string) string {
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = `{"name":"` + l + `"}`
	}
	return fmt.Sprintf(`{"number":%d,"title":%q,"state":"open","repository_url":"https://api.github.com/repos/%s","user":{"login":"ann"},"labels":[%s]}`,
		n, title, repo, strings.Join(ls, ","))
}

func searchPage(items ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"incomplete_results":false,"items":[%s]}`, len(items), strings.Join(items, ","))
}

// The projects of one owner cost one search, whatever their number: only the configured ones'
// issues are kept, under the configuration's spelling, by issue number.
func TestTriageOneSearchPerOwner(t *testing.T) {
	t.Parallel()
	fake := ghcachetest.New()
	fake.Set(searchEndpoint("o"), "", searchPage(
		searchItem("o/r", 1, "old"),
		searchItem("O/Web", 3, "web"),
		searchItem("o/r", 2, "new", "needs-triage", "needs-info"),
		searchItem("o/unconfigured", 4, "elsewhere"),
	))
	v := newVault(t)
	applied, _, warns := triageRun(t, v, tracker.Router{GitHub: tracker.NewGitHub(fake.Run)}, repos("o/web", "o/quiet"))
	if want := []string{"r-1 >TODO", "r-2 >TODO", "web-3 >TODO"}; !slices.Equal(ids(applied), want) || len(warns) != 0 {
		t.Errorf("applied %q, warnings %q, want %q", ids(applied), warns, want)
	}
	if got := fake.Calls(); len(got) != 1 {
		t.Errorf("gh calls %q, want the one search", got)
	}
	if r := v.get("web-3"); r.Ref != (tracker.Ref{Repo: "o/web", N: 3}) || r.Repo != "o/web" {
		t.Errorf("web-3 %+v", r)
	}
}

// A needs-info candidate's comments are read, through the ETag cache, and it is listed only once
// its reporter replied.
func TestTriageReadsNeedsInfoComments(t *testing.T) {
	t.Parallel()
	fake := ghcachetest.New()
	fake.Set(searchEndpoint("o"), "", searchPage(
		searchItem("o/r", 1, "replied", "needs-info"),
		searchItem("o/r", 2, "silent", "needs-info"),
	))
	comment := func(login, body string) string {
		b, _ := json.Marshal(map[string]any{"user": map[string]any{"login": login}, "body": body})
		return string(b)
	}
	fake.Set("repos/o/r/issues/1/comments?per_page=100", `W/"c1"`, "["+comment("bot", disclaimer)+","+comment("ann", "here")+"]")
	fake.Set("repos/o/r/issues/2/comments?per_page=100", `W/"c2"`, "["+comment("bot", disclaimer)+"]")
	gh := tracker.NewGitHub(ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(fake.Run))
	v := newVault(t)
	for i, want := range [][]string{{"r-1 >TODO"}, nil} {
		applied, _, warns := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
		if !slices.Equal(ids(applied), want) || len(warns) != 0 {
			t.Errorf("refresh %d: applied %q, warnings %q, want %q", i, ids(applied), warns, want)
		}
	}
	if _, notModified := fake.Answers(); notModified != 2 {
		t.Errorf("%d comment reads answered 304, want 2", notModified)
	}
}

// An owner search that cannot hold every candidate falls back to the per-project listing.
func TestTriageOwnerSearchFallsBack(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{tracker.ErrTruncated, tracker.ErrIncomplete} {
		gh := trackertest.New(t)
		gh.Add(tracker.Issue{Ref: ghRef(1), Title: "one"})
		gh.FailOwner("o", fmt.Errorf("triage candidates of o: %w", cause))
		applied, _, warns := triageRun(t, newVault(t), tracker.Router{GitHub: gh}, repos("o/web"))
		if want := []string{"r-1 >TODO"}; !slices.Equal(ids(applied), want) || len(warns) != 0 {
			t.Errorf("%v: applied %q, warnings %q", cause, ids(applied), warns)
		}
		if got := gh.Triages(); !slices.Equal(got, []string{"o/r", "o/web"}) {
			t.Errorf("%v: per-project calls %q", cause, got)
		}
	}
}

// An epic parent with no state label is no candidate, whether its project is listed by the owner's
// search or on its own; one labelled needs-triage is. An open record of the former is closed as
// its issue is read, alone or in Watch's batch, and reopened once the issue has no sub-issues; one the user closed is not.
func TestTriageEpicParents(t *testing.T) {
	t.Parallel()
	const count = `,"sub_issues_summary":{"total":2}}`
	epic := func(item string) string { return strings.TrimSuffix(item, "}") + count }
	issue := func(n int) string {
		return fmt.Sprintf(`{"title":"t%d","state":"open","html_url":"https://github.com/o/r/issues/%d","labels":[]}`, n, n)
	}
	listItem := func(n, subIssues int, labels string) string {
		return fmt.Sprintf(`{"number":%d,"title":"t%d","url":"https://github.com/o/r/issues/%d","labels":[%s],"subIssuesSummary":{"total":%d}}`,
			n, n, n, labels, subIssues)
	}
	for _, c := range []struct {
		name string
		// gh answers args when the unlabelled issues 1, 3 and 4 have sub-issues, or no longer do.
		gh func(epics bool, args string) (string, bool)
	}{
		{"owner listing", func(epics bool, args string) (string, bool) {
			if !strings.Contains(args, "search/issues") {
				return "", false
			}
			items := []string{epic(searchItem("o/r", 2, "t2", "needs-triage"))}
			for _, n := range []int{1, 3, 4} {
				it := searchItem("o/r", n, fmt.Sprintf("t%d", n))
				if epics {
					it = epic(it)
				}
				items = append(items, it)
			}
			return searchPage(items...), true
		}},
		{"per-project listing", func(epics bool, args string) (string, bool) {
			total := 0
			if epics {
				total = 2
			}
			switch {
			case strings.Contains(args, "search/issues"):
				return `{"total_count":0,"incomplete_results":true,"items":[]}`, true
			case args == "api repos/o/r":
				return `{"has_issues":true}`, true
			case strings.HasPrefix(args, "issue list") && strings.HasSuffix(args, "--label needs-info"):
				return "[]", true
			case strings.HasPrefix(args, "issue list"):
				return "[" + strings.Join([]string{listItem(1, total, ""), listItem(2, 2, `{"name":"needs-triage"}`),
					listItem(3, total, ""), listItem(4, total, "")}, ",") + "]", true
			}
			return "", false
		}},
	} {
		check := func(t *testing.T, watched bool) {
			t.Parallel()
			epics := true
			gh := tracker.NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
				line := strings.Join(args, " ")
				if out, ok := c.gh(epics, line); ok {
					return []byte(out), nil
				}
				if !watched && line == "api repos/o/r/issues/1" {
					return []byte(epic(issue(1))), nil
				}
				if watched && strings.HasPrefix(line, "api graphql") {
					summary := ""
					if strings.Contains(line, "subIssuesSummary { total }") {
						summary = `,"subIssuesSummary":{"total":2}`
					}
					node := `{"__typename":"Issue","title":"t","issueState":"OPEN"` + summary + `}`
					return []byte(`{"data":{"repository":{"i1":` + node + `,"i2":` + node + `}}}`), nil
				}
				return nil, fmt.Errorf("unexpected gh %s", line)
			})
			var watch *Watch
			if watched {
				watch = &Watch{GitHub: gh}
			}
			v := newVault(t)
			v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: t1\n")
			v.add("r-4", "state: DONE\nkind: triage\nrepo: o/r\nref: o/r#4\ntitle: t4\nsummary: done by the user\nclosed: 2026-10-01\n")
			applied, skipped, warns := triageRunWatched(t, v, tracker.Router{GitHub: gh}, repos(), watch)
			if want := []string{"r-2 >TODO", "r-1 TODO>DONE"}; !slices.Equal(ids(applied), want) || len(skipped) != 0 || len(warns) != 0 {
				t.Fatalf("applied %q, skipped %+v, warnings %q, want %q", ids(applied), skipped, warns, want)
			}
			if r := v.get("r-1"); !r.LeftTriage || r.Summary != "left triage: an epic parent" {
				t.Errorf("r-1 is %+v", r)
			}
			epics = false
			applied, _, warns = triageRunWatched(t, v, tracker.Router{GitHub: gh}, repos(), watch)
			if want := []string{"r-1 DONE>TODO", "r-3 >TODO"}; !slices.Equal(ids(applied), want) || len(warns) != 0 {
				t.Errorf("without sub-issues: applied %q, warnings %q, want %q", ids(applied), warns, want)
			}
			if r := v.get("r-4"); r.State != note.Done || r.Summary != "done by the user" {
				t.Errorf("r-4 is %+v", r)
			}
		}
		t.Run(c.name, func(t *testing.T) { check(t, false) })
		t.Run(c.name+", watched", func(t *testing.T) { check(t, true) })
	}
}

// Any other failure of the owner search, or of a needs-info issue's comments, is a warning per
// project it hides, and closes none of their records.
func TestTriageOwnerFailureWarns(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), State: tracker.Closed})
	gh.FailOwner("o", errors.New("gh: rate limited"))
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: closed\n")
	applied, _, warns := triageRun(t, v, tracker.Router{GitHub: gh}, repos("o/web"))
	want := []string{"o/r: triage candidates from gh: gh: rate limited", "o/web: triage candidates from gh: gh: rate limited"}
	if len(applied) != 0 || !slices.Equal(warns, want) || len(gh.Triages()) != 0 {
		t.Errorf("applied %+v, warnings %q, per-project calls %q", applied, warns, gh.Triages())
	}

	gh.FailOwner("o", nil)
	gh.Add(tracker.Issue{Ref: ghRef(2), Labels: []string{"needs-info"}, Author: "ann"})
	gh.Fail(ghRef(2), errors.New("gh: boom"))
	applied, _, warns = triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	if want := []string{"o/r: triage candidates from gh: gh: boom"}; len(applied) != 0 || !slices.Equal(warns, want) {
		t.Errorf("applied %+v, warnings %q", applied, warns)
	}
}

// A project whose GitHub repo has issues disabled is absent from the search: no candidates, and
// no warning.
func TestTriageIssuesDisabledWarnsNothing(t *testing.T) {
	t.Parallel()
	fake := ghcachetest.New()
	fake.Set(searchEndpoint("o"), "", searchPage())
	v := newVault(t)
	applied, skipped, warns := triageRun(t, v, tracker.Router{GitHub: tracker.NewGitHub(fake.Run)}, repos())
	if len(applied) != 0 || len(skipped) != 0 || len(warns) != 0 {
		t.Errorf("applied %+v, skipped %+v, warnings %q; want all empty", applied, skipped, warns)
	}
}

// A triage that asked the reporter for more (needs-info) still waits on someone, and one still
// running may just have labelled its issue: refresh leaves both open. An issue closed, or past
// triage, ends them as any other.
func TestTriageKeepsWhatAwaitsTheReporter(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	info := func(n int, labels ...string) {
		gh.Add(tracker.Issue{Ref: ghRef(n), Labels: append(labels, "needs-info"), Author: "ann",
			Comments: []tracker.Comment{{Author: "bot", Text: disclaimer}}})
	}
	info(1)
	info(2)
	info(3, "ready-for-agent")
	info(5)
	gh.Add(tracker.Issue{Ref: ghRef(4), State: tracker.Closed})
	v := newVault(t)
	const asks = "phase: question\nsummary: 'question: waiting on the reporter for a repro'\n"
	v.add("r-1", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\n"+asks)
	v.add("r-2", "state: IN_PROGRESS\nkind: triage\nrepo: o/r\nref: o/r#2\ntitle: two\n")
	v.add("r-3", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#3\ntitle: three\n"+asks)
	v.add("r-4", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#4\ntitle: four\n"+asks)
	v.add("r-5", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#5\ntitle: five\nsummary: 'answer: ask them again'\n")
	applied, skipped, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	// The records left open only take their issues' labels.
	want := []string{"r-1 WAITING>WAITING", "r-2 IN_PROGRESS>IN_PROGRESS", "r-3 WAITING>DONE", "r-4 WAITING>DONE", "r-5 WAITING>WAITING"}
	if !slices.Equal(ids(applied), want) || len(skipped) != 0 {
		t.Errorf("applied %q, skipped %+v, want %q", ids(applied), skipped, want)
	}
}

// An epic parent with no state label ends its triage in any open state, one that runs, asks or
// holds an answer included: bosun would not go on with it.
func TestTriageEpicParentEndsAnyOpenRecord(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	for n := 1; n <= 4; n++ {
		gh.Add(tracker.Issue{Ref: ghRef(n), SubIssues: 2})
	}
	v := newVault(t)
	v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\n")
	v.add("r-2", "state: IN_PROGRESS\nkind: triage\nrepo: o/r\nref: o/r#2\ntitle: two\n")
	v.add("r-3", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#3\ntitle: three\nphase: question\nsummary: 'question: split it?'\n")
	v.add("r-4", "state: WAITING\nkind: triage\nrepo: o/r\nref: o/r#4\ntitle: four\nsummary: 'answer: yes'\n")
	applied, skipped, warns := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
	want := []string{"r-1 TODO>DONE", "r-2 IN_PROGRESS>DONE", "r-3 WAITING>DONE", "r-4 WAITING>DONE"}
	if !slices.Equal(ids(applied), want) || len(skipped) != 0 || len(warns) != 0 {
		t.Errorf("applied %q, skipped %+v, warnings %q, want %q", ids(applied), skipped, warns, want)
	}
	for _, id := range []string{"r-1", "r-2", "r-3", "r-4"} {
		if r := v.get(id); !r.LeftTriage || r.Summary != "left triage: an epic parent" {
			t.Errorf("%s is %+v", id, r)
		}
	}
}

// A TODO triage record of a tracked ref drops a send pane rex no longer lists, keeps a live pane
// with a skipped reason, and closes cleanly without a spurious skip when its issue leaves triage.
func TestTriageTodoDeadSendPane(t *testing.T) {
	t.Parallel()
	t.Run("pane gone: dropped, record stays TODO", func(t *testing.T) {
		t.Parallel()
		gh := trackertest.New(t)
		gh.Add(tracker.Issue{Ref: ghRef(1), Title: "one"})
		v := newVault(t)
		v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p1\n")
		applied, skipped, _ := triageRun(t, v, tracker.Router{GitHub: gh}, repos())
		want := []Applied{{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "TODO"}, Pane: "w1/p1"}}
		if !slices.EqualFunc(applied, want, func(a, b Applied) bool {
			return equalApplied(a, b) && a.Pane == b.Pane
		}) {
			t.Errorf("applied %+v, want %+v", applied, want)
		}
		if len(skipped) != 0 {
			t.Errorf("skipped %+v, want none", skipped)
		}
		if r := v.get("r-1"); r.State != note.Todo || r.Pane != "" {
			t.Errorf("r-1 %+v, want TODO with empty pane", r)
		}
	})
	t.Run("pane alive: kept with skipped reason", func(t *testing.T) {
		t.Parallel()
		gh := trackertest.New(t)
		gh.Add(tracker.Issue{Ref: ghRef(1), Title: "one"})
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Kind: "claude", Status: rex.Idle})
		})
		v := newVault(t)
		v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p1\n")
		before := v.all()
		router := tracker.Router{GitHub: gh}
		plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: repos()})
		applied, skipped, err := v.apply(plan)
		if err != nil {
			t.Fatal(err)
		}
		if len(applied) != 0 || v.all() != before {
			t.Errorf("applied %+v, record changed", applied)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "w1/p1") {
			t.Errorf("skipped %+v, want reason naming w1/p1", skipped)
		}
		if r := v.get("r-1"); r.State != note.Todo || r.Pane != "w1/p1" {
			t.Errorf("r-1 %+v, want TODO with pane w1/p1", r)
		}
	})
	t.Run("issue left triage with live pane: closes without spurious skip", func(t *testing.T) {
		t.Parallel()
		gh := trackertest.New(t)
		gh.Add(tracker.Issue{Ref: ghRef(1), Title: "one", Labels: []string{"ready-for-agent"}})
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Kind: "claude", Status: rex.Idle})
		})
		v := newVault(t)
		v.add("r-1", "state: TODO\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p1\n")
		router := tracker.Router{GitHub: gh}
		plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: repos()})
		applied, skipped, err := v.apply(plan)
		if err != nil {
			t.Fatal(err)
		}
		want := []Applied{
			{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "TODO"}}, // the pane of an agent not the triage's own
			{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "DONE", Summary: "left triage: labelled ready-for-agent"}},
		}
		if !slices.EqualFunc(applied, want, equalApplied) || len(skipped) != 0 || rx.Writes() != "" {
			t.Errorf("applied %+v, skipped %+v, want %+v", applied, skipped, want)
		}
	})
}

// A triage's own agent's tab is closed once the triage is over, never while its agent works, the
// tab holds another pane, or the record waits; another agent in the pane keeps its tab and the
// record only drops the pane.
func TestTriageClosesItsAgentsTab(t *testing.T) {
	t.Parallel()
	const own = "r-triage-claude-default"
	for name, c := range map[string]struct {
		state, labels, agent, status string
		shared                       bool
		closed, dropped, skipped     bool
	}{
		"done":            {state: "DONE", agent: own, status: rex.Idle, closed: true, dropped: true},
		"dropped":         {state: "DROPPED", agent: own, status: rex.Done, closed: true, dropped: true},
		"left triage":     {state: "TODO", labels: "ready-for-agent", agent: own, status: rex.Idle, closed: true, dropped: true},
		"working":         {state: "DONE", agent: own, status: rex.Working, skipped: true},
		"blocked":         {state: "DONE", agent: own, status: rex.Blocked, skipped: true},
		"split tab":       {state: "DONE", agent: own, status: rex.Idle, shared: true, skipped: true},
		"waiting":         {state: "WAITING", agent: own, status: rex.Idle},
		"a session agent": {state: "DONE", agent: "r-claude-default", status: rex.Idle, dropped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gh := trackertest.New(t)
			is := tracker.Issue{Ref: ghRef(1), Title: "one"}
			if c.labels != "" {
				is.Labels = []string{c.labels}
			}
			gh.Add(is)
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: c.agent, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: c.status})
				if c.shared {
					s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t1"})
				}
			})
			v := newVault(t)
			fm := "state: " + c.state + "\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p1\n"
			if c.state == "WAITING" {
				fm += "summary: 'question: which?'\n"
			}
			v.add("r-1", fm)
			router := tracker.Router{GitHub: gh}
			plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: repos(),
				Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
				Models:    []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}}})
			_, skipped, err := v.apply(plan)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(rx.Writes(), "close w1/t1"); got != c.closed {
				t.Errorf("closed %t, want %t:\n%s", got, c.closed, rx.Writes())
			}
			if got := v.get("r-1").Pane == ""; got != c.dropped {
				t.Errorf("pane dropped %t, want %t", got, c.dropped)
			}
			if got := len(skipped) > 0; got != c.skipped {
				t.Errorf("skipped %+v, want one %t", skipped, c.skipped)
			}
		})
	}
}

// A which-repo triage record has kind triage and no tracker ref: refresh closes its own agent's
// tab once it is DONE or DROPPED, and leaves an open one out of the tracker-ref triage reconcile.
func TestWhichRepoTriageRefresh(t *testing.T) {
	t.Parallel()
	const own = "r-triage-claude-default"
	for name, c := range map[string]struct {
		state, status            string
		closed, dropped, skipped bool
	}{
		"done closes idle tab":        {state: "DONE", status: rex.Idle, closed: true, dropped: true},
		"dropped closes done tab":     {state: "DROPPED", status: rex.Done, closed: true, dropped: true},
		"done keeps working tab":      {state: "DONE", status: rex.Working, skipped: true},
		"in progress stays untouched": {state: "IN_PROGRESS", status: rex.Working},
		"waiting stays untouched":     {state: "WAITING", status: rex.Idle},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gh := trackertest.New(t)
			lin := trackertest.New(t)
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: own, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: c.status})
			})
			v := newVault(t)
			fm := "state: " + c.state + "\nkind: triage\nrepo: o/r\ntitle: 'Triage ENG-1: which repo?'\npane: w1/p1\n"
			if c.state == "WAITING" {
				fm += "summary: 'question: which repo?'\n"
			}
			v.add("which-repo-eng-1", fm)
			router := tracker.Router{GitHub: gh, Linear: lin}
			plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: repos(),
				Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
				Models:    []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}}})
			_, skipped, err := v.apply(plan)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(rx.Writes(), "close w1/t1"); got != c.closed {
				t.Errorf("closed %t, want %t:\n%s", got, c.closed, rx.Writes())
			}
			r := v.get("which-repo-eng-1")
			if got := r.Pane == ""; got != c.dropped {
				t.Errorf("pane dropped %t, want %t (pane=%q)", got, c.dropped, r.Pane)
			}
			if r.State.String() != c.state {
				t.Errorf("state = %s, want %s", r.State, c.state)
			}
			if got := len(skipped) > 0; got != c.skipped {
				t.Errorf("skipped %+v, want one %t", skipped, c.skipped)
			}
		})
	}
}

// A triage agent's pane the record no longer uses has its tab closed under the same guards,
// whatever the record's kind and state; the record's current pane and its tab stay.
func TestTriageClosesReplacedAgentsTabs(t *testing.T) {
	t.Parallel()
	const own = "r-triage-claude-default"
	for name, c := range map[string]struct {
		kind, state, agent, status string
		closed, dropped            bool
	}{
		"reopened":        {kind: "triage", state: "TODO", agent: own, status: rex.Idle, closed: true, dropped: true},
		"dispatched anew": {kind: "triage", state: "IN_PROGRESS", agent: own, status: rex.Done, closed: true, dropped: true},
		"turned issue":    {kind: "issue", state: "IN_PROGRESS", agent: own, status: rex.Idle, closed: true, dropped: true},
		"working":         {kind: "triage", state: "IN_PROGRESS", agent: own, status: rex.Working},
		"blocked":         {kind: "issue", state: "TODO", agent: own, status: rex.Blocked},
		"renamed":         {kind: "issue", state: "DONE", agent: "kept", status: rex.Idle, dropped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: ghRef(1), Title: "one"})
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: c.agent, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: c.status})
				s.Agent(rex.Agent{Kind: "claude", Name: own + "-2", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Status: rex.Idle})
			})
			v := newVault(t)
			// w1/p9 is gone from rex.
			v.add("r-1", "state: "+c.state+"\nkind: "+c.kind+"\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p2\nold_panes: [w1/p1, w1/p9, w1/p2]\n")
			router := tracker.Router{GitHub: gh}
			plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: repos(),
				Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
				Models:    []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}}})
			if _, _, err := v.apply(plan); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(rx.Writes(), "close w1/t1"); got != c.closed {
				t.Errorf("closed %t, want %t:\n%s", got, c.closed, rx.Writes())
			}
			if strings.Contains(rx.Writes(), "close w1/t2") {
				t.Errorf("the current pane's tab was closed:\n%s", rx.Writes())
			}
			want := []string{"w1/p2"}
			if !c.dropped {
				want = []string{"w1/p1", "w1/p2"}
			}
			if r := v.get("r-1"); r.Pane != "w1/p2" || !slices.Equal(r.OldPanes, want) {
				t.Errorf("pane %q, old panes %q, want %q", r.Pane, r.OldPanes, want)
			}
		})
	}
}
