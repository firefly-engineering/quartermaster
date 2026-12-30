package tracker

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
)

// recorder answers gh with out, or err, and keeps the args of each call.
type recorder struct {
	out   string
	err   error
	calls [][]string
}

func (r *recorder) run(_ context.Context, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	return []byte(r.out), r.err
}

// rest is GitHub's REST answer for an issue, or for a PR when merged is not "".
func rest(state, reason string, pr bool, merged string) string {
	r := "null"
	if reason != "" {
		r = `"` + reason + `"`
	}
	p := ""
	if pr {
		m := "null"
		if merged != "" {
			m = `"` + merged + `"`
		}
		p = `,"pull_request":{"merged_at":` + m + `}`
	}
	return `{"title":"T","body":"B","state":"` + state + `","state_reason":` + r +
		`,"html_url":"https://github.com/o/r/issues/7","labels":[{"name":"ready-for-agent"},{"name":"bug"}]` + p + `}`
}

// closer is GitHub's GraphQL answer to closerQuery.
func closer(url string) string {
	nodes := "[]"
	if url != "" {
		nodes = `[{"closer":{"url":"` + url + `"}}]`
	}
	return `{"data":{"repository":{"issue":{"timelineItems":{"nodes":` + nodes + `}}}}}`
}

// byCall answers each gh call with the answer for its first non-flag arg after "api", and keeps
// the args of each call.
type byCall struct {
	answers map[string]string
	calls   [][]string
}

func (b *byCall) run(_ context.Context, args ...string) ([]byte, error) {
	b.calls = append(b.calls, args)
	out, ok := b.answers[args[1]]
	if !ok {
		return nil, errors.New("unexpected " + strings.Join(args, " "))
	}
	return []byte(out), nil
}

func TestIssue(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	for _, c := range []struct {
		name, out, closer string
		want              Issue
	}{
		{"open", rest("open", "", false, ""), "", Issue{State: Open}},
		{"open with sub-issues", strings.TrimSuffix(rest("open", "", false, ""), "}") + `,"sub_issues_summary":{"total":2}}`, "",
			Issue{State: Open, SubIssues: 2}},
		{"closed by a PR", rest("closed", "completed", false, ""), closer("https://github.com/o/r/pull/9"),
			Issue{State: Closed, Reason: Completed, ClosedBy: "https://github.com/o/r/pull/9"}},
		{"closed, nothing recorded", rest("closed", "not_planned", false, ""), closer(""), Issue{State: Closed, Reason: NotPlanned}},
		{"closed with no reason", rest("closed", "", false, ""), closer(""), Issue{State: Closed}},
		{"duplicate", rest("closed", "duplicate", false, ""), closer(""), Issue{State: Closed, Reason: Duplicate}},
		{"open PR", rest("open", "", true, ""), "", Issue{State: Open, PullRequest: true}},
		{"merged PR", rest("closed", "", true, "2026-01-02T03:04:05Z"), "", Issue{State: Merged, PullRequest: true}},
		{"closed PR", rest("closed", "", true, ""), "", Issue{State: Closed, PullRequest: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rec := &byCall{answers: map[string]string{"repos/o/r/issues/7": c.out, "graphql": c.closer}}
			got, err := NewGitHub(rec.run).Issue(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			c.want.Ref, c.want.Title, c.want.Body, c.want.URL = ref, "T", "B", "https://github.com/o/r/issues/7"
			c.want.Labels = []string{"ready-for-agent", "bug"}
			if !equal(got, c.want) {
				t.Errorf("got %+v\nwant %+v", got, c.want)
			}
			if want := []string{"api", "repos/o/r/issues/7"}; !slices.Equal(rec.calls[0], want) {
				t.Errorf("first call %q, want %q", rec.calls[0], want)
			}
			// Only a closed issue asks what closed it.
			if wantCalls := map[bool]int{true: 2, false: 1}[c.closer != ""]; len(rec.calls) != wantCalls {
				t.Errorf("calls %q", rec.calls)
			}
		})
	}
}

// TestIssueNotModified: over a fake gh behind a ghcache, the second read of an issue is a 304
// and returns the same issue.
func TestIssueNotModified(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	fake := ghcachetest.New()
	fake.Set("repos/o/r/issues/7", `W/"e1"`, rest("open", "", true, ""))
	g := NewGitHub(ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(fake.Run))
	first, err := g.Issue(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Issue(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if !equal(first, second) || second.Title != "T" || !second.PullRequest {
		t.Errorf("first %+v, second %+v", first, second)
	}
	if full, nm := fake.Answers(); full != 1 || nm != 1 {
		t.Errorf("full %d, not modified %d; want 1 and 1", full, nm)
	}
}

func TestIssueErrors(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	ctx := t.Context()

	_, err := NewGitHub((&recorder{err: errors.New("gh: Not Found (HTTP 404)")}).run).Issue(ctx, ref)
	if !errors.Is(err, ErrNotFound) || err.Error() != "o/r#7 is not on GitHub: not found" {
		t.Errorf("missing: %v", err)
	}
	_, err = NewGitHub((&recorder{err: errors.New("gh api: HTTP 502")}).run).Issue(ctx, ref)
	if err == nil || err.Error() != "gh: gh api: HTTP 502" {
		t.Errorf("failing: %v", err)
	}
	_, err = NewGitHub((&recorder{out: "not json"}).run).Issue(ctx, ref)
	if err == nil || !strings.HasPrefix(err.Error(), "gh: o/r#7: ") {
		t.Errorf("garbled: %v", err)
	}
	_, err = NewGitHub((&recorder{out: rest("locked", "", false, "")}).run).Issue(ctx, ref)
	if err == nil || err.Error() != "gh: o/r#7 is locked" {
		t.Errorf("odd state: %v", err)
	}
	_, err = NewGitHub(nil).Issue(ctx, ref)
	if err == nil || err.Error() != "gh: not available" {
		t.Errorf("no gh: %v", err)
	}
}

func TestReady(t *testing.T) {
	t.Parallel()
	rec := &recorder{out: `[{"number":3,"title":"A","body":"a","url":"https://github.com/o/r/issues/3","labels":[{"name":"ready-for-agent"}],` +
		`"assignees":[{"login":"ann"},{"login":"bob"}]},` +
		`{"number":5,"title":"B","body":"","url":"https://github.com/o/r/issues/5","labels":[],"assignees":[]}]`}
	got, err := NewGitHub(rec.run).Ready(t.Context(), "o/r", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Issue{
		{Ref: Ref{Repo: "o/r", N: 3}, Title: "A", Body: "a", URL: "https://github.com/o/r/issues/3", State: Open, Labels: []string{Label},
			Assignees: []string{"ann", "bob"}},
		{Ref: Ref{Repo: "o/r", N: 5}, Title: "B", URL: "https://github.com/o/r/issues/5", State: Open},
	}
	if !slices.EqualFunc(got, want, equal) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	wantArgs := []string{"issue", "list", "-R", "o/r", "--label", "ready-for-agent", "--state", "open", "--limit", "200",
		"--json", "number,title,body,url,labels,assignees,blockedBy,parent"}
	if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], wantArgs) {
		t.Errorf("calls %q", rec.calls)
	}
	if _, err := NewGitHub((&recorder{out: "{"}).run).Ready(t.Context(), "o/r", Filter{}); err == nil {
		t.Error("garbled list accepted")
	}
	if _, err := NewGitHub((&recorder{err: errors.New("boom")}).run).Ready(t.Context(), "o/r", Filter{}); err == nil || err.Error() != "gh: boom" {
		t.Errorf("failing list: %v", err)
	}
}

func TestReadyAssignee(t *testing.T) {
	t.Parallel()
	listed := func(ns ...string) string {
		var b strings.Builder
		for i, n := range ns {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`{"number":` + n + `,"title":"T","body":"","url":"https://github.com/o/r/issues/` + n + `","labels":[]}`)
		}
		return "[" + b.String() + "]"
	}
	// byAssignee answers each `--assignee` with its list, and keeps the args of each call.
	byAssignee := func(outs map[string]string, calls *[][]string) Runner {
		return func(_ context.Context, args ...string) ([]byte, error) {
			*calls = append(*calls, args)
			i := slices.Index(args, "--assignee")
			if i < 0 {
				t.Errorf("no --assignee in %q", args)
				return []byte("[]"), nil
			}
			return []byte(outs[args[i+1]]), nil
		}
	}
	for _, c := range []struct {
		name      string
		assignees []string
		outs      map[string]string
		calls     []string // the --assignee of each call, in order
		want      []int    // the numbers listed, in order
	}{
		{"me is @me", []string{Me}, map[string]string{"@me": listed("9", "4")}, []string{"@me"}, []int{9, 4}},
		{"a login passes through", []string{"ann"}, map[string]string{"ann": listed("2")}, []string{"ann"}, []int{2}},
		{"several merge newest first, without duplicates", []string{Me, "ann", "bob"},
			map[string]string{"@me": listed("9", "4"), "ann": listed("7", "4", "1"), "bob": "[]"},
			[]string{"@me", "ann", "bob"}, []int{9, 7, 4, 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var calls [][]string
			got, err := NewGitHub(byAssignee(c.outs, &calls)).Ready(t.Context(), "o/r", Filter{Assignees: c.assignees})
			if err != nil {
				t.Fatal(err)
			}
			var ns []int
			for _, is := range got {
				ns = append(ns, is.Ref.N)
			}
			if !slices.Equal(ns, c.want) {
				t.Errorf("listed %v, want %v", ns, c.want)
			}
			var assignees []string
			for _, args := range calls {
				want := []string{"issue", "list", "-R", "o/r", "--label", "ready-for-agent", "--state", "open", "--limit", "200",
					"--json", "number,title,body,url,labels,assignees,blockedBy,parent", "--assignee"}
				if len(args) != len(want)+1 || !slices.Equal(args[:len(want)], want) {
					t.Errorf("call %q", args)
					continue
				}
				assignees = append(assignees, args[len(want)])
			}
			if !slices.Equal(assignees, c.calls) {
				t.Errorf("--assignee %q, want %q", assignees, c.calls)
			}
		})
	}
	t.Run("a failing login fails the list", func(t *testing.T) {
		t.Parallel()
		run := func(_ context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, "bob") {
				return nil, errors.New("boom")
			}
			return []byte("[]"), nil
		}
		if _, err := NewGitHub(run).Ready(t.Context(), "o/r", Filter{Assignees: []string{"ann", "bob"}}); err == nil || err.Error() != "gh: boom" {
			t.Errorf("err %v", err)
		}
	})
}

func TestWrites(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	for _, c := range []struct {
		name string
		do   func(Tracker) error
		want []string
	}{
		{"comment", func(tr Tracker) error { return tr.Comment(t.Context(), ref, "-hi there") },
			[]string{"issue", "comment", "7", "-R", "o/r", "--body", "-hi there"}},
		{"label on", func(tr Tracker) error { return tr.SetLabel(t.Context(), ref, "ready-for-agent", true) },
			[]string{"issue", "edit", "7", "-R", "o/r", "--add-label", "ready-for-agent"}},
		{"label off", func(tr Tracker) error { return tr.SetLabel(t.Context(), ref, "ready-for-agent", false) },
			[]string{"issue", "edit", "7", "-R", "o/r", "--remove-label", "ready-for-agent"}},
		{"reopen", func(tr Tracker) error { return tr.SetState(t.Context(), ref, Open, "") },
			[]string{"issue", "reopen", "7", "-R", "o/r"}},
		{"close", func(tr Tracker) error { return tr.SetState(t.Context(), ref, Closed, "") },
			[]string{"issue", "close", "7", "-R", "o/r"}},
		{"close completed", func(tr Tracker) error { return tr.SetState(t.Context(), ref, Closed, Completed) },
			[]string{"issue", "close", "7", "-R", "o/r", "--reason", "completed"}},
		{"close not planned", func(tr Tracker) error { return tr.SetState(t.Context(), ref, Closed, NotPlanned) },
			[]string{"issue", "close", "7", "-R", "o/r", "--reason", "not planned"}},
		{"close duplicate", func(tr Tracker) error { return tr.SetState(t.Context(), ref, Closed, Duplicate) },
			[]string{"issue", "close", "7", "-R", "o/r", "--reason", "duplicate"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{}
			if err := c.do(NewGitHub(rec.run)); err != nil {
				t.Fatal(err)
			}
			if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], c.want) {
				t.Errorf("calls %q, want %q", rec.calls, c.want)
			}
		})
	}

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		rec := &recorder{}
		gh := NewGitHub(rec.run)
		if err := gh.SetState(t.Context(), ref, Merged, ""); err == nil {
			t.Error("merged accepted")
		}
		if err := gh.SetState(t.Context(), ref, Closed, "wontfix"); err == nil {
			t.Error("unknown reason accepted")
		}
		if len(rec.calls) != 0 {
			t.Errorf("ran %q", rec.calls)
		}
	})
	t.Run("gh fails", func(t *testing.T) {
		t.Parallel()
		gh := NewGitHub((&recorder{err: errors.New("boom")}).run)
		for _, err := range []error{
			gh.Comment(t.Context(), ref, "x"),
			gh.SetLabel(t.Context(), ref, "x", true),
			gh.SetState(t.Context(), ref, Open, ""),
		} {
			if err == nil || err.Error() != "gh: boom" {
				t.Errorf("err %v", err)
			}
		}
	})
}

func equal(a, b Issue) bool {
	return a.Ref == b.Ref && a.Title == b.Title && a.Body == b.Body && a.URL == b.URL && a.State == b.State &&
		a.Reason == b.Reason && a.ClosedBy == b.ClosedBy && a.PullRequest == b.PullRequest && slices.Equal(a.Labels, b.Labels) &&
		slices.Equal(a.Assignees, b.Assignees) && a.Priority == b.Priority && a.Project == b.Project &&
		slices.Equal(a.BlockedBy, b.BlockedBy) && a.Parent == b.Parent && a.SubIssues == b.SubIssues
}

func TestGitHubRefusesLinearRef(t *testing.T) {
	t.Parallel()
	ref := Ref{Workspace: "acme", Team: "ENG", N: 412}
	rec := &recorder{}
	gh := NewGitHub(rec.run)
	_, err := gh.Issue(t.Context(), ref)
	for _, err := range []error{
		err,
		gh.Comment(t.Context(), ref, "x"),
		gh.SetLabel(t.Context(), ref, "x", true),
		gh.SetState(t.Context(), ref, Open, ""),
	} {
		if err == nil || err.Error() != "gh: acme/ENG-412 is a Linear ref" {
			t.Errorf("err %v", err)
		}
	}
	if len(rec.calls) != 0 {
		t.Errorf("ran %q", rec.calls)
	}
}

func TestReadySearch(t *testing.T) {
	t.Parallel()
	base := []string{"issue", "list", "-R", "o/r", "--label", "ready-for-agent", "--state", "open", "--limit", "200",
		"--json", "number,title,body,url,labels,assignees,blockedBy,parent"}
	for _, c := range []struct {
		name   string
		filter Filter
		want   [][]string
	}{
		{"a search is wrapped, then held open", Filter{GitHub: "label:backend -label:blocked milestone:Q1"},
			[][]string{append(slices.Clone(base), "--search", "(label:backend -label:blocked milestone:Q1) is:open")}},
		{"an OR cannot escape the open state", Filter{GitHub: "is:closed OR label:bug"},
			[][]string{append(slices.Clone(base), "--search", "(is:closed OR label:bug) is:open")}},
		{"a blank search is none", Filter{GitHub: "  "}, [][]string{base}},
		{"with assignees, each run carries it", Filter{GitHub: "label:x", Assignees: []string{Me, "ann"}},
			[][]string{
				append(slices.Clone(base), "--search", "(label:x) is:open", "--assignee", "@me"),
				append(slices.Clone(base), "--search", "(label:x) is:open", "--assignee", "ann"),
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{out: "[]"}
			if _, err := NewGitHub(rec.run).Ready(t.Context(), "o/r", c.filter); err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(rec.calls, c.want, slices.Equal) {
				t.Errorf("calls %q\nwant  %q", rec.calls, c.want)
			}
		})
	}
}

func TestReadyDropsOtherRepos(t *testing.T) {
	t.Parallel()
	rec := &recorder{out: `[{"number":1,"url":"https://github.com/O/R/issues/1"},` +
		`{"number":2,"url":"https://github.com/cli/cli/issues/2"},{"number":3,"url":""}]`}
	got, err := NewGitHub(rec.run).Ready(t.Context(), "o/r", Filter{GitHub: "x) repo:cli/cli (y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref != (Ref{Repo: "o/r", N: 1}) {
		t.Errorf("Ready = %+v, want only o/r#1", got)
	}
}

func TestReadySince(t *testing.T) {
	t.Parallel()
	rec := &recorder{out: `[{"number":3,"title":"A","body":"","url":"https://github.com/o/r/issues/3","labels":[],"assignees":[],"state":"CLOSED"},` +
		`{"number":4,"title":"B","body":"","url":"https://github.com/o/r/issues/4","labels":[{"name":"ready-for-agent"}],"assignees":[],"state":"OPEN"}]`}
	since := time.Date(2026, 12, 19, 7, 55, 0, 0, time.FixedZone("x", 3600))
	got, err := NewGitHub(rec.run).Ready(t.Context(), "o/r", Filter{GitHub: "label:backend", Since: since})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].State != Closed || got[1].State != Open || got[1].Labels[0] != Label {
		t.Errorf("got %+v", got)
	}
	want := []string{"issue", "list", "-R", "o/r", "--state", "all", "--limit", "200",
		"--json", "number,title,body,url,labels,assignees,blockedBy,parent,state",
		"--search", "(label:backend) updated:>=2026-12-19T06:55:00Z"}
	if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], want) {
		t.Errorf("calls %q\nwant  %q", rec.calls, want)
	}
}

// TestReadyBlockedBy: `gh issue list` reports each issue's blockers, which Ready keeps with their
// state (recorded from gh against #307, blocked by the open #268; a closed one is kept as closed).
func TestReadyBlockedBy(t *testing.T) {
	t.Parallel()
	r := &recorder{out: `[
 {"number":308,"title":"a","url":"https://github.com/o/r/issues/308","labels":[{"name":"ready-for-agent"}],"assignees":[],"blockedBy":{"nodes":[],"totalCount":0}},
 {"number":307,"title":"b","url":"https://github.com/o/r/issues/307","labels":[{"name":"ready-for-agent"}],"assignees":[],"blockedBy":{"totalCount":2,"nodes":[
  {"id":"I_x","number":268,"state":"OPEN","title":"t","url":"https://github.com/o/r/issues/268"},
  {"id":"I_y","number":12,"state":"CLOSED","title":"t","url":"https://github.com/o/other/issues/12"}]}}
]`}
	got, err := NewGitHub(r.run).Ready(t.Context(), "o/r", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Blocked() || !got[1].Blocked() {
		t.Fatalf("got %+v, want #308 free and #307 blocked", got)
	}
	want := []Blocker{{Ref: Ref{Repo: "o/r", N: 268}, State: Open}, {Ref: Ref{Repo: "o/other", N: 12}, State: Closed}}
	if !slices.Equal(got[1].BlockedBy, want) {
		t.Errorf("blockers %+v, want %+v", got[1].BlockedBy, want)
	}
	if !slices.Contains(r.calls[0], "number,title,body,url,labels,assignees,blockedBy,parent") {
		t.Errorf("gh ran %q, want blockedBy and parent among the --json fields", r.calls[0])
	}
}

// TestReadyParent: `gh issue list` reports each issue's direct sub-issue parent (recorded from gh
// against #369 under epic #368); an issue with no parent leaves Parent zero, and no extra call runs.
func TestReadyParent(t *testing.T) {
	t.Parallel()
	r := &recorder{out: `[
 {"number":369,"title":"a","url":"https://github.com/o/r/issues/369","labels":[{"name":"ready-for-agent"}],"assignees":[],"parent":{"id":"I_x","number":368,"state":"OPEN","title":"Epic","url":"https://github.com/o/r/issues/368"}},
 {"number":370,"title":"b","url":"https://github.com/o/r/issues/370","labels":[{"name":"ready-for-agent"}],"assignees":[],"parent":{"number":12,"url":"https://github.com/o/other/issues/12"}},
 {"number":371,"title":"c","url":"https://github.com/o/r/issues/371","labels":[{"name":"ready-for-agent"}],"assignees":[],"parent":null}
]`}
	got, err := NewGitHub(r.run).Ready(t.Context(), "o/r", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Ref{{Repo: "o/r", N: 368}, {Repo: "o/other", N: 12}, {}}
	if len(got) != len(want) {
		t.Fatalf("got %d issues, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Parent != w {
			t.Errorf("issue #%d: parent = %v, want %v", got[i].Ref.N, got[i].Parent, w)
		}
	}
	if len(r.calls) != 1 {
		t.Errorf("gh ran %d times, want 1: %q", len(r.calls), r.calls)
	}
}

func TestGitHubPrivate(t *testing.T) {
	t.Parallel()
	for reply, want := range map[string]struct{ private, fails bool }{
		`{"private":true,"visibility":"internal"}`: {private: true}, `{"private":false}`: {}, `{}`: {fails: true}, `x`: {fails: true},
	} {
		gh := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
			if !slices.Equal(args, []string{"api", "repos/o/r"}) {
				t.Errorf("gh %q", args)
			}
			return []byte(reply), nil
		})
		if got, err := (Router{GitHub: gh}).Private(t.Context(), "o/r"); got != want.private || (err != nil) != want.fails {
			t.Errorf("%s: %v, %v", reply, got, err)
		}
	}
	// It is asked as the identity of the repository's project: another login may not see that it is there.
	as := NewGitHubAs(func(project string) (string, Runner) {
		return "work", func(context.Context, ...string) ([]byte, error) {
			return []byte(`{"private":` + strconv.FormatBool(project == "o/r") + `}`), nil
		}
	})
	if got, err := as.Private(t.Context(), "o/r"); err != nil || !got {
		t.Errorf("as an identity: %v, %v", got, err)
	}
	if _, err := (Router{}).Private(t.Context(), "o/r"); err == nil {
		t.Error("no gh, and the repository is private")
	}
}
