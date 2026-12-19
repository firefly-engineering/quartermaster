package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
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

func graphql(typename, state, reason, closer string) string {
	nodes := "[]"
	if closer != "" {
		nodes = `[{"closer":{"url":"` + closer + `"}}]`
	}
	r := "null"
	if reason != "" {
		r = `"` + reason + `"`
	}
	return `{"data":{"repository":{"issueOrPullRequest":{"__typename":"` + typename + `","title":"T","body":"B","state":"` +
		state + `","stateReason":` + r + `,"url":"https://github.com/o/r/issues/7","labels":{"nodes":[{"name":"ready-for-agent"},{"name":"bug"}]},` +
		`"timelineItems":{"nodes":` + nodes + `}}}}}`
}

func TestIssue(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	for _, c := range []struct {
		name, out string
		want      Issue
	}{
		{"open", graphql("Issue", "OPEN", "", ""), Issue{State: Open}},
		{"closed by a PR", graphql("Issue", "CLOSED", "COMPLETED", "https://github.com/o/r/pull/9"),
			Issue{State: Closed, Reason: Completed, ClosedBy: "https://github.com/o/r/pull/9"}},
		{"closed, nothing recorded", graphql("Issue", "CLOSED", "NOT_PLANNED", ""), Issue{State: Closed, Reason: NotPlanned}},
		{"closed with no reason", graphql("Issue", "CLOSED", "", ""), Issue{State: Closed}},
		{"duplicate", graphql("Issue", "CLOSED", "DUPLICATE", ""), Issue{State: Closed, Reason: Duplicate}},
		{"open PR", graphql("PullRequest", "OPEN", "", ""), Issue{State: Open, PullRequest: true}},
		{"merged PR", graphql("PullRequest", "MERGED", "", ""), Issue{State: Merged, PullRequest: true}},
		{"closed PR", graphql("PullRequest", "CLOSED", "", ""), Issue{State: Closed, PullRequest: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{out: c.out}
			got, err := NewGitHub(rec.run).Issue(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			c.want.Ref, c.want.Title, c.want.Body, c.want.URL = ref, "T", "B", "https://github.com/o/r/issues/7"
			c.want.Labels = []string{"ready-for-agent", "bug"}
			if !equal(got, c.want) {
				t.Errorf("got %+v\nwant %+v", got, c.want)
			}
			want := []string{"api", "graphql", "-f", "query=" + query, "-f", "owner=o", "-f", "name=r", "-F", "number=7"}
			if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], want) {
				t.Errorf("calls %q", rec.calls)
			}
		})
	}
}

func TestIssueErrors(t *testing.T) {
	t.Parallel()
	ref := Ref{Repo: "o/r", N: 7}
	ctx := t.Context()

	_, err := NewGitHub((&recorder{out: `{"data":{"repository":{"issueOrPullRequest":null}}}`}).run).Issue(ctx, ref)
	if !errors.Is(err, ErrNotFound) || err.Error() != "o/r#7 is not on GitHub: not found" {
		t.Errorf("missing: %v", err)
	}
	_, err = NewGitHub((&recorder{err: errors.New("gh api graphql: HTTP 502")}).run).Issue(ctx, ref)
	if err == nil || err.Error() != "gh: gh api graphql: HTTP 502" {
		t.Errorf("failing: %v", err)
	}
	_, err = NewGitHub((&recorder{out: "not json"}).run).Issue(ctx, ref)
	if err == nil || !strings.HasPrefix(err.Error(), "gh: o/r#7: ") {
		t.Errorf("garbled: %v", err)
	}
	_, err = NewGitHub((&recorder{out: graphql("Issue", "MERGED", "", "")}).run).Issue(ctx, ref)
	if err == nil || err.Error() != "gh: o/r#7 is Issue MERGED" {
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
		"--json", "number,title,body,url,labels,assignees"}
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
					"--json", "number,title,body,url,labels,assignees", "--assignee"}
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
		slices.Equal(a.Assignees, b.Assignees) && a.Priority == b.Priority && a.Project == b.Project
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
		"--json", "number,title,body,url,labels,assignees"}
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
		"--json", "number,title,body,url,labels,assignees,state",
		"--search", "(label:backend) updated:>=2026-12-19T06:55:00Z"}
	if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], want) {
		t.Errorf("calls %q\nwant  %q", rec.calls, want)
	}
}
