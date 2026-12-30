package tracker

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestGitHubTriager(t *testing.T) {
	t.Parallel()
	gh := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
		endpoint := args[len(args)-1]
		switch {
		case endpoint == "user":
			return []byte(`{"login":"ann"}`), nil
		case endpoint == "repos/o/r":
			return []byte(`{"has_issues":true}`), nil
		case strings.HasPrefix(endpoint, "repos/o/r/issues?"):
			// Two pages, as gh --paginate may print them.
			return []byte(`[{"number":1,"title":"a","user":{"login":"bob"},"labels":[],"sub_issues_summary":{"total":2}},
 {"number":2,"user":{"login":"ann"},"labels":[{"name":"ready-for-agent"}]},
 {"number":3,"user":{"login":"ann"},"labels":[],"pull_request":{}}]
[{"number":4,"user":{"login":"ann"},"labels":[{"name":"needs-info"}]},{"number":5,"labels":[{"name":"wontfix"}]}]`), nil
		case strings.HasPrefix(endpoint, "repos/o/r/issues/1/comments"):
			return []byte(`[{"user":{"login":"bob"},"body":"hi","html_url":"u","created_at":"2026-12-01T00:00:00Z"}]`), nil
		}
		t.Errorf("unexpected gh %q", args)
		return nil, nil
	})
	if login, err := gh.Login(t.Context(), "o/r"); err != nil || login != "ann" {
		t.Fatalf("login %q, %v", login, err)
	}
	issues, err := gh.TriageCandidates(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	var ns []int
	for _, is := range issues {
		ns = append(ns, is.Ref.N)
	}
	if !slices.Equal(ns, []int{1, 4}) || issues[0].Author != "bob" || issues[0].SubIssues != 2 {
		t.Errorf("candidates %+v", issues)
	}
	cs, err := gh.Comments(t.Context(), Ref{Repo: "o/r", N: 1})
	if err != nil || len(cs) != 1 || cs[0].Author != "bob" || cs[0].Text != "hi" || cs[0].URL != "u" || cs[0].At.IsZero() {
		t.Errorf("comments %+v, %v", cs, err)
	}
}
