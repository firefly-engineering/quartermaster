package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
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
	rec := &recorder{out: `[{"number":3,"title":"A","body":"a","url":"https://github.com/o/r/issues/3","labels":[{"name":"ready-for-agent"}]},` +
		`{"number":5,"title":"B","body":"","url":"https://github.com/o/r/issues/5","labels":[]}]`}
	got, err := NewGitHub(rec.run).Ready(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	want := []Issue{
		{Ref: Ref{Repo: "o/r", N: 3}, Title: "A", Body: "a", URL: "https://github.com/o/r/issues/3", State: Open, Labels: []string{Label}},
		{Ref: Ref{Repo: "o/r", N: 5}, Title: "B", URL: "https://github.com/o/r/issues/5", State: Open},
	}
	if !slices.EqualFunc(got, want, equal) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	wantArgs := []string{"issue", "list", "-R", "o/r", "--label", "ready-for-agent", "--state", "open", "--limit", "200",
		"--json", "number,title,body,url,labels"}
	if len(rec.calls) != 1 || !slices.Equal(rec.calls[0], wantArgs) {
		t.Errorf("calls %q", rec.calls)
	}
	if _, err := NewGitHub((&recorder{out: "{"}).run).Ready(t.Context(), "o/r"); err == nil {
		t.Error("garbled list accepted")
	}
	if _, err := NewGitHub((&recorder{err: errors.New("boom")}).run).Ready(t.Context(), "o/r"); err == nil || err.Error() != "gh: boom" {
		t.Errorf("failing list: %v", err)
	}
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
		a.Reason == b.Reason && a.ClosedBy == b.ClosedBy && a.PullRequest == b.PullRequest && slices.Equal(a.Labels, b.Labels)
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
