package refresh

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// testInsert writes u at the end of bucket, which the project already has: the real inserter is
// the tools package's, tested there.
func testInsert(n *note.Note, src []byte, repo, bucket string, u note.ItemUnit) ([]byte, error) {
	for _, p := range n.Projects {
		if p.Repo != repo || p.Remains == nil {
			continue
		}
		for _, b := range p.Remains.Buckets {
			if b.Name == bucket {
				line, err := note.Renderer{}.Item(u)
				if len(b.Dashes) == 1 && len(b.Items) == 0 { // the bucket's `- —`
					return note.Replace(src, b.Dashes[0], line), err
				}
				return note.Insert(src, b.End, line), err
			}
		}
	}
	return nil, errors.New("no such bucket")
}

const triageHead = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n"

// triaged is a note whose project o/r holds the Triage bucket with items, then a bucket of other items.
func triageNote(triage, others string) string {
	return triageHead + "#### ⬜ Triage\n\n" + triage + "\n#### 🔄 Agent queue\n\n" + others
}

func ghRef(n int) tracker.Ref { return tracker.Ref{Repo: "o/r", N: n} }

// triageRun gathers and applies one refresh of src over the fake trackers router, and returns the
// new note, what was applied and skipped, and the warnings.
func triageRun(t *testing.T, src string, router tracker.Router, projects config.Projects) (out string, applied []Applied, skipped []Skipped, warns []string) {
	t.Helper()
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	rec := Reconciler{Tracker: router, Sources: router, Insert: testInsert, Rex: rextest.New(t).Client(), Projects: projects}
	plan := rec.Gather(t.Context(), n)
	b, applied, skipped, err := plan.Apply([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := note.Parse(b); err != nil {
		t.Fatalf("the refreshed note does not parse: %v\n%s", err, b)
	}
	return string(b), applied, skipped, plan.Warnings()
}

func ids(applied []Applied) []string {
	var out []string
	for _, a := range applied {
		out = append(out, a.Item+" "+a.From+">"+a.To)
	}
	return out
}

const disclaimer = tracker.TriageDisclaimer + "\n\nmore please"

// Each candidate rule adds one TODO item with the issue's ref and title, its id derived from the
// ref; an issue that is no candidate adds none.
func TestTriageCandidatesBecomeItems(t *testing.T) {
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
	src := triageNote("- —\n", "- —\n")
	out, applied, _, warns := triageRun(t, src, tracker.Router{GitHub: gh}, config.Projects{})
	if want := []string{"triage-r-1 >TODO", "triage-r-2 >TODO", "triage-r-3 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 0 {
		t.Errorf("warnings %q", warns)
	}
	for _, line := range []string{
		"- ⬜ [r#1](https://github.com/o/r/issues/1): no label ^triage-r-1",
		"- ⬜ [r#2](https://github.com/o/r/issues/2): needs triage - now ^triage-r-2",
		"- ⬜ [r#3](https://github.com/o/r/issues/3): replied ^triage-r-3",
	} {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("note lacks %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "^triage-r-4") || strings.Contains(out, "^triage-r-5") || strings.Contains(out, "^r-7") {
		t.Errorf("a non-candidate was written:\n%s", out)
	}
	if got := gh.Triages(); !slices.Equal(got, []string{"o/r"}) {
		t.Errorf("triage calls %q", got)
	}
}

// An unchanged candidate rewrites nothing, and a second refresh changes no byte.
func TestTriageIsIdempotent(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "no label"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "gone soon", Labels: []string{"needs-triage"}})
	src := triageNote("- —\n", "- —\n")
	out, applied, _, _ := triageRun(t, src, tracker.Router{GitHub: gh}, config.Projects{})
	if len(applied) != 2 {
		t.Fatalf("applied %+v", applied)
	}
	again, applied, _, _ := triageRun(t, out, tracker.Router{GitHub: gh}, config.Projects{})
	if again != out || len(applied) != 0 {
		t.Errorf("a second refresh applied %+v:\n%s", applied, again)
	}
	// The issue leaves triage: its item is DONE, and a third refresh leaves that alone too.
	_ = gh.SetLabel(t.Context(), ghRef(2), "ready-for-agent", true)
	_ = gh.SetLabel(t.Context(), ghRef(2), "needs-triage", false)
	closed, applied, _, _ := triageRun(t, out, tracker.Router{GitHub: gh}, config.Projects{})
	if want := []string{"triage-r-2 TODO>DONE"}; !slices.Equal(ids(applied), want) {
		t.Fatalf("applied %q", ids(applied))
	}
	if !strings.Contains(closed, "- ✅ [r#2](https://github.com/o/r/issues/2): gone soon — left triage: labelled ready-for-agent ^triage-r-2\n") {
		t.Errorf("note:\n%s", closed)
	}
	last, applied, _, _ := triageRun(t, closed, tracker.Router{GitHub: gh}, config.Projects{})
	if last != closed || len(applied) != 0 {
		t.Errorf("a refresh after the move applied %+v", applied)
	}
}

// An item leaves triage, DONE with a summary naming why, when its issue closes, is labelled past
// triage, or waits on its reporter; it is touched only when refresh wrote it.
func TestTriageClosesItemsThatLeave(t *testing.T) {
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
	link := func(n int) string {
		return "[r#" + string(rune('0'+n)) + "](https://github.com/o/r/issues/" + string(rune('0'+n)) + ")"
	}
	triage := "- ⬜ " + link(1) + " one ^triage-r-1\n" +
		"- 🔄 " + link(2) + " two ^triage-r-2\n" +
		"- ⏳ " + link(3) + " three — waiting on someone ^triage-r-3\n" +
		"- ⬜ " + link(4) + " four, still to triage ^triage-r-4\n" +
		"- ⬜ a note of the user's own ^mine\n" +
		"- ⬜ [o#7](https://github.com/o/other/issues/7) another repo's ^triage-other-7\n" +
		"- ✅ " + link(5) + " five — done by the user ^triage-r-5\n"
	others := "- ⬜ " + link(6) + " six, in the agent queue ^r-6\n"
	out, applied, _, _ := triageRun(t, triageNote(triage, others), tracker.Router{GitHub: gh}, config.Projects{})
	want := []Applied{
		{Item: "triage-r-1", Ref: "o/r#1", From: "TODO", To: "DONE", Summary: "left triage: closed as not planned"},
		{Item: "triage-r-2", Ref: "o/r#2", From: "IN_PROGRESS", To: "DONE", Summary: "left triage: labelled wontfix"},
		{Item: "triage-r-3", Ref: "o/r#3", From: "WAITING", To: "DONE", Summary: "left triage: waiting on the reporter (needs-info)"},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v\nwant %+v", applied, want)
	}
	for _, kept := range []string{"^triage-r-4", "^mine", "^triage-other-7", "^triage-r-5", "^r-6"} {
		if !strings.Contains(out, kept) || strings.Contains(lineOf(out, kept), " — left triage") {
			t.Errorf("%s was touched:\n%s", kept, out)
		}
	}
	if !strings.Contains(lineOf(out, "^triage-r-5"), "done by the user") || !strings.Contains(lineOf(out, "^r-6"), "⬜") {
		t.Errorf("out of triage:\n%s", out)
	}
	// ^triage-r-4 is open and unlabelled, so it still awaits triage and is listed: left alone, with no write.
	if strings.Contains(lineOf(out, "^triage-r-4"), "✅") {
		t.Errorf("^triage-r-4 closed:\n%s", out)
	}
}

func lineOf(note, id string) string {
	for _, l := range strings.Split(note, "\n") {
		if strings.HasSuffix(l, id) {
			return l
		}
	}
	return ""
}

// A refresh never reopens what the user finished, but reopens an item it closed itself when its
// issue needs triage again (a reporter's reply), and retitles a renamed issue.
func TestTriageReopensItsOwnItems(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "needs triage again"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "user done"})
	gh.Add(tracker.Issue{Ref: ghRef(3), Title: "renamed"})
	gh.Add(tracker.Issue{Ref: ghRef(4), Title: "dropped by the user"})
	triage := "- ✅ [r#1](https://github.com/o/r/issues/1) old — left triage: labelled wontfix ^triage-r-1\n" +
		"- ✅ [r#2](https://github.com/o/r/issues/2) user done — handled by hand ^triage-r-2\n" +
		"- ⬜ [r#3](https://github.com/o/r/issues/3) old name ^triage-r-3\n" +
		"- ❌ [r#4](https://github.com/o/r/issues/4) dropped by the user — not now ^triage-r-4\n"
	out, applied, _, _ := triageRun(t, triageNote(triage, "- —\n"), tracker.Router{GitHub: gh}, config.Projects{})
	want := []Applied{
		{Item: "triage-r-1", Ref: "o/r#1", From: "DONE", To: "TODO", Summary: "needs triage again: needs triage again"},
		{Item: "triage-r-3", Ref: "o/r#3", From: "TODO", To: "TODO", Summary: "retitled: renamed"},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v\nwant %+v", applied, want)
	}
	for id, line := range map[string]string{
		"^triage-r-1": "- ⬜ [r#1](https://github.com/o/r/issues/1): needs triage again ^triage-r-1",
		"^triage-r-2": "- ✅ [r#2](https://github.com/o/r/issues/2) user done — handled by hand ^triage-r-2",
		"^triage-r-3": "- ⬜ [r#3](https://github.com/o/r/issues/3): renamed ^triage-r-3",
		"^triage-r-4": "- ❌ [r#4](https://github.com/o/r/issues/4) dropped by the user — not now ^triage-r-4",
	} {
		if got := lineOf(out, id); got != line {
			t.Errorf("%s is %q, want %q", id, got, line)
		}
	}
}

// A ref a project's other items already track is not added a second time, and an id another
// item holds is reported, not overwritten.
func TestTriageSkipsTrackedAndTakenIds(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "in the queue already"})
	gh.Add(tracker.Issue{Ref: ghRef(2), Title: "taken id"})
	others := "- 🔄 [r#1](https://github.com/o/r/issues/1) in the queue already ^queued\n" +
		"- ⬜ an unrelated item ^triage-r-2\n"
	out, applied, skipped, _ := triageRun(t, triageNote("- —\n", others), tracker.Router{GitHub: gh}, config.Projects{})
	if len(applied) != 0 || out != triageNote("- —\n", others) {
		t.Errorf("applied %+v:\n%s", applied, out)
	}
	if i := slices.IndexFunc(skipped, func(s Skipped) bool { return s.Item == "triage-r-2" }); i < 0 || !strings.Contains(skipped[i].Reason, "already names another item") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A project with a Linear team lists the team, not the repo; a project with a private tracker
// lists it too, by labels alone; each item's id comes from its ref.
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
	out, applied, _, warns := triageRun(t, triageNote("- —\n", "- —\n"), tracker.Router{GitHub: gh, Linear: lin, Beadwork: bw}, projects)
	if want := []string{"triage-eng-1 >TODO", "triage-eng-2 >TODO", "triage-bw-a1b2 >TODO", "triage-bw-c3d4 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 0 || len(gh.Triages()) != 0 {
		t.Errorf("warnings %q, gh asked %q", warns, gh.Triages())
	}
	if !slices.Equal(lin.Triages(), []string{"acme/ENG"}) || !slices.Equal(bw.Triages(), []string{"o/r"}) {
		t.Errorf("linear asked %q, bw asked %q", lin.Triages(), bw.Triages())
	}
	if !strings.Contains(out, "- ⬜ [ENG-1](https://linear.app/acme/issue/ENG-1): in the triage state ^triage-eng-1\n") ||
		!strings.Contains(out, "- ⬜ [bw-c3d4](beadwork:o/r/bw-c3d4): private triage ^triage-bw-c3d4\n") {
		t.Errorf("note:\n%s", out)
	}
}

// A tracker that fails is a warning naming the project; the others' candidates are written, and
// the failed tracker's items are not closed.
func TestTriageFailureWarns(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(1), Title: "closed, but its tracker cannot be listed", State: tracker.Closed})
	gh.FailTriage("o/r", errors.New("gh: rate limited"))
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, Title: "private bare"})
	web := trackertest.New(t)
	web.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/web", N: 3}, Title: "web issue"})
	src := triageNote("- ⬜ [r#1](https://github.com/o/r/issues/1) closed ^triage-r-1\n", "- —\n") +
		"\n## 🔄 o/web\n\n### 🔄 What remains\n\n#### ⬜ Triage\n\n- —\n"
	projects := config.Projects{Repos: map[string]config.Project{"o/r": {Private: &private.Config{Remote: "private"}}}}
	router := tracker.Router{GitHub: perProject{gh, web}, Beadwork: bw}
	out, applied, _, warns := triageRun(t, src, router, projects)
	if want := []string{"triage-bw-a1b2 >TODO", "triage-web-3 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if len(warns) != 1 || warns[0] != "o/r: triage candidates from gh: gh: rate limited" {
		t.Errorf("warnings %q", warns)
	}
	if !strings.Contains(out, "- ⬜ [r#1](https://github.com/o/r/issues/1) closed ^triage-r-1\n") {
		t.Errorf("an item of the failed tracker moved:\n%s", out)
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
	_, applied, _, warns := triageRun(t, triageNote("- —\n", "- —\n"), tracker.Router{Beadwork: trackertest.New(t)}, config.Projects{})
	if len(applied) != 0 || len(warns) != 1 || warns[0] != "o/r: triage candidates from gh: gh: not available" {
		t.Errorf("applied %+v, warnings %q", applied, warns)
	}
	n, _ := note.Parse([]byte(triageNote("- —\n", "- —\n")))
	plan := Reconciler{Rex: rextest.New(t).Client()}.Gather(t.Context(), n)
	if len(plan.triage) != 0 || len(plan.Warnings()) != 0 {
		t.Errorf("a Reconciler with no Sources triaged: %+v", plan)
	}
}

// A Triage item and the Agent queue item for the same ref coexist, as their ids differ
// (triage-r-6 and r-6): what bosun does to the plain id leaves the triage item as it was, and a
// refresh still owns the triage item, by its ref.
func TestTriageItemCoexistsWithAgentQueueItem(t *testing.T) {
	t.Parallel()
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: ghRef(6), Title: "six"})
	triage := "- ⬜ [r#6](https://github.com/o/r/issues/6): six ^" + TriageItemPrefix + "r-6\n"
	queue := "- ⬜ [r#6](https://github.com/o/r/issues/6): six ^r-6\n"
	src := triageNote(triage, queue)
	// A refresh with the issue still listed adds nothing, so neither id is taken from the other.
	out, applied, _, _ := triageRun(t, src, tracker.Router{GitHub: gh}, config.Projects{})
	if out != src || len(applied) != 0 {
		t.Errorf("applied %+v:\n%s", applied, out)
	}
	// bosun's dispatch moves the plain id; the triage item's line is untouched.
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	moved, err := note.TransitionItem(n, []byte(src), "r-6", note.InProgress, "dispatched")
	if err != nil {
		t.Fatal(err)
	}
	if got := lineOf(string(moved), "^triage-r-6"); got != strings.TrimSuffix(triage, "\n") {
		t.Errorf("the triage item changed: %q", got)
	}
	if !strings.Contains(lineOf(string(moved), "^r-6"), "🔄") {
		t.Errorf("the queue item did not move:\n%s", moved)
	}
	// The issue leaves triage: refresh closes the triage item only.
	_ = gh.SetLabel(t.Context(), ghRef(6), "ready-for-agent", true)
	closed, applied, _, _ := triageRun(t, string(moved), tracker.Router{GitHub: gh}, config.Projects{})
	if want := []string{"triage-r-6 TODO>DONE"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	if !strings.Contains(lineOf(closed, "^r-6"), "🔄") || strings.Contains(lineOf(closed, "^r-6"), "left triage") {
		t.Errorf("the queue item was touched:\n%s", closed)
	}
}
