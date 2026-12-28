package dispatch

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

func red(name string) automerge.Check { return automerge.Check{Name: name, Why: "failure"} }
func green(name string) automerge.Check {
	return automerge.Check{Name: name, Green: true, Why: "success"}
}
func comment(url string) automerge.Comment {
	return automerge.Comment{Kind: automerge.CommentInline, URL: url, By: "rev"}
}

func TestNewEvidence(t *testing.T) {
	t.Parallel()
	const sha = "abc123"
	lines := func(id string, keys ...string) map[string]bool {
		h := map[string]bool{}
		for _, k := range keys {
			h[recordLine(id, k)] = true
		}
		return h
	}
	tests := []struct {
		name     string
		checks   []automerge.Check
		comments []automerge.Comment
		handled  map[string]bool
		wantChk  []string
		wantCom  []string
	}{
		{"all green and no comments", []automerge.Check{green("lint")}, nil, nil, nil, nil},
		{"pending and cancelled are not red", []automerge.Check{{Name: "a", Why: "pending"}, {Name: "b", Why: "cancelled"}, {Name: "c", Why: "in_progress"}}, nil, nil, nil, nil},
		{"a red check", []automerge.Check{red("lint"), green("test")}, nil, nil, []string{"lint"}, nil},
		{"a red run and a red status of one name are one", []automerge.Check{red("ci"), red("ci")}, nil, nil, []string{"ci"}, nil},
		{"the same red check on the same head is handled", []automerge.Check{red("lint")}, nil, lines("web-1", checkKey("lint", sha)), nil, nil},
		{"the same check red on a new head is new", []automerge.Check{red("lint")}, nil, lines("web-1", checkKey("lint", "old")), []string{"lint"}, nil},
		{"another red check on a handled head is new", []automerge.Check{red("lint"), red("test")}, nil, lines("web-1", checkKey("lint", sha)), []string{"test"}, nil},
		{"another item's record does not count", []automerge.Check{red("lint")}, nil, lines("web-2", checkKey("lint", sha)), []string{"lint"}, nil},
		{"a comment", nil, []automerge.Comment{comment("u1")}, nil, nil, []string{"u1"}},
		{"a handled comment", nil, []automerge.Comment{comment("u1")}, lines("web-1", commentKey("u1")), nil, nil},
		{"one comment handled and one new", nil, []automerge.Comment{comment("u1"), comment("u2")}, lines("web-1", commentKey("u1")), nil, []string{"u2"}},
		{"both", []automerge.Check{red("lint")}, []automerge.Comment{comment("u1")}, nil, []string{"lint"}, []string{"u1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEvidence("web-1", sha, tt.checks, tt.comments, "", tt.handled)
			var com []string
			for _, c := range e.comments {
				com = append(com, c.URL)
			}
			if !slices.Equal(e.checks, tt.wantChk) || !slices.Equal(com, tt.wantCom) {
				t.Errorf("checks %v comments %v, want %v and %v", e.checks, com, tt.wantChk, tt.wantCom)
			}
			if e.none() != (tt.wantChk == nil && tt.wantCom == nil) {
				t.Errorf("none() = %v", e.none())
			}
		})
	}
}

// TestRecordRoundTrip reads back what the pass records: the lines of evidence, from a Part of
// the right kind and title in the right project, and no other.
func TestRecordRoundTrip(t *testing.T) {
	t.Parallel()
	e := newEvidence("web-1", "s1", []automerge.Check{red("build / test (ubuntu)")}, []automerge.Comment{comment("https://x/1#r1")}, "", nil)
	body := partHeader + "\n\n" + strings.Join(e.lines("web-1"), "\n")
	parts := []worklog.Part{
		{Repo: "o/a", N: 1, Kind: PartKind, Title: PartTitle, Body: body},
		{Repo: "o/b", N: 1, Kind: PartKind, Title: PartTitle, Body: body},
		{Repo: "o/c", N: 1, Kind: "Land", Title: PartTitle, Body: body},
	}
	h := handledLines(parts, "o/a", PartTitle)
	if len(h) != 2 || !h["- web-1 check `build / test (ubuntu)` @ s1"] || !h["- web-1 comment https://x/1#r1"] {
		t.Errorf("handled = %v", h)
	}
	if len(handledLines(parts, "o/c", PartTitle)) != 0 || len(handledLines(parts, "o/z", PartTitle)) != 0 {
		t.Error("a Part of another kind or project was read")
	}
	if again := newEvidence("web-1", "s1", []automerge.Check{red("build / test (ubuntu)")}, []automerge.Comment{comment("https://x/1#r1")}, "", h); !again.none() {
		t.Errorf("the recorded evidence is new again: %+v", again)
	}
}

func TestInstruction(t *testing.T) {
	t.Parallel()
	e := evidence{sha: "abc", checks: []string{"lint", "test"}, comments: []automerge.Comment{comment("https://x/1#r1")}}
	got := e.instruction("https://github.com/o/r/pull/5")
	for _, want := range []string{"https://github.com/o/r/pull/5", "`lint`, `test`", "abc", "https://x/1#r1", "IN_REVIEW"} {
		if !strings.Contains(got, want) {
			t.Errorf("instruction lacks %q:\n%s", want, got)
		}
	}
	if only := (evidence{sha: "abc", checks: []string{"lint"}}).instruction("u"); strings.Contains(only, "review comments") {
		t.Errorf("instruction names comments there are none of:\n%s", only)
	}
}

// reviews is a fake GitHub: open PRs by repo, and the checks and comments by head and PR.
type reviews struct {
	prs      map[string][]automerge.Open
	checks   map[string][]automerge.Check // by head sha
	comments map[int][]automerge.Comment  // by PR number
	merge    map[int]*bool                // by PR number; absent is mergeable
	err      error
	calls    []string
}

func (f *reviews) OpenPRs(_ context.Context, repo string) ([]automerge.Open, error) {
	f.calls = append(f.calls, "prs "+repo)
	return f.prs[repo], f.err
}

func (f *reviews) Checks(_ context.Context, _, sha string) ([]automerge.Check, error) {
	f.calls = append(f.calls, "checks "+sha)
	return f.checks[sha], f.err
}

func (f *reviews) Comments(_ context.Context, _ string, n int) ([]automerge.Comment, error) {
	f.calls = append(f.calls, "comments")
	return f.comments[n], f.err
}

func (f *reviews) Mergeable(_ context.Context, _ string, n int) (*bool, error) {
	f.calls = append(f.calls, "mergeable "+itoa(n))
	if m, ok := f.merge[n]; ok {
		return m, f.err
	}
	return &yes, f.err
}

var yes, no = true, false

type agents struct {
	status map[string]string
	err    error
	calls  int
}

func (a *agents) Statuses(context.Context) (map[string]string, error) {
	a.calls++
	return a.status, a.err
}

// inReview is an IN_REVIEW item with a fresh dispatch in repo, on branch issue-N.
func inReview(repo, id string, n int) worklog.Item {
	return worklog.Item{Repo: repo, ID: id, State: "IN_REVIEW", Dispatch: &vocab.Marker{Ws: "/w/" + repo + "/issue-" + itoa(n), Pane: "s/" + id},
		Ref: repo + "#" + itoa(n), Kind: vocab.KindIssue}
}

func itoa(n int) string { return strconv.Itoa(n) }

func pr(n int, sha string) automerge.Open {
	return automerge.Open{Number: n, URL: "https://github.com/o/r/pull/" + itoa(n), Head: "issue-" + itoa(n), HeadSHA: sha}
}

func unblockPass(t *testing.T, n *notes, rv *reviews, ag Agents, gh *trackertest.Fake, globalMax int) (string, error) {
	t.Helper()
	var out strings.Builder
	p := Pass{Notes: n, Reviews: rv, Agents: ag, Out: &out}
	if gh != nil {
		p.GitHub = gh
	}
	err := p.Run(t.Context(), ghCfg(globalMax, "o/r"))
	return out.String(), err
}

func TestUnblockRedCheck(t *testing.T) {
	t.Parallel()
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks: map[string][]automerge.Check{"sha1": {red("lint"), green("test")}}}
	out, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	wantLog := []string{"dispatch r-5 fresh instruction", "part o/r n=1 Agent batch: Unblocked"}
	if !slices.Equal(n.log, wantLog) {
		t.Fatalf("log %q, want %q", n.log, wantLog)
	}
	if !strings.Contains(n.instructions[0], "`lint`") || strings.Contains(n.instructions[0], "`test`") {
		t.Errorf("instruction %q", n.instructions[0])
	}
	if body := n.parts[0].Body; !strings.Contains(body, "- r-5 check `lint` @ sha1") || n.parts[0].Icon != PartIcon {
		t.Errorf("part %+v", n.parts[0])
	}
	if !strings.Contains(out, "unblocked ^r-5") || !strings.Contains(out, "failing lint") {
		t.Errorf("out %q", out)
	}
}

// The status of a pane here says nothing of the item whose pane, of the same id, is on another machine.
func TestUnblockPaneOnAnotherMachine(t *testing.T) {
	t.Parallel()
	it := inReview("o/r", "r-5", 5)
	it.Dispatch.Machine, it.Dispatch.PaneMachine = "shirka", "shirka"
	n := &notes{day: worklog.Day{Items: []worklog.Item{it}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	ag := &agents{status: map[string]string{"s/r-5": "working"}}
	if _, err := unblockPass(t, n, rv, ag, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	if len(n.log) == 0 || n.log[0] != "dispatch r-5 fresh instruction" || ag.calls != 0 {
		t.Errorf("log %q, %d calls of rex", n.log, ag.calls)
	}
}

// A worker the worklog finds still at work, on a machine bosun does not ask, is no failure: nothing is said
// or recorded, and the slot goes to the next item.
func TestUnblockWorkerRunningElsewhere(t *testing.T) {
	t.Parallel()
	busy, free := inReview("o/r", "r-5", 5), inReview("o/r", "r-6", 6)
	busy.Dispatch.Machine, busy.Dispatch.PaneMachine = "shirka", "shirka"
	n := &notes{day: worklog.Day{Items: []worklog.Item{busy, free}}, failDisp: map[string]error{"r-5": worklog.ErrRunning}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1"), pr(6, "sha2")}},
		checks: map[string][]automerge.Check{"sha1": {red("lint")}, "sha2": {red("lint")}}}
	out, err := unblockPass(t, n, rv, nil, trackertest.New(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(n.log, "dispatch r-6 fresh instruction") || strings.Contains(out, "r-5") || len(n.parts) != 1 {
		t.Errorf("log %q, said %q, parts %v", n.log, out, n.parts)
	}
}

// TestUnblockOncePerEvidence runs two passes over the same evidence: the second reads the first's
// record from the note and does nothing; a push then makes the same red check new.
func TestUnblockOncePerEvidence(t *testing.T) {
	t.Parallel()
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks:   map[string][]automerge.Check{"sha1": {red("lint")}, "sha2": {red("lint")}},
		comments: map[int][]automerge.Comment{5: {comment("c1")}}}
	day := worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}
	var n *notes
	pass := func() {
		t.Helper()
		n = &notes{day: day}
		if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if len(n.instructions) != 1 {
		t.Fatalf("first pass: %q", n.log)
	}
	day.Parts = n.parts // the note now holds the Part the worklog wrote

	pass()
	if len(n.log) != 0 {
		t.Fatalf("second pass over the same evidence did something: %q", n.log)
	}

	rv.prs["o/r"] = []automerge.Open{pr(5, "sha2")} // the worker pushed, and the check is red again
	pass()
	if len(n.instructions) != 1 || strings.Contains(n.instructions[0], "c1") || !strings.Contains(n.instructions[0], "`lint`") {
		t.Fatalf("a new head: %q", n.log)
	}
	if want := "- r-5 check `lint` @ sha1"; !strings.Contains(n.parts[0].Body, want) || !strings.Contains(n.parts[0].Body, "- r-5 check `lint` @ sha2") {
		t.Errorf("the Part is rewritten whole, keeping the earlier lines:\n%s", n.parts[0].Body)
	}
	day.Parts = n.parts

	rv.comments[5] = append(rv.comments[5], comment("c2"))
	rv.checks["sha2"] = nil // green again
	pass()
	if len(n.instructions) != 1 || !strings.Contains(n.instructions[0], "c2") || strings.Contains(n.instructions[0], "c1") {
		t.Fatalf("a new comment: %q", n.log)
	}
	if n.parts[0].N != 1 {
		t.Errorf("the record moved to Part %d", n.parts[0].N)
	}
}

func TestUnblockLeavesAlone(t *testing.T) {
	t.Parallel()
	redPR := map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}
	redChecks := map[string][]automerge.Check{"sha1": {red("lint")}}
	noMarker := inReview("o/r", "r-5", 5)
	noMarker.Dispatch = &vocab.Marker{Ws: ""}
	otherState := inReview("o/r", "r-5", 5)
	otherState.State = "IN_PROGRESS"
	tests := []struct {
		name  string
		item  worklog.Item
		prs   map[string][]automerge.Open
		agent map[string]string
		gh    bool // GitHub is read at all
	}{
		{"a working worker", inReview("o/r", "r-5", 5), redPR, map[string]string{"s/r-5": "working"}, false},
		{"a blocked worker", inReview("o/r", "r-5", 5), redPR, map[string]string{"s/r-5": "blocked"}, false},
		{"an item with no fresh dispatch", noMarker, redPR, nil, false},
		{"an item not in review", otherState, redPR, nil, false},
		{"no open PR on the checkout's branch", inReview("o/r", "r-5", 5), map[string][]automerge.Open{"o/r": {pr(6, "sha1")}}, nil, true},
		{"a fork's PR of that branch", inReview("o/r", "r-5", 5), map[string][]automerge.Open{"o/r": {{Number: 5, Head: "issue-5", HeadSHA: "sha1", Fork: true}}}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			n := &notes{day: worklog.Day{Items: []worklog.Item{tt.item}}}
			rv := &reviews{prs: tt.prs, checks: redChecks}
			if _, err := unblockPass(t, n, rv, &agents{status: tt.agent}, trackertest.New(t), 4); err != nil {
				t.Fatal(err)
			}
			if len(n.log) != 0 {
				t.Errorf("did %q", n.log)
			}
			if !tt.gh && len(rv.calls) != 0 {
				t.Errorf("read GitHub: %q", rv.calls)
			}
		})
	}
}

func TestUnblockIdleWorkerIsRedispatched(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"idle", "done", ""} {
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
		if _, err := unblockPass(t, n, rv, &agents{status: map[string]string{"s/r-5": status}}, trackertest.New(t), 4); err != nil {
			t.Fatal(err)
		}
		if len(n.instructions) != 1 {
			t.Errorf("status %q: %q", status, n.log)
		}
	}
}

func TestUnblockErrors(t *testing.T) {
	t.Parallel()
	setup := func() (*notes, *reviews) {
		return &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}},
			&reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	}
	t.Run("a refused dispatch writes no record and says so", func(t *testing.T) {
		t.Parallel()
		n, rv := setup()
		n.failDisp = map[string]error{"r-5": errors.New("rex is down")}
		_, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
		if err == nil || !strings.Contains(err.Error(), "^r-5 stays IN_REVIEW") || len(n.parts) != 0 {
			t.Errorf("err %v, parts %v", err, n.parts)
		}
	})
	t.Run("a failed record is reported", func(t *testing.T) {
		t.Parallel()
		n, rv := setup()
		n.failPart = errors.New("locked")
		_, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
		if err == nil || !strings.Contains(err.Error(), "no record") {
			t.Errorf("err %v", err)
		}
	})
	t.Run("gh failing is reported and nothing is dispatched", func(t *testing.T) {
		t.Parallel()
		n, rv := setup()
		rv.err = errors.New("rate limited")
		_, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
		if err == nil || !strings.Contains(err.Error(), "rate limited") || len(n.log) != 0 {
			t.Errorf("err %v, log %q", err, n.log)
		}
	})
	t.Run("rex failing skips the project", func(t *testing.T) {
		t.Parallel()
		n, rv := setup()
		_, err := unblockPass(t, n, rv, &agents{err: errors.New("no rex")}, trackertest.New(t), 4)
		if err == nil || !strings.Contains(err.Error(), "no rex") || len(n.log) != 0 {
			t.Errorf("err %v, log %q", err, n.log)
		}
	})
	t.Run("no gh to read leaves the item", func(t *testing.T) {
		t.Parallel()
		n, _ := setup()
		var out strings.Builder
		if err := (Pass{Notes: n, Out: &out, GitHub: trackertest.New(t)}).Run(t.Context(), ghCfg(4, "o/r")); err != nil || len(n.log) != 0 {
			t.Errorf("err %v, log %q", err, n.log)
		}
	})
}

// TestUnblockBeforePicksAndCaps: the unblock goes first, in the same pass, and the picks take the
// slots it leaves; an item over a cap is not unblocked.
func TestUnblockBeforePicksAndCaps(t *testing.T) {
	t.Parallel()
	rv := func() *reviews {
		return &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	}
	t.Run("before the picks", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		if _, err := unblockPass(t, n, rv(), nil, f, 2); err != nil {
			t.Fatal(err)
		}
		want := []string{"dispatch r-5 fresh instruction", "part o/r n=1 Agent batch: Unblocked",
			`item r-1 repo=o/r kind="issue" ref=o/r#1 tier=design title="issue 1"`, "dispatch r-1 fresh"}
		if !slices.Equal(n.log, want) {
			t.Errorf("log\n got %q\nwant %q", n.log, want)
		}
	})
	t.Run("the item holds its slot: no pick past the cap", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("o/r", 1))
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		if _, err := unblockPass(t, n, rv(), nil, f, 1); err != nil {
			t.Fatal(err)
		}
		if len(n.instructions) != 1 || slices.ContainsFunc(n.log, func(l string) bool { return strings.HasPrefix(l, "item ") }) {
			t.Errorf("log %q", n.log)
		}
	})
	running := func(repo, id string, n int) worklog.Item {
		it := inReview(repo, id, n)
		it.State = "IN_PROGRESS"
		return it
	}
	t.Run("each unblock takes a slot of the global cap", func(t *testing.T) {
		t.Parallel()
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5), inReview("o/r", "r-6", 6)}}}
		rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1"), pr(6, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
		if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 1); err != nil {
			t.Fatal(err)
		}
		if got := n.instructions; len(got) != 1 {
			t.Errorf("instructions %q, want one: the second waits for a slot", got)
		}
	})
	t.Run("over the global cap", func(t *testing.T) {
		t.Parallel()
		n := &notes{day: worklog.Day{Items: []worklog.Item{running("o/r", "r-4", 4), inReview("o/r", "r-5", 5)}}}
		if _, err := unblockPass(t, n, rv(), nil, trackertest.New(t), 1); err != nil {
			t.Fatal(err)
		}
		if len(n.log) != 0 {
			t.Errorf("log %q", n.log)
		}
	})
	t.Run("over the project's cap", func(t *testing.T) {
		t.Parallel()
		var items []worklog.Item
		for _, id := range []int{1, 2, 3} { // ghCfg gives a project max 3
			items = append(items, running("o/r", "r-"+itoa(id), id))
		}
		items = append(items, inReview("o/r", "r-5", 5))
		n := &notes{day: worklog.Day{Items: items}}
		if _, err := unblockPass(t, n, rv(), nil, trackertest.New(t), 9); err != nil {
			t.Fatal(err)
		}
		if len(n.log) != 0 {
			t.Errorf("log %q", n.log)
		}
	})
	t.Run("a held unblock is not recorded, and runs once a slot is free", func(t *testing.T) {
		t.Parallel()
		n := &notes{day: worklog.Day{Items: []worklog.Item{running("o/r", "r-4", 4), inReview("o/r", "r-5", 5)}}}
		if _, err := unblockPass(t, n, rv(), nil, trackertest.New(t), 1); err != nil {
			t.Fatal(err)
		}
		if len(n.parts) != 0 {
			t.Errorf("parts %v", n.parts)
		}
		n2 := &notes{day: worklog.Day{Items: []worklog.Item{running("o/r", "r-4", 4), inReview("o/r", "r-5", 5)}}}
		n2.day.Items[0].State = "WAITING"
		if _, err := unblockPass(t, n2, rv(), nil, trackertest.New(t), 1); err != nil {
			t.Fatal(err)
		}
		if len(n2.instructions) != 1 {
			t.Errorf("log %q", n2.log)
		}
	})
}

func TestRecorderNumbering(t *testing.T) {
	t.Parallel()
	parts := []worklog.Part{{Repo: "o/r", N: 1, Kind: "Human session"}, {Repo: "o/r", N: 3, Kind: "Land", Title: "Auto-merged"}, {Repo: "o/x", N: 9, Kind: PartKind, Title: PartTitle}}
	if rec := recorderFor(parts, "o/r", PartTitle, partHeader); rec.n != 4 || rec.written {
		t.Errorf("no Part of ours: %+v", rec)
	}
	parts = append(parts, worklog.Part{Repo: "o/r", N: 2, Kind: PartKind, Title: PartTitle, Body: "b"})
	if rec := recorderFor(parts, "o/r", PartTitle, partHeader); rec.n != 2 || !rec.written || rec.body != "b" {
		t.Errorf("ours: %+v", rec)
	}
	if rec := recorderFor(nil, "o/r", PartTitle, partHeader); rec.n != 1 {
		t.Errorf("empty: %+v", rec)
	}
}

func TestUnblocksToday(t *testing.T) {
	t.Parallel()
	set := func(ls ...string) map[string]bool {
		m := map[string]bool{}
		for _, l := range ls {
			m[l] = true
		}
		return m
	}
	tests := []struct {
		name string
		h    map[string]bool
		want int
	}{
		{"empty", set(), 0},
		{"old evidence lines only", set(recordLine("web-1", checkKey("lint", "s1")), recordLine("web-1", commentKey("c1"))), 0},
		{"one dispatch, several evidence lines", set(dispatchLine("web-1", 1), recordLine("web-1", checkKey("lint", "s1")), recordLine("web-1", commentKey("c1"))), 1},
		{"three dispatches", set(dispatchLine("web-1", 1), dispatchLine("web-1", 2), dispatchLine("web-1", 3)), 3},
		{"other items do not count", set(dispatchLine("web-1", 1), dispatchLine("web-10", 1), dispatchLine("web-2", 1)), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := unblocksToday(tt.h, "web-1"); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

// TestUnblockCap: the third unblock of a day dispatches; the fourth moves the item to WAITING, once.
func TestUnblockCap(t *testing.T) {
	t.Parallel()
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks: map[string][]automerge.Check{"sha1": {red("lint")}, "sha2": {red("lint")}, "sha3": {red("lint")}, "sha4": {red("lint")}}}
	day := worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}
	pass := func(sha string) (*notes, string) {
		t.Helper()
		rv.prs["o/r"] = []automerge.Open{pr(5, sha)}
		n := &notes{day: day}
		out, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
		if err != nil {
			t.Fatal(err)
		}
		day.Parts = n.parts
		return n, out
	}
	for i, sha := range []string{"sha1", "sha2", "sha3"} {
		n, _ := pass(sha)
		if len(n.instructions) != 1 || !strings.Contains(n.parts[0].Body, dispatchLine("r-5", i+1)) {
			t.Fatalf("unblock %d: %q\n%+v", i+1, n.log, n.parts)
		}
	}
	n, out := pass("sha4")
	if len(n.instructions) != 0 || len(n.parts) != 0 {
		t.Fatalf("fourth unblock dispatched: %q", n.log)
	}
	if want := []string{`transition r-5 WAITING "stuck: unblocked 3 times today"`}; !slices.Equal(n.log, want) {
		t.Fatalf("log %q, want %q", n.log, want)
	}
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "stuck: unblocked 3 times today") {
		t.Errorf("out %q", out)
	}
	// Now WAITING: a later pass leaves it alone.
	day.Items[0].State = "WAITING"
	if n, out := pass("sha4"); len(n.log) != 0 || out != "" {
		t.Errorf("a WAITING item was touched: %q %q", n.log, out)
	}
}

// TestUnblockPrivateTaskByBranch finds the PR of a private task's item by its checkout's name,
// the task id, as for any other branch.
func TestUnblockPrivateTaskByBranch(t *testing.T) {
	t.Parallel()
	it := worklog.Item{Repo: "o/r", ID: "bw-a1b2", State: "IN_REVIEW", Dispatch: &vocab.Marker{Ws: "/w/o/r/bw-a1b2", Pane: "s/bw-a1b2"},
		Ref: "beadwork:o/r/bw-a1b2", Kind: vocab.KindIssue}
	n := &notes{day: worklog.Day{Items: []worklog.Item{it}}}
	open := automerge.Open{Number: 9, URL: "https://github.com/o/r/pull/9", Head: "bw-a1b2", HeadSHA: "sha9"}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {open}},
		checks: map[string][]automerge.Check{"sha9": {red("lint")}}}
	if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	wantLog := []string{"dispatch bw-a1b2 fresh instruction", "part o/r n=1 Agent batch: Unblocked"}
	if !slices.Equal(n.log, wantLog) {
		t.Errorf("log %q, want %q", n.log, wantLog)
	}
}

func TestConflictEvidence(t *testing.T) {
	t.Parallel()
	const sha = "abc123"
	handled := map[string]bool{recordLine("web-1", conflictKey("old")): true}
	if e := newEvidence("web-1", sha, nil, nil, "main", nil); e.none() || e.conflict != "main" {
		t.Errorf("a conflict is no evidence: %+v", e)
	}
	if e := newEvidence("web-1", "old", nil, nil, "main", handled); !e.none() {
		t.Errorf("the same head still conflicting is new again: %+v", e)
	}
	if e := newEvidence("web-1", sha, nil, nil, "main", handled); e.none() {
		t.Error("a new head conflicting is not new")
	}
	if got := newEvidence("web-1", sha, nil, nil, "main", nil).lines("web-1"); !slices.Equal(got, []string{"- web-1 conflict @ abc123"}) {
		t.Errorf("lines %q", got)
	}

	p := pr(5, sha)
	draft := p
	draft.Draft = true
	tests := []struct {
		name      string
		pr        automerge.Open
		under     []automerge.Open
		merge     map[int]*bool
		yes, wait bool
	}{
		{"conflicting", p, nil, map[int]*bool{5: &no}, true, false},
		{"mergeable", p, nil, map[int]*bool{5: &yes}, false, false},
		{"not computed yet", p, nil, map[int]*bool{5: nil}, false, true},
		{"a draft", draft, nil, map[int]*bool{5: &no}, false, false},
		{"over a mergeable PR", p, []automerge.Open{pr(4, "s4")}, map[int]*bool{5: &no, 4: &yes}, true, false},
		{"over a conflicting PR", p, []automerge.Open{pr(4, "s4"), pr(3, "s3")}, map[int]*bool{5: &no, 4: &yes, 3: &no}, false, false},
		{"over a PR not computed yet", p, []automerge.Open{pr(4, "s4")}, map[int]*bool{5: &no, 4: nil}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if yes, wait := conflicts(tt.pr, tt.under, tt.merge); yes != tt.yes || wait != tt.wait {
				t.Errorf("conflicts = %v, %v; want %v, %v", yes, wait, tt.yes, tt.wait)
			}
		})
	}
}

func TestConflictInstruction(t *testing.T) {
	t.Parallel()
	got := evidence{sha: "abc", conflict: "issue-4"}.instruction("https://github.com/o/r/pull/5")
	for _, want := range []string{"https://github.com/o/r/pull/5", "`issue-4`", "`issue-4@origin`", "never a merge", "both sides' intent", "gates", "push"} {
		if !strings.Contains(got, want) {
			t.Errorf("instruction lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "checks are failing") || strings.Contains(got, "review comments") {
		t.Errorf("instruction names evidence there is none of:\n%s", got)
	}
}

// stackPR is PR n of a stack: its head issue-n on base.
func stackPR(n int, base string) automerge.Open {
	o := pr(n, "sha"+itoa(n))
	o.Base = base
	return o
}

// TestUnblockConflictStack has a stack main <- #4 <- #5, both conflicting: only #4, the lowest,
// is unblocked. Once #4 merges cleanly, #5's conflict counts, once for its head.
func TestUnblockConflictStack(t *testing.T) {
	t.Parallel()
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {stackPR(4, "main"), stackPR(5, "issue-4")}},
		merge: map[int]*bool{4: &no, 5: &no}}
	day := worklog.Day{Items: []worklog.Item{inReview("o/r", "r-4", 4), inReview("o/r", "r-5", 5)}}
	n := &notes{day: day}
	out, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.log, []string{"dispatch r-4 fresh instruction", "part o/r n=1 Agent batch: Unblocked"}) {
		t.Fatalf("log %q", n.log)
	}
	if !strings.Contains(n.instructions[0], "conflicts with its base `main`") || !strings.Contains(n.instructions[0], "pull/4") {
		t.Errorf("instruction %q", n.instructions[0])
	}
	if !strings.Contains(n.parts[0].Body, "- r-4 conflict @ sha4") || strings.Contains(n.parts[0].Body, "r-5") {
		t.Errorf("part %q", n.parts[0].Body)
	}
	if !strings.Contains(out, "conflicts with main") {
		t.Errorf("out %q", out)
	}

	rv.merge[4] = &yes
	day.Parts = n.parts
	day.Items[0].State = "IN_PROGRESS"
	n = &notes{day: day}
	if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	if len(n.instructions) != 1 || !strings.Contains(n.instructions[0], "`issue-4`") {
		t.Fatalf("log %q", n.log)
	}
	day.Parts = n.parts
	n = &notes{day: day}
	if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 0 {
		t.Errorf("the same conflicting head was unblocked again: %q", n.log)
	}
}

// TestUnblockConflictNotYet leaves an item whose PR's mergeability GitHub has not computed.
func TestUnblockConflictNotYet(t *testing.T) {
	t.Parallel()
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, merge: map[int]*bool{5: nil}}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
	if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 0 {
		t.Errorf("log %q", n.log)
	}
}

// batchItem is an IN_REVIEW batch whose checkout names no branch, with its PRs' branches.
func batchItem(branches ...string) worklog.Item {
	return worklog.Item{Repo: "o/r", ID: "b-1", State: "IN_REVIEW", Dispatch: &vocab.Marker{Ws: "/w/o/r/bosun-batch-r-4", Pane: "s/b-1"},
		Kind: vocab.KindBatch, Branches: branches}
}

// TestUnblockBatch has a batch of the stack main <- #4 <- #5: one dispatch for the record, naming
// each PR that needs work, once per piece of evidence.
func TestUnblockBatch(t *testing.T) {
	t.Parallel()
	stack := func() []automerge.Open { return []automerge.Open{stackPR(5, "issue-4"), stackPR(4, "main")} }
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": stack()}, merge: map[int]*bool{4: &no, 5: &no}}
	day := worklog.Day{Items: []worklog.Item{batchItem("issue-4", "issue-5")}}
	pass := func() *notes {
		t.Helper()
		n := &notes{day: day}
		if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
			t.Fatal(err)
		}
		if len(n.parts) > 0 {
			day.Parts = n.parts
		}
		return n
	}

	n := pass()
	if len(n.instructions) != 1 {
		t.Fatalf("log %q", n.log)
	}
	got := n.instructions[0]
	for _, want := range []string{"pull/4 (branch `issue-4`)", "its base `main`", "every branch stacked on it (`issue-5`)",
		"rewrite these branches (`issue-4`, `issue-5`), for this rebase only"} {
		if !strings.Contains(got, want) {
			t.Errorf("instruction lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "pull/5") {
		t.Errorf("the PR over the conflicting one is named as needing work:\n%s", got)
	}
	if n := pass(); len(n.log) != 0 {
		t.Fatalf("the same evidence again: %q", n.log)
	}

	rv.merge = nil
	rv.checks = map[string][]automerge.Check{"sha5": {red("lint")}}
	n = pass()
	if len(n.instructions) != 1 || !strings.Contains(n.instructions[0], "pull/5") || strings.Contains(n.instructions[0], "pull/4") {
		t.Fatalf("a red check on the top PR: %q %q", n.log, n.instructions)
	}

	for i, sha := range []string{"new4", "new5"} { // a new commit on either PR
		prs := []automerge.Open{stackPR(4, "main"), stackPR(5, "issue-4")}
		prs[i].HeadSHA = sha
		rv.prs["o/r"] = prs
		rv.checks = map[string][]automerge.Check{sha: {red("lint")}}
		if n := pass(); len(n.instructions) != 1 || !strings.Contains(n.instructions[0], "pull/"+itoa(4+i)) {
			t.Errorf("a new commit %s: %q", sha, n.log)
		}
		day.Parts = nil // lift the daily cap
	}
}

// TestUnblockBatchByMembers finds the PRs of a batch with no recorded branches, whose worker
// pushes itself, by its members' branches.
func TestUnblockBatchByMembers(t *testing.T) {
	t.Parallel()
	member := worklog.Item{Repo: "o/r", ID: "r-4", State: "IN_REVIEW", Batch: "b-1", Ref: "o/r#4", Kind: vocab.KindIssue}
	n := &notes{day: worklog.Day{Items: []worklog.Item{batchItem(), member}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(4, "sha4")}},
		checks: map[string][]automerge.Check{"sha4": {red("lint")}}}
	if _, err := unblockPass(t, n, rv, nil, trackertest.New(t), 4); err != nil {
		t.Fatal(err)
	}
	if len(n.instructions) != 1 {
		t.Errorf("log %q", n.log)
	}
}

// After an unblock the pass goes on with the record as the worklog has it: a member still TODO is
// left to its batch, which is said to be IN_PROGRESS. A record that cannot be read back is
// an error of the pass and no event of the project's, and the evidence is recorded as handled all
// the same.
func TestUnblockReadsTheRecordBack(t *testing.T) {
	t.Parallel()
	s := newSink()
	pass := func(n *notes) (string, error) {
		f := trackertest.New(t)
		f.Add(ready("o/r", 6))
		n.day = worklog.Day{Items: []worklog.Item{batchItem("issue-5"), todo(6, "b-1")}}
		var out strings.Builder
		err := Pass{Notes: n, GitHub: f, Out: &out, Events: s, Reviews: &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha5")}},
			checks: map[string][]automerge.Check{"sha5": {red("lint")}}}}.Run(t.Context(), ghCfg(4, "o/r"))
		return out.String(), err
	}
	n := &notes{}
	if out, err := pass(n); err != nil || !strings.Contains(out, "^r-6 is in the batch ^b-1, which is IN_PROGRESS") {
		t.Errorf("out %q, err %v", out, err)
	}
	n = &notes{failRecord: errors.New("boom")}
	if _, err := pass(n); err == nil || !strings.Contains(err.Error(), "^b-1 was unblocked but its record could not be read back: boom") || len(n.parts) != 1 {
		t.Errorf("err %v, parts %+v", err, n.parts)
	}
	if len(s.raised) != 0 {
		t.Errorf("raised %v, want none: the unblock succeeded", s.raised)
	}
}
