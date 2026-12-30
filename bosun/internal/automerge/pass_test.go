package automerge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

// fakeGH answers gh api calls from a table keyed by endpoint, and records every call. A key
// absent from the table is an error, so a test learns of a call it did not expect.
type fakeGH struct {
	resp  map[string]string
	calls []string
	polls []string // successive statuses of the merge poll
}

func (f *fakeGH) run(_ context.Context, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if len(args) < 2 || args[0] != "api" {
		return nil, fmt.Errorf("fake gh: %q", call)
	}
	key := args[len(args)-1]
	if strings.HasSuffix(key, "/merge-async") && slices.Contains(args, "PUT") {
		return []byte(`{"status":"pending","details":{"message":"Merge request enqueued.","uuid":"u-1","merge_method":"default","merge_action":"default","expected_head_sha":"sha2","bypass_rules":false}}`), nil
	}
	if strings.HasSuffix(key, "/merge-async/u-1") {
		if len(f.polls) == 0 {
			return nil, errors.New("fake gh: polled too often")
		}
		s := f.polls[0]
		f.polls = f.polls[1:]
		return fmt.Appendf(nil, `{"status":%q,"details":{"uuid":"u-1"}}`, s), nil
	}
	if r, ok := f.resp[key]; ok {
		return []byte(r), nil
	}
	return nil, fmt.Errorf("fake gh: no answer for %q", call)
}

func (f *fakeGH) merged() bool {
	return slices.ContainsFunc(f.calls, func(c string) bool { return strings.Contains(c, "PUT") })
}

type fakeNotes struct {
	project worklog.Project
	err     error
	parts   []worklog.Part
	partErr error
	// moves is each Transition, "<id> <state> <summary>".
	moves   []string
	moveErr error
}

func (f *fakeNotes) Transition(_ context.Context, id, to, summary string) (worklog.Item, error) {
	f.moves = append(f.moves, id+" "+to+" "+summary)
	return worklog.Item{ID: id, State: to, Summary: summary}, f.moveErr
}

func (f *fakeNotes) Project(context.Context, string) (worklog.Project, error) {
	return f.project, f.err
}
func (f *fakeNotes) WritePart(_ context.Context, p worklog.Part) error {
	f.parts = append(f.parts, p)
	return f.partErr
}

const pr = "repos/o/r/pulls/"

// stackResp is a repo o/r whose open PRs are #1 (issue-1 on main) and #2 (issue-2 on #1's head),
// both green and small.
func stackResp() map[string]string {
	pull := func(n, base string) string {
		return fmt.Sprintf(`{"number":%[1]s,"html_url":"https://github.com/o/r/pull/%[1]s","draft":false,"labels":[],
			"head":{"ref":"issue-%[1]s","sha":"sha%[1]s","repo":{"full_name":"o/r"}},"base":{"ref":%[2]q}}`, n, base)
	}
	m := map[string]string{
		"repos/o/r":                                 `{"default_branch":"main"}`,
		"repos/o/r/stacks?per_page=100":             `[{"open":false,"pull_requests":[{"number":1},{"number":2}]},{"open":true,"pull_requests":[{"number":1},{"number":2}]}]`,
		pr[:len(pr)-1] + "?state=open&per_page=100": "[" + pull("1", "main") + "," + pull("2", "issue-1") + "]",
	}
	for _, n := range []string{"1", "2"} {
		m[pr+n] = `{"mergeable":true,"draft":false,"additions":10,"deletions":5,"changed_files":1,"merged":true,"merge_commit_sha":"merge` + n + `"}`
		m[pr+n+"/files?per_page=100"] = `[{"filename":"src/f` + n + `.go"}]`
		m["repos/o/r/commits/sha"+n+"/check-runs?per_page=100"] = `{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}`
		m["repos/o/r/commits/sha"+n+"/status"] = `{"statuses":[]}`
		m["repos/o/r/issues/"+n] = `{"labels":[{"name":"ready-for-agent"}]}`
	}
	return m
}

func newPass(f *fakeGH, n *fakeNotes, out *bytes.Buffer) Pass {
	g := NewGitHub(f.run)
	g.Sleep = func(context.Context, time.Duration) error { return nil }
	return Pass{GitHub: g, Notes: n, Out: out}
}

func projects() map[string]config.Project {
	return map[string]config.Project{"o/r": {AutoMerge: &config.AutoMerge{Deny: []string{".github/**"}, MaxFiles: 5, MaxLines: 100}}}
}

func note(branches ...string) *fakeNotes {
	b := map[string]bool{}
	for _, x := range branches {
		b[x] = true
	}
	return &fakeNotes{project: worklog.Project{Branches: b, Section: true, NextPart: 3}}
}

func TestPassMergesQualifyingStack(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp(), polls: []string{"pending", "merged"}}
	n := note("issue-1", "issue-2")
	var out bytes.Buffer
	if err := newPass(f, n, &out).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	var puts []string
	for _, c := range f.calls {
		if strings.Contains(c, "PUT") {
			puts = append(puts, c)
		}
	}
	if want := []string{"api --method PUT repos/o/r/pulls/2/merge-async"}; !slices.Equal(puts, want) {
		t.Fatalf("merges = %q, want %q (the top PR only)", puts, want)
	}
	if len(f.polls) != 0 {
		t.Errorf("polls left: %v", f.polls)
	}
	if len(n.parts) != 1 {
		t.Fatalf("parts = %+v", n.parts)
	}
	p := n.parts[0]
	if p.Repo != "o/r" || p.N != 3 || p.Kind != "Land" || p.Title != "Auto-merged" || p.Icon != "✅" {
		t.Errorf("part = %+v", p)
	}
	for _, want := range []string{
		"[o/r#2](https://github.com/o/r/pull/2)", "revert `merge2`", "[o/r#1](https://github.com/o/r/pull/1)", "revert `merge1`",
		"passed dispatched, native-stack, checks, mergeable, deny, allow, size, no-automerge, ready-for-human",
	} {
		if !strings.Contains(p.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, p.Body)
		}
	}
	if strings.Index(p.Body, "#2") > strings.Index(p.Body, "o/r#1](") {
		t.Errorf("body lists the stack bottom first:\n%s", p.Body)
	}
	if !strings.Contains(out.String(), "o/r: merged #1, #2") {
		t.Errorf("out = %q", out.String())
	}
}

func TestPassHoldsStack(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		edit  func(map[string]string)
		notes *fakeNotes
		want  string
	}{
		{"one PR failing holds both", func(m map[string]string) {
			m[pr+"2"] = strings.Replace(m[pr+"2"], `"mergeable":true`, `"mergeable":false`, 1)
		}, note("issue-1", "issue-2"), "#2 mergeable: conflicts"},
		{"a PR not dispatched", nil, note("issue-1"), "#2 dispatched"},
		{"a denied path", func(m map[string]string) { m[pr+"1/files?per_page=100"] = `[{"filename":".github/workflows/x.yml"}]` }, note("issue-1", "issue-2"), "#1 deny"},
		{"issue is ready-for-human", func(m map[string]string) { m["repos/o/r/issues/1"] = `{"labels":[{"name":"ready-for-human"}]}` }, note("issue-1", "issue-2"), "#1 ready-for-human"},
		{"not a native stack", func(m map[string]string) { m["repos/o/r/stacks?per_page=100"] = `[]` }, note("issue-1", "issue-2"), "#1 native-stack: not an open GitHub native stack"},
		{"native stack lists other PRs", func(m map[string]string) {
			m["repos/o/r/stacks?per_page=100"] = `[{"open":true,"pull_requests":[{"number":1}]},{"open":true,"pull_requests":[{"number":2},{"number":1}]},{"open":true,"pull_requests":[{"number":1},{"number":2},{"number":3}]},{"open":false,"pull_requests":[{"number":1},{"number":2}]}]`
		}, note("issue-1", "issue-2"), "#2 native-stack"},
		{"check pending", func(m map[string]string) {
			m["repos/o/r/commits/sha2/check-runs?per_page=100"] = `{"check_runs":[{"name":"ci","status":"in_progress"}]}`
		}, note("issue-1", "issue-2"), "ci (in_progress)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resp := stackResp()
			if tt.edit != nil {
				tt.edit(resp)
			}
			f := &fakeGH{resp: resp}
			var out bytes.Buffer
			if err := newPass(f, tt.notes, &out).Run(t.Context(), projects()); err != nil {
				t.Fatal(err)
			}
			if f.merged() || len(tt.notes.parts) != 0 {
				t.Fatalf("a held stack was merged: calls %q parts %v", f.calls, tt.notes.parts)
			}
			if !strings.Contains(out.String(), "#1, #2 held: ") || !strings.Contains(out.String(), tt.want) {
				t.Errorf("out = %q, want held with %q", out.String(), tt.want)
			}
		})
	}
}

// TestPassSkipsReadsOfForeignStack spends no call on a stack bosun did not dispatch.
func TestPassSkipsReadsOfForeignStack(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp()}
	if err := newPass(f, note(), &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "check-runs") || strings.Contains(c, "/files") {
			t.Errorf("read a foreign stack: %s", c)
		}
	}
}

func TestPassOnlyConfiguredProjects(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp()}
	n := note("issue-1", "issue-2")
	err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), map[string]config.Project{"o/r": {}})
	if err != nil || len(f.calls) != 0 {
		t.Fatalf("a project with no auto_merge was touched: %v %q", err, f.calls)
	}
}

func TestPassErrorsDoNotStopOtherProjects(t *testing.T) {
	t.Parallel()
	resp := stackResp()
	f := &fakeGH{resp: resp, polls: []string{"merged"}}
	n := &fakeNotes{project: worklog.Project{Branches: map[string]bool{"issue-1": true, "issue-2": true}, Section: true, NextPart: 1}}
	broken := &config.AutoMerge{MaxFiles: 1, MaxLines: 1}
	ps := map[string]config.Project{"a/broken": {AutoMerge: broken}, "o/r": projects()["o/r"], "z/broken": {AutoMerge: broken}}
	err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), ps)
	if err == nil || !strings.Contains(err.Error(), "auto-merge a/broken") || !strings.Contains(err.Error(), "auto-merge z/broken") {
		t.Fatalf("err = %v, want both broken projects named", err)
	}
	if !f.merged() {
		t.Error("o/r was not merged after a/broken failed")
	}
}

func TestPassNoNote(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp()}
	n := &fakeNotes{err: errors.New("no note today")}
	err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects())
	if err == nil || !strings.Contains(err.Error(), "no note today") || f.merged() {
		t.Fatalf("err = %v, merged = %v", err, f.merged())
	}
}

func TestMergeFailures(t *testing.T) {
	t.Parallel()
	for name, polls := range map[string][]string{"failed": {"pending", "failed"}, "never done": {"pending", "pending", "pending"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: stackResp(), polls: polls}
			n := note("issue-1", "issue-2")
			ps := newPass(f, n, &bytes.Buffer{})
			ps.GitHub.MaxPolls = 3
			if err := ps.Run(t.Context(), projects()); err == nil || !strings.Contains(err.Error(), "#1, #2") {
				t.Fatalf("err = %v", err)
			}
			if len(n.parts) != 0 {
				t.Errorf("wrote a Part for a merge that did not complete: %v", n.parts)
			}
		})
	}
}

func TestPartWriteFailureSaysMerged(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
	n := note("issue-1", "issue-2")
	n.partErr = errors.New("locked")
	err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects())
	if err == nil || !strings.Contains(err.Error(), "merged, but the note has no Part") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v", err)
	}
}

func TestOnlyOneStackPerProjectPerPass(t *testing.T) {
	t.Parallel()
	resp := stackResp()
	// A second, independent PR #3 on main.
	resp["repos/o/r/pulls?state=open&per_page=100"] = strings.TrimSuffix(resp["repos/o/r/pulls?state=open&per_page=100"], "]") +
		`,{"number":3,"html_url":"u3","draft":false,"labels":[],"head":{"ref":"issue-3","sha":"sha3","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]`
	f := &fakeGH{resp: resp, polls: []string{"merged"}}
	n := note("issue-1", "issue-2", "issue-3")
	if err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	puts := 0
	for _, c := range f.calls {
		if strings.Contains(c, "PUT") {
			puts++
		}
	}
	if puts != 1 || len(n.parts) != 1 {
		t.Fatalf("puts = %d, parts = %d, want 1 and 1", puts, len(n.parts))
	}
}

// TestSinglePRNeedsNoNativeStack merges a lone PR on the default branch, with no stacks listed.
func TestSinglePRNeedsNoNativeStack(t *testing.T) {
	t.Parallel()
	resp := stackResp()
	delete(resp, "repos/o/r/stacks?per_page=100")
	resp["repos/o/r/pulls?state=open&per_page=100"] = `[{"number":1,"html_url":"u1","draft":false,"labels":[],"head":{"ref":"issue-1","sha":"sha1","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]`
	f := &fakeGH{resp: resp, polls: []string{"pending", "merged"}}
	n := note("issue-1")
	if err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	if !f.merged() || len(n.parts) != 1 {
		t.Fatalf("calls %q parts %v", f.calls, n.parts)
	}
}

// sink records what the pass reports to the events.
type sink struct{ raised, cleared []string }

func (s *sink) Raise(e events.Event) {
	s.raised = append(s.raised, string(e.Kind)+" "+e.Repo+": "+e.Title)
}
func (s *sink) Clear(k events.Kind, repo string) { s.cleared = append(s.cleared, string(k)+" "+repo) }

func TestPassReportsEvents(t *testing.T) {
	t.Parallel()
	// A project that fails is raised, a clean one cleared.
	broken := &config.AutoMerge{MaxFiles: 1, MaxLines: 1}
	ps := map[string]config.Project{"a/broken": {AutoMerge: broken}, "o/r": projects()["o/r"]}
	f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
	p := newPass(f, note("issue-1", "issue-2"), &bytes.Buffer{})
	s := &sink{}
	p.Events = s
	if err := p.Run(t.Context(), ps); err == nil {
		t.Fatal("want the pass's error")
	}
	if len(s.raised) != 1 || !strings.HasPrefix(s.raised[0], "error a/broken: bosun's auto-merge pass failed for a/broken: ") ||
		!slices.Equal(s.cleared, []string{"error o/r"}) {
		t.Errorf("raised %q cleared %q", s.raised, s.cleared)
	}

	// A failure of the worklog's read is an event like any other.
	s = &sink{}
	n := &fakeNotes{err: errors.New("worklog down")}
	p = newPass(&fakeGH{resp: stackResp()}, n, &bytes.Buffer{})
	p.Events = s
	if err := p.Run(t.Context(), projects()); err == nil {
		t.Fatal("want the pass's error")
	}
	if len(s.raised) != 1 || len(s.cleared) != 0 {
		t.Errorf("raised %q cleared %q", s.raised, s.cleared)
	}
}

// reviewed is a project read from records only, with no journal: #1 and #2 are the PRs of two
// IN_REVIEW records, and no dispatch marker names their branches.
func reviewed() *fakeNotes {
	return &fakeNotes{project: worklog.Project{
		PRs: map[int]string{1: "o/r#1", 2: "o/r#2"},
		Watched: []worklog.Watch{
			{ID: "r-1", State: "IN_REVIEW", PR: 1, Ref: "o/r#1"},
			{ID: "r-2", State: "IN_REVIEW", PR: 2, Ref: "o/r#2"},
		},
	}}
}

// TestNoJournalMergesWatchedPRsAndSaysSoOnTheirRecords: with no journal section, an IN_REVIEW
// record's PR is merged when it passes the gates, and each record's summary says so; no Part is
// written.
func TestNoJournalMergesWatchedPRsAndSaysSoOnTheirRecords(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
	n := reviewed()
	if err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	if !f.merged() || len(n.parts) != 0 {
		t.Fatalf("merged %v, parts %v, want a merge and no Part", f.merged(), n.parts)
	}
	want := []string{
		"r-1 IN_REVIEW bosun merged #1 with merge-async on #2; revert `merge1`",
		"r-2 IN_REVIEW bosun merged #2 with merge-async on #2; revert `merge2`",
	}
	if !slices.Equal(n.moves, want) {
		t.Errorf("moves = %q, want %q", n.moves, want)
	}
}

// TestUnwatchedPRIsHeldOnDispatched: a PR that no dispatch's record watches (a hand-opened PR's
// record has a pr and no ws, so Project leaves it out) is held on `dispatched`, journal or not.
func TestUnwatchedPRIsHeldOnDispatched(t *testing.T) {
	t.Parallel()
	for _, section := range []bool{false, true} {
		t.Run(fmt.Sprintf("section=%v", section), func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
			n := reviewed()
			delete(n.project.PRs, 2) // #2 is on top of #1: the stack is held whole
			n.project.Section, n.project.NextPart = section, 1
			var out bytes.Buffer
			if err := newPass(f, n, &out).Run(t.Context(), projects()); err != nil {
				t.Fatal(err)
			}
			if f.merged() || len(n.moves) != 0 || len(n.parts) != 0 || !strings.Contains(out.String(), "not one of bosun's dispatches") {
				t.Errorf("merged %v, moves %q, parts %v, out %q", f.merged(), n.moves, n.parts, out.String())
			}
		})
	}
}

// TestJournalSectionKeepsThePart: with a section, the Part is written as ever and the records
// are left alone, however the PRs came to be watched.
func TestJournalSectionKeepsThePart(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
	n := reviewed()
	n.project.Section, n.project.NextPart = true, 4
	if err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	if len(n.parts) != 1 || n.parts[0].N != 4 || n.parts[0].Title != "Auto-merged" || len(n.moves) != 0 {
		t.Errorf("parts %+v moves %q", n.parts, n.moves)
	}
}

func TestRecordWriteFailureSaysMerged(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: stackResp(), polls: []string{"merged"}}
	n := reviewed()
	n.moveErr = errors.New("locked")
	err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects())
	if err == nil || !strings.Contains(err.Error(), "merged, but the records say nothing of it") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v", err)
	}
}

// batchStackResp is a repo o/r with a 2-PR native stack (#10 on head1, #11 on head2), both green
// and small, with GitHub issues #1 and #2 ready-for-agent.
func batchStackResp(head1, head2 string) map[string]string {
	pull := func(n, head, base string) string {
		return fmt.Sprintf(`{"number":%s,"html_url":"https://github.com/o/r/pull/%s","draft":false,"labels":[],
			"head":{"ref":%q,"sha":"sha%s","repo":{"full_name":"o/r"}},"base":{"ref":%q}}`, n, n, head, n, base)
	}
	m := map[string]string{
		"repos/o/r":                                 `{"default_branch":"main"}`,
		"repos/o/r/stacks?per_page=100":             `[{"open":true,"pull_requests":[{"number":10},{"number":11}]}]`,
		pr[:len(pr)-1] + "?state=open&per_page=100": "[" + pull("10", head1, "main") + "," + pull("11", head2, head1) + "]",
		"repos/o/r/issues/1":                        `{"labels":[{"name":"ready-for-agent"}]}`,
		"repos/o/r/issues/2":                        `{"labels":[{"name":"ready-for-agent"}]}`,
	}
	for _, n := range []string{"10", "11"} {
		m[pr+n] = `{"mergeable":true,"draft":false,"additions":10,"deletions":5,"changed_files":1,"merged":true,"merge_commit_sha":"merge` + n + `"}`
		m[pr+n+"/files?per_page=100"] = `[{"filename":"src/f` + n + `.go"}]`
		m["repos/o/r/commits/sha"+n+"/check-runs?per_page=100"] = `{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}`
		m["repos/o/r/commits/sha"+n+"/status"] = `{"statuses":[]}`
	}
	return m
}

// TestPassMergesBatchStack: a batch's PR stack passes dispatched (by checkout prefix or watched
// member PRs), checks its members' issues against label gates, and merges as one unit.
func TestPassMergesBatchStack(t *testing.T) {
	t.Parallel()
	const batchID = "bosun-batch-r-1"
	batchNote := func() *fakeNotes {
		return &fakeNotes{project: worklog.Project{
			Branches: map[string]bool{batchID: true},
			Batches:  map[string][]string{batchID: {"o/r#1", "o/r#2"}},
			Watched:  []worklog.Watch{{ID: batchID, State: "IN_PROGRESS", Branch: batchID}},
			Section:  true,
			NextPart: 2,
		}}
	}
	tests := []struct {
		name  string
		head1 string
		head2 string
		notes func() *fakeNotes
		edit  func(map[string]string)
		want  string // "" expects merge of #10, #11 via top #11
	}{
		{
			name:  "checkout-prefixed issue branches merge as one stack",
			head1: batchID + "/issue-1", head2: batchID + "/issue-2",
			notes: batchNote,
		},
		{
			name:  "checkout-dashed branches check member issues and merge",
			head1: batchID + "-step-1", head2: batchID + "-step-2",
			notes: batchNote,
		},
		{
			name:  "member ready-for-human holds the batch stack",
			head1: batchID + "-step-1", head2: batchID + "-step-2",
			notes: batchNote,
			edit:  func(m map[string]string) { m["repos/o/r/issues/2"] = `{"labels":[{"name":"ready-for-human"}]}` },
			want:  "ready-for-human: its issue is ready-for-human",
		},
		{
			name:  "member no-automerge holds the batch stack",
			head1: batchID + "/issue-1", head2: batchID + "/issue-2",
			notes: batchNote,
			edit:  func(m map[string]string) { m["repos/o/r/issues/1"] = `{"labels":[{"name":"no-automerge"}]}` },
			want:  "#10 no-automerge: its issue has the label",
		},
		{
			name:  "arbitrary branches watched through IN_REVIEW member PRs merge",
			head1: "ticket-1", head2: "ticket-2",
			notes: func() *fakeNotes {
				return &fakeNotes{project: worklog.Project{
					Branches: map[string]bool{batchID: true},
					PRs:      map[int]string{10: "o/r#1", 11: "o/r#2"},
					Batches:  map[string][]string{batchID: {"o/r#1", "o/r#2"}},
					Section:  true, NextPart: 2,
				}}
			},
		},
		{
			name:  "similar prefix without separator is not dispatched",
			head1: batchID + "0/issue-1", head2: batchID + "0/issue-2",
			notes: batchNote,
			want:  "#10 dispatched: head branch " + batchID + "0/issue-1 is not one of bosun's dispatches",
		},
		{
			name:  "retry batch suffix -again-2 does not match open batch",
			head1: batchID + "-again-2", head2: batchID + "-again-2/issue-2",
			notes: batchNote,
			want:  "#10 dispatched: head branch " + batchID + "-again-2 is not one of bosun's dispatches",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resp := batchStackResp(tt.head1, tt.head2)
			if tt.edit != nil {
				tt.edit(resp)
			}
			f := &fakeGH{resp: resp, polls: []string{"pending", "merged"}}
			n := tt.notes()
			var out bytes.Buffer
			if err := newPass(f, n, &out).Run(t.Context(), projects()); err != nil {
				t.Fatal(err)
			}
			if tt.want != "" {
				if f.merged() || !strings.Contains(out.String(), tt.want) {
					t.Fatalf("merged %v, out %q, want held with %q", f.merged(), out.String(), tt.want)
				}
				return
			}
			if !f.merged() || len(n.parts) != 1 || !strings.Contains(out.String(), "o/r: merged #10, #11") {
				t.Fatalf("merged %v, parts %+v, out %q", f.merged(), n.parts, out.String())
			}
			if !slices.Contains(f.calls, "api --method PUT repos/o/r/pulls/11/merge-async") {
				t.Errorf("calls = %q, want merge-async on top PR #11", f.calls)
			}
		})
	}

	t.Run("no journal records merge once on batch record", func(t *testing.T) {
		t.Parallel()
		f := &fakeGH{resp: batchStackResp(batchID+"/issue-1", batchID+"/issue-2"), polls: []string{"merged"}}
		n := batchNote()
		n.project.Section = false
		if err := newPass(f, n, &bytes.Buffer{}).Run(t.Context(), projects()); err != nil {
			t.Fatal(err)
		}
		want := []string{batchID + " IN_PROGRESS bosun merged #10, #11 with merge-async on #11; revert #11 `merge11`, #10 `merge10`"}
		if !f.merged() || len(n.parts) != 0 || !slices.Equal(n.moves, want) {
			t.Errorf("merged %v, parts %+v, moves %q, want %q", f.merged(), n.parts, n.moves, want)
		}
	})

	t.Run("linear batch stack checks Linear member issues and merges", func(t *testing.T) {
		t.Parallel()
		const linBatch = "bosun-batch-acme-eng-1"
		f := &fakeGH{resp: batchStackResp(linBatch+"/eng-1", linBatch+"/eng-2"), polls: []string{"merged"}}
		lin := trackertest.New(t)
		lin.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}})
		lin.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}})
		n := &fakeNotes{project: worklog.Project{
			Branches: map[string]bool{linBatch: true},
			Batches:  map[string][]string{linBatch: {"acme/ENG-1", "acme/ENG-2"}},
			Section:  true, NextPart: 1,
		}}
		var out bytes.Buffer
		ps := newPass(f, n, &out)
		ps.Linear = lin
		if err := ps.Run(t.Context(), linearProjects()); err != nil {
			t.Fatal(err)
		}
		if !f.merged() || len(n.parts) != 1 || len(lin.Reads()) != 2 {
			t.Fatalf("merged %v, parts %+v, reads %v, out %q", f.merged(), n.parts, lin.Reads(), out.String())
		}
	})
}

// Nothing of a held project is read, merged or reported, and its stacks stay watched.
func TestPassLeavesAHeldProjectAlone(t *testing.T) {
	t.Parallel()
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const watched = watchPrefix + "o/r #1, #2"
	store.Observe(watched, "x")
	f, s := &fakeGH{resp: stackResp()}, &sink{}
	p := newPass(f, note("issue-1", "issue-2"), &bytes.Buffer{})
	p.Events, p.Backoff, p.Held = s, store, map[string]bool{"o/r": true}
	if err := p.Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || len(s.raised) != 0 || len(s.cleared) != 0 {
		t.Errorf("calls %q, raised %q, cleared %q", f.calls, s.raised, s.cleared)
	}
	if store.Due(watched) {
		t.Error("its stack is no longer watched")
	}
}
