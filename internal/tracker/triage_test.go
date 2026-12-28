package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
)

func TestCheckLabel(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"no-batch", "no-stages", "from-agent", "single", "tier:design"} {
		if err := CheckLabel(ok); err != nil {
			t.Errorf("CheckLabel(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", " no-batch", "no-batch ", "a,b", "a\nb", "ready-for-agent", "Needs-Triage", "WONTFIX"} {
		if err := CheckLabel(bad); err == nil {
			t.Errorf("CheckLabel(%q) = nil, want error", bad)
		}
	}
}

func TestNeedsTriage(t *testing.T) {
	t.Parallel()
	at := func(m int) time.Time { return time.Date(2026, 12, 1, 0, m, 0, 0, time.UTC) }
	disclaimer := TriageDisclaimer + "\n\nWhat is the repro?"
	for _, c := range []struct {
		name string
		is   Issue
		want bool
	}{
		{"no label", Issue{State: Open}, true},
		{"an unrelated label only", Issue{State: Open, Labels: []string{"bug"}}, true},
		{"needs-triage", Issue{State: Open, Labels: []string{"bug", "needs-triage"}}, true},
		{"needs-triage, any case", Issue{State: Open, Labels: []string{"Needs-Triage"}}, true},
		{"an unlabelled epic parent", Issue{State: Open, SubIssues: 2}, false},
		{"an epic parent with an unrelated label only", Issue{State: Open, SubIssues: 2, Labels: []string{"bug"}}, false},
		{"an epic parent labelled needs-triage", Issue{State: Open, SubIssues: 2, Labels: []string{"needs-triage"}}, true},
		{"an epic parent labelled needs-info, the reporter replied", Issue{State: Open, SubIssues: 2, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "ann", Text: "more"}}}, true},
		{"ready-for-agent", Issue{State: Open, Labels: []string{"ready-for-agent"}}, false},
		{"ready-for-human", Issue{State: Open, Labels: []string{"bug", "ready-for-human"}}, false},
		{"wontfix", Issue{State: Open, Labels: []string{"wontfix"}}, false},
		{"closed and unlabelled", Issue{State: Closed}, false},
		{"merged", Issue{State: Merged}, false},
		{"a Linear triage state", Issue{State: Open, StateType: "triage", Labels: []string{"ready-for-agent"}}, true},
		{"a Linear started state", Issue{State: Open, StateType: "started", Labels: []string{"ready-for-agent"}}, false},
		{"needs-info with no comment", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"}}, false},
		{"needs-info, the reporter replied with no triage comment", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "ann", Text: "more", At: at(1)}}}, true},
		{"needs-info, only the agent commented", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "me", Text: disclaimer, At: at(1)}}}, false},
		{"needs-info, the reporter replied after the triage comment", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "me", Text: disclaimer, At: at(1)}, {Author: "ANN", Text: "repro: x", At: at(2)}}}, true},
		{"needs-info, the reporter replied before the triage comment", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "ann", Text: "hi", At: at(1)}, {Author: "me", Text: disclaimer, At: at(2)}}}, false},
		{"needs-info, a second triage comment answers the reply", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "me", Text: disclaimer}, {Author: "ann", Text: "x"}, {Author: "me", Text: disclaimer}}}, false},
		{"needs-info, someone else replied", Issue{State: Open, Author: "ann", Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "me", Text: disclaimer}, {Author: "bob", Text: "me too"}}}, false},
		{"needs-info with no author, as a private task", Issue{State: Open, Labels: []string{"needs-info"},
			Comments: []Comment{{Author: "", Text: "x"}}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := NeedsTriage(c.is); got != c.want {
				t.Errorf("NeedsTriage = %v, want %v", got, c.want)
			}
		})
	}
}

// ghTriage answers Triage's `gh api repos/<project>` with has_issues: true, and each `gh issue
// list` of Triage: the search's by unlabelled, the --label one's by info.
func ghTriage(unlabelled, info string, calls *[][]string) Runner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		*calls = append(*calls, args)
		if len(args) >= 1 && args[0] == "api" {
			return []byte(`{"has_issues":true}`), nil
		}
		if slices.Contains(args, "--label") {
			return []byte(info), nil
		}
		return []byte(unlabelled), nil
	}
}

func TestGitHubTriage(t *testing.T) {
	t.Parallel()
	unlabelled := `[
 {"number":1,"title":"plain","body":"","url":"https://github.com/o/r/issues/1","labels":[],"author":{"login":"ann"},"comments":[]},
 {"number":2,"title":"triage","body":"","url":"https://github.com/o/r/issues/2","labels":[{"name":"needs-triage"}],"author":{"login":"ann"},"comments":[]},
 {"number":3,"title":"elsewhere","body":"","url":"https://github.com/o/other/issues/3","labels":[],"author":{"login":"ann"},"comments":[]},
 {"number":6,"title":"epic","body":"","url":"https://github.com/o/r/issues/6","labels":[],"author":{"login":"ann"},"comments":[],"subIssuesSummary":{"total":2}},
 {"number":7,"title":"epic to triage","body":"","url":"https://github.com/o/r/issues/7","labels":[{"name":"needs-triage"}],"author":{"login":"ann"},"comments":[],"subIssuesSummary":{"total":2}}
]`
	info := `[
 {"number":4,"title":"replied","body":"","url":"https://github.com/o/r/issues/4","labels":[{"name":"needs-info"}],"author":{"login":"ann"},
  "comments":[{"author":{"login":"bot"},"body":"> *This was generated by AI during triage.*\n\nrepro?","createdAt":"2026-12-01T00:01:00Z"},
              {"author":{"login":"ann"},"body":"here","createdAt":"2026-12-01T00:02:00Z"}]},
 {"number":5,"title":"waiting","body":"","url":"https://github.com/o/r/issues/5","labels":[{"name":"needs-info"}],"author":{"login":"ann"},
  "comments":[{"author":{"login":"bot"},"body":"> *This was generated by AI during triage.*\n\nrepro?","createdAt":"2026-12-01T00:01:00Z"}]}
]`
	var calls [][]string
	got, err := NewGitHub(ghTriage(unlabelled, info, &calls)).Triage(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	var nums []int
	for _, is := range got {
		nums = append(nums, is.Ref.N)
		if is.Ref.Repo != "o/r" || is.State != Open {
			t.Errorf("issue %+v", is)
		}
	}
	if !slices.Equal(nums, []int{1, 2, 7, 4}) {
		t.Errorf("listed %v, want the unlabelled, the needs-triage and the replied needs-info, not another repo's, the unlabelled epic parent or the waiting one", nums)
	}
	if last := got[3]; last.Author != "ann" || len(last.Comments) != 2 || last.Comments[1].Author != "ann" ||
		last.Comments[1].At.IsZero() || !strings.HasPrefix(last.Comments[0].Text, TriageDisclaimer) {
		t.Errorf("needs-info issue %+v", last)
	}
	if got[0].Author != "" || got[0].Comments != nil {
		t.Errorf("an issue not labelled needs-info carries %+v", got[0])
	}
	json := "number,title,body,url,labels,author,comments,subIssuesSummary"
	want := [][]string{
		{"api", "repos/o/r"},
		{"issue", "list", "-R", "o/r", "--state", "open", "--limit", "200", "--json", json, "--search",
			"-label:ready-for-agent -label:ready-for-human -label:needs-info -label:wontfix"},
		{"issue", "list", "-R", "o/r", "--state", "open", "--limit", "200", "--json", json, "--label", "needs-info"},
	}
	if !slices.EqualFunc(calls, want, slices.Equal) {
		t.Errorf("calls %q\nwant %q", calls, want)
	}
	if _, err := NewGitHub((&recorder{out: "{"}).run).Triage(t.Context(), "o/r"); err == nil {
		t.Error("garbled repo accepted")
	}
	if _, err := NewGitHub((&recorder{out: "{}"}).run).Triage(t.Context(), "o/r"); err == nil {
		t.Error("repo with no has_issues accepted")
	}
	if _, err := NewGitHub((&recorder{err: errors.New("boom")}).run).Triage(t.Context(), "o/r"); err == nil || err.Error() != "gh: boom" {
		t.Errorf("failing repo check: %v", err)
	}
	enabledRepo := func(listOut string, listErr error) Runner {
		return func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) >= 1 && args[0] == "api" {
				return []byte(`{"has_issues":true}`), nil
			}
			return []byte(listOut), listErr
		}
	}
	if _, err := NewGitHub(enabledRepo("{", nil)).Triage(t.Context(), "o/r"); err == nil {
		t.Error("garbled list accepted")
	}
	if _, err := NewGitHub(enabledRepo("", errors.New("boom"))).Triage(t.Context(), "o/r"); err == nil || err.Error() != "gh: boom" {
		t.Errorf("failing list: %v", err)
	}
}

// TestGitHubTriageIssuesDisabled: a repo with has_issues: false has no triage candidates and
// never runs `gh issue list`; behind a ghcache, a second Triage is a 304.
func TestGitHubTriageIssuesDisabled(t *testing.T) {
	t.Parallel()
	fake := ghcachetest.New()
	fake.Set("repos/o/r", `W/"r1"`, `{"has_issues":false}`)
	g := NewGitHub(ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(fake.Run))

	for range 2 {
		got, err := g.Triage(t.Context(), "o/r")
		if err != nil {
			t.Fatalf("Triage: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("got %+v, want none", got)
		}
	}
	if full, nm := fake.Answers(); full != 1 || nm != 1 {
		t.Errorf("full %d, not modified %d; want 1 and 1", full, nm)
	}
	for _, call := range fake.Calls() {
		if len(call) == 0 || call[0] != "api" {
			t.Errorf("unexpected non-api call %q", call)
		}
	}
}

func TestBeadworkTriage(t *testing.T) {
	t.Parallel()
	list := `[
 {"id":"bw-0001","title":"bare","status":"open","labels":null},
 {"id":"bw-0002","title":"triage","status":"open","labels":["needs-triage","bug"]},
 {"id":"bw-0003","title":"ready","status":"open","labels":["ready-for-agent"]},
 {"id":"bw-0004","title":"human","status":"open","labels":["ready-for-human"]},
 {"id":"bw-0005","title":"closed","status":"closed","labels":["needs-triage"]},
 {"id":"bw-0006","title":"working","status":"in_progress","labels":[]},
 {"id":"bw-0007","title":"info","status":"open","labels":["needs-info"],"comments":[{"text":"x","author":"bob"}]},
 {"id":"bw-0008","title":"bug","status":"open","labels":["bug"],"comments":[{"text":"x","author":"bob"}]}
]`
	f := &fakeBW{replies: map[string]string{"list": list}}
	got, err := f.tracker().Triage(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, is := range got {
		ids = append(ids, is.Ref.Task)
		if is.Author != "" || is.Comments != nil || is.Ref.Repo != "o/r" {
			t.Errorf("issue %+v", is)
		}
	}
	if !slices.Equal(ids, []string{"bw-0001", "bw-0002", "bw-0008"}) {
		t.Errorf("listed %v: by labels alone, open tasks only", ids)
	}
	if len(f.calls) != 1 || f.calls[0].dir != "/checkouts/o/r" || !slices.Equal(f.calls[0].args, []string{"list", "--json", "--limit", "0"}) {
		t.Errorf("calls %+v", f.calls)
	}
	if got, err := (&fakeBW{replies: map[string]string{"list": "null"}}).tracker().Triage(t.Context(), "o/r"); err != nil || len(got) != 0 {
		t.Errorf("no tasks: %v, %v", got, err)
	}
	if _, err := f.tracker().Triage(t.Context(), "nope"); err == nil {
		t.Error("a project that is no owner/repo accepted")
	}
	if _, err := (&fakeBW{err: errors.New("boom")}).tracker().Triage(t.Context(), "o/r"); err == nil {
		t.Error("failing bw accepted")
	}
}

func TestLinearTriage(t *testing.T) {
	t.Parallel()
	triage := `{"data":{"issues":{"nodes":[
 {"number":1,"title":"in triage","url":"u1","state":{"type":"triage"},"labels":{"nodes":[{"name":"ready-for-agent"}]}},
 {"number":2,"title":"bare","url":"u2","state":{"type":"backlog"},"labels":{"nodes":[]}},
 {"number":3,"title":"labelled","url":"u3","state":{"type":"unstarted"},"labels":{"nodes":[{"name":"Ready-For-Agent"}]}},
 {"number":4,"title":"needs-triage","url":"u4","state":{"type":"unstarted"},"labels":{"nodes":[{"name":"needs-triage"}]}}
]}}}`
	info := `{"data":{"issues":{"nodes":[
 {"number":1,"title":"in triage","url":"u1","state":{"type":"triage"},"creator":{"displayName":"ann"},"labels":{"nodes":[{"name":"needs-info"}]},"comments":{"nodes":[]}},
 {"number":5,"title":"replied","url":"u5","state":{"type":"unstarted"},"creator":{"displayName":"ann"},"labels":{"nodes":[{"name":"needs-info"}]},
  "comments":{"nodes":[
   {"body":"thanks","createdAt":"2026-12-01T00:03:00Z","user":{"displayName":"ann"}},
   {"body":"> *This was generated by AI during triage.*\n\nrepro?","createdAt":"2026-12-01T00:01:00Z","user":{"displayName":"bot"}}]}},
 {"number":6,"title":"waiting","url":"u6","state":{"type":"unstarted"},"creator":{"displayName":"ann"},"labels":{"nodes":[{"name":"needs-info"}]},
  "comments":{"nodes":[{"body":"> *This was generated by AI during triage.*\n\nrepro?","createdAt":"2026-12-01T00:01:00Z","user":null}]}}
]}}}`
	l, f := newLinear(t, map[string]string{"Triage": triage, "NeedsInfo": info})
	got, err := l.Triage(t.Context(), "acme/ENG")
	if err != nil {
		t.Fatal(err)
	}
	var nums []int
	for _, is := range got {
		nums = append(nums, is.Ref.N)
		if is.Ref.Workspace != "acme" || is.Ref.Team != "ENG" || is.State != Open {
			t.Errorf("issue %+v", is)
		}
	}
	if !slices.Equal(nums, []int{1, 2, 4, 5}) {
		t.Errorf("listed %v, want the triage-state one once, the bare, the needs-triage and the replied needs-info", nums)
	}
	if r := got[3]; r.Author != "ann" || len(r.Comments) != 2 || r.Comments[0].Author != "bot" || r.Comments[1].Text != "thanks" {
		t.Errorf("replied issue %+v: comments are oldest first", r)
	}
	reqs := f.requests()
	if len(reqs) != 2 || reqs[0].OperationName != "Triage" || reqs[1].OperationName != "NeedsInfo" {
		t.Fatalf("requests %+v", reqs)
	}
	for _, r := range reqs {
		flt, _ := r.Variables["filter"].(map[string]any)
		team, _ := flt["team"].(map[string]any)["key"].(map[string]any)
		if team["eq"] != "ENG" {
			t.Errorf("%s filter %v: not narrowed to the team", r.OperationName, flt)
		}
		if _, ok := flt["state"]; !ok {
			t.Errorf("%s filter %v: closed issues are not excluded", r.OperationName, flt)
		}
	}
	if _, ok := reqs[0].Variables["filter"].(map[string]any)["or"]; !ok {
		t.Errorf("the first filter is %v, want its or of candidates", reqs[0].Variables["filter"])
	}
	if _, err := l.Triage(t.Context(), "ENG"); err == nil {
		t.Error("a project that is no team accepted")
	}
	l, _ = linearStatus(t, 500, map[string]string{"Triage": `{"errors":[{"message":"boom"}]}`})
	if _, err := l.Triage(t.Context(), "acme/ENG"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failing query: %v", err)
	}
}
