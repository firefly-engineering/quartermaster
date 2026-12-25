package tracker

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
)

const searchOut = `{"total_count":5,"items":[
 {"number":1,"title":"a","body":"ba","html_url":"https://github.com/acme/web/issues/1","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[{"login":"bob"}],"repository_url":"https://api.github.com/repos/acme/web","parent_issue_url":"https://api.github.com/repos/acme/web/issues/10","issue_dependencies_summary":{"blocked_by":0,"total_blocked_by":0}},
 {"number":2,"title":"b","body":"","html_url":"https://github.com/acme/api/issues/2","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository_url":"https://api.github.com/repos/acme/api","parent_issue_url":null,"issue_dependencies_summary":{"blocked_by":0,"total_blocked_by":0}},
 {"number":3,"title":"c","html_url":"https://github.com/other/x/issues/3","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/other/x"},
 {"number":4,"title":"d","html_url":"https://github.com/acme/web/issues/4","state":"open","labels":[{"name":"bug"}],"repository_url":"https://api.github.com/repos/acme/web"},
 {"number":5,"title":"pr","html_url":"https://github.com/acme/web/pull/5","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web","pull_request":{"url":"https://api.github.com/repos/acme/web/pulls/5"}}
]}`

// ownerGH is a gh that answers the REST owner search with search, `api user` with "bob\n", and
// a REST read of an issue's blockers from deps by `repo#N` (`[]` when absent), and keeps every
// call.
type ownerGH struct {
	search string
	deps   map[string]string
	calls  [][]string
}

func (o *ownerGH) run(_ context.Context, args ...string) ([]byte, error) {
	o.calls = append(o.calls, args)
	switch {
	case args[0] == "api" && strings.HasSuffix(args[1], "/dependencies/blocked_by"):
		key := strings.TrimSuffix(strings.TrimPrefix(args[1], "repos/"), "/dependencies/blocked_by")
		repo, n, _ := strings.Cut(key, "/issues/")
		if d, ok := o.deps[repo+"#"+n]; ok {
			return []byte(d), nil
		}
		return []byte("[]"), nil
	case args[0] == "api" && args[1] == "user":
		return []byte("bob\n"), nil
	case args[0] == "api" && len(args) == 3 && args[1] == "--paginate" && strings.HasPrefix(args[2], "search/issues?"):
		return []byte(o.search), nil
	}
	return nil, errors.New("unexpected " + strings.Join(args, " "))
}

// searchQuery returns the decoded `q` parameter of a `gh api --paginate search/issues?...` call.
func searchQuery(t *testing.T, args []string) string {
	t.Helper()
	if len(args) != 3 || args[0] != "api" || args[1] != "--paginate" {
		t.Fatalf("call %q, want api --paginate <endpoint>", args)
	}
	u, err := url.Parse(args[2])
	if err != nil {
		t.Fatalf("parse endpoint %q: %v", args[2], err)
	}
	if u.Path != "search/issues" || u.Query().Get("advanced_search") != "true" || u.Query().Get("per_page") != "100" {
		t.Errorf("endpoint %q, want search/issues?advanced_search=true&per_page=100&q=...", args[2])
	}
	return u.Query().Get("q")
}

// TestReadyInOwnerParent: the owner search reads each issue's direct sub-issue parent from
// parent_issue_url (recorded from `gh api 'search/issues?advanced_search=true&...'` against
// #369 under epic #368: same-repo, cross-repo, or absent), with no extra GitHub call per issue.
func TestReadyInOwnerParent(t *testing.T) {
	t.Parallel()
	r := &ownerGH{search: `{"total_count":3,"items":[
 {"number":369,"title":"a","html_url":"https://github.com/acme/web/issues/369","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web","parent_issue_url":"https://api.github.com/repos/acme/web/issues/368"},
 {"number":370,"title":"b","html_url":"https://github.com/acme/web/issues/370","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web","parent_issue_url":"https://api.github.com/repos/acme/meta/issues/12"},
 {"number":371,"title":"c","html_url":"https://github.com/acme/api/issues/371","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/api","parent_issue_url":null}
]}`}
	got, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Ref{{Repo: "acme/web", N: 368}, {Repo: "acme/meta", N: 12}, {}}
	if len(got) != len(want) {
		t.Fatalf("got %d issues, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Parent != w {
			t.Errorf("issue %s: parent = %v, want %v", got[i].Ref, got[i].Parent, w)
		}
	}
	if len(r.calls) != 1 {
		t.Errorf("gh ran %d times, want 1 search call only: %q", len(r.calls), r.calls)
	}
}

// TestReadyInOwnerCacheAndPagination: ReadyInOwner runs through ghcache (a cached single page
// answers 304 on the second read) and decodes multi-page paginated search answers.
func TestReadyInOwnerCacheAndPagination(t *testing.T) {
	t.Parallel()
	endpoint := "search/issues?advanced_search=true&per_page=100&q=" +
		url.QueryEscape("user:acme type:issue archived:false label:ready-for-agent state:open")
	page1 := `{"total_count":2,"items":[{"number":1,"title":"a","html_url":"https://github.com/acme/web/issues/1","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web","parent_issue_url":"https://api.github.com/repos/acme/web/issues/10"}]}`
	page2 := `{"total_count":2,"items":[{"number":2,"title":"b","html_url":"https://github.com/acme/api/issues/2","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/api"}]}`

	fake := ghcachetest.New()
	fake.Set(endpoint, `W/"e1"`, page1)
	g := NewGitHub(ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(fake.Run))
	first, err := g.ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(first, second, equal) || len(second) != 1 || second[0].Parent != (Ref{Repo: "acme/web", N: 10}) {
		t.Errorf("first %+v, second %+v", first, second)
	}
	if full, nm := fake.Answers(); full != 1 || nm != 1 {
		t.Errorf("full %d, not modified %d; want 1 and 1", full, nm)
	}

	// Multiple pages decode into one slice.
	multi := ghcachetest.New()
	multi.Set(endpoint, "", page1, page2)
	got, err := NewGitHub(ghcache.Open(t.TempDir(), ghcache.DefaultMaxAge, nil).Wrap(multi.Run)).
		ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Ref != (Ref{Repo: "acme/web", N: 1}) || got[0].Parent != (Ref{Repo: "acme/web", N: 10}) ||
		got[1].Ref != (Ref{Repo: "acme/api", N: 2}) || got[1].Parent != (Ref{}) {
		t.Errorf("multi-page got %+v", got)
	}
}

// TestReadyInOwnerBlocked: the owner search lists a blocked issue, with its blockers read through
// REST: only the issues with issue_dependencies_summary.blocked_by > 0 (recorded from live
// `gh api 'search/issues?advanced_search=true&...'` against #372/#373) cost a blockers read, and
// a closed blocker is kept as closed.
func TestReadyInOwnerBlocked(t *testing.T) {
	t.Parallel()
	o := &ownerGH{
		search: `{"total_count":2,"items":[
 {"number":1,"title":"a","html_url":"https://github.com/acme/web/issues/1","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web","issue_dependencies_summary":{"blocked_by":0,"total_blocked_by":1}},
 {"number":2,"title":"b","html_url":"https://github.com/acme/api/issues/2","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/api","issue_dependencies_summary":{"blocked_by":1,"total_blocked_by":2}}
]}`,
		deps: map[string]string{"acme/api#2": `[` +
			`{"number":9,"state":"open","html_url":"https://github.com/acme/web/issues/9"},` +
			`{"number":8,"state":"closed","html_url":"https://github.com/acme/web/issues/8"}]`},
	}
	got, err := NewGitHub(o.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[0].BlockedBy) != 0 {
		t.Fatalf("got %+v, want the unblocked acme/web#1, then acme/api#2", got)
	}
	want := []Blocker{{Ref: Ref{Repo: "acme/web", N: 9}, State: Open}, {Ref: Ref{Repo: "acme/web", N: 8}, State: Closed}}
	if !slices.Equal(got[1].BlockedBy, want) || !got[1].Blocked() {
		t.Errorf("blockers %+v, want %+v", got[1].BlockedBy, want)
	}
	if n := len(o.calls); n != 2 {
		t.Errorf("gh ran %d times, want the search and one blockers read: %v", n, o.calls)
	}
}

// TestIssueBlocked: only an open blocker blocks.
func TestIssueBlocked(t *testing.T) {
	t.Parallel()
	closed := Blocker{Ref: Ref{Repo: "o/r", N: 1}, State: Closed}
	open := Blocker{Ref: Ref{Repo: "o/r", N: 2}, State: Open}
	for name, c := range map[string]struct {
		by   []Blocker
		want bool
	}{"none": {nil, false}, "closed": {[]Blocker{closed}, false}, "open": {[]Blocker{open}, true}, "both": {[]Blocker{closed, open}, true}} {
		if got := (Issue{BlockedBy: c.by}).Blocked(); got != c.want {
			t.Errorf("%s: Blocked() = %v, want %v", name, got, c.want)
		}
	}
}

func TestReadyInOwner(t *testing.T) {
	t.Parallel()
	r := &ownerGH{search: searchOut}
	got, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Filter: Filter{GitHub: "label:backend"}})
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, is := range got {
		refs = append(refs, is.Ref.String())
	}
	if want := []string{"acme/web#1", "acme/api#2"}; !slices.Equal(refs, want) {
		t.Errorf("refs = %v, want %v (other owner, unlabelled and PR dropped)", refs, want)
	}
	if len(r.calls) != 1 {
		t.Fatalf("gh ran %d times, want 1 search: %v", len(r.calls), r.calls)
	}
	q := searchQuery(t, r.calls[0])
	wantQ := "user:acme type:issue archived:false label:ready-for-agent state:open (label:backend) is:open"
	if q != wantQ {
		t.Errorf("q = %q, want %q", q, wantQ)
	}
	if got[0].Assignees[0] != "bob" || got[0].Parent != (Ref{Repo: "acme/web", N: 10}) || got[1].Parent != (Ref{}) {
		t.Errorf("got = %+v", got)
	}
}

func TestReadyInOwnerAssignees(t *testing.T) {
	t.Parallel()
	r := &ownerGH{search: searchOut}
	_, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Filter: Filter{Assignees: []string{Me}}})
	if err != nil {
		t.Fatal(err)
	}
	if q := searchQuery(t, r.calls[0]); !strings.Contains(q, "assignee:@me") {
		t.Errorf("one assignee: q = %q, want assignee:@me", q)
	}
	// Several: one search, filtered on the results; Me read with gh api user.
	r2 := &ownerGH{search: searchOut}
	got, err := NewGitHub(r2.run).ReadyInOwner(t.Context(),
		OwnerReadyQuery{Owner: "acme", Filter: Filter{Assignees: []string{Me, "carol"}}})
	if err != nil || len(got) != 1 || got[0].Ref.N != 1 || len(r2.calls) != 2 {
		t.Fatalf("several assignees: %+v, %v, calls %q", got, err, r2.calls)
	}
	if q := searchQuery(t, r2.calls[1]); strings.Contains(q, "assignee:") {
		t.Errorf("several assignees must not go to the search: %q", q)
	}
}

func TestReadyInOwnerErrors(t *testing.T) {
	t.Parallel()
	full := `{"total_count":1000,"items":[{"repository_url":"https://api.github.com/repos/o/r"}]}`
	for _, c := range []struct{ name, out, want string }{
		{"bad json", "nope", "parse gh's answer"},
		{"empty reply", "", "parse gh's answer"},
		{"cut short", full, "more than one search reads"},
	} {
		r := &recorder{out: c.out}
		_, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := NewGitHub(nil).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o"}); err == nil {
		t.Error("no gh: want an error")
	}
	if _, err := NewGitHub((&recorder{}).run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o/x"}); err == nil {
		t.Error("bad owner: want an error")
	}
}

// TestReadyInOwnerSince: a changes search asks for every state and label, narrowed by the update
// time, and keeps the unlabelled and closed issues it returns, with their State and Parent.
func TestReadyInOwnerSince(t *testing.T) {
	t.Parallel()
	r := &ownerGH{search: `{"total_count":2,"items":[
 {"number":1,"html_url":"https://github.com/acme/web/issues/1","labels":[],"assignees":[],"state":"closed","repository_url":"https://api.github.com/repos/acme/web","issue_dependencies_summary":{"blocked_by":1}},
 {"number":2,"html_url":"https://github.com/acme/api/issues/2","labels":[{"name":"ready-for-agent"}],"assignees":[],"state":"open","repository_url":"https://api.github.com/repos/acme/api","parent_issue_url":"https://api.github.com/repos/acme/api/issues/9"}
]}`}
	since := time.Date(2026, 12, 19, 7, 55, 0, 0, time.FixedZone("x", 3600))
	got, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Filter: Filter{GitHub: "label:backend"}, Since: since})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].State != Closed || len(got[0].Labels) != 0 || got[1].State != Open ||
		got[1].Parent != (Ref{Repo: "acme/api", N: 9}) {
		t.Errorf("got %+v, want the closed unlabelled issue and the open one with parent", got)
	}
	if len(r.calls) != 1 {
		t.Fatalf("calls %q, want 1 search (closed issue must not trigger blockers read)", r.calls)
	}
	q := searchQuery(t, r.calls[0])
	wantQ := "user:acme type:issue archived:false (label:backend) updated:>=2026-12-19T06:55:00Z"
	if q != wantQ {
		t.Errorf("q = %q, want %q", q, wantQ)
	}
}

// TestChangesListThatFillsItsLimitIsTruncated: a changes listing at its limit wraps ErrTruncated,
// for GitHub.Ready (readyLimit) and the owner search (ownerSearchLimit); a full listing does not.
func TestChangesListThatFillsItsLimitIsTruncated(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	const row = `{"number":1,"url":"https://github.com/o/r/issues/1"},`
	rows := func(n int) string { return "[" + strings.Repeat(row, n-1) + `{}]` }
	g := NewGitHub((&recorder{out: rows(readyLimit)}).run)
	if _, err := g.Ready(t.Context(), "o/r", Filter{Since: since}); !errors.Is(err, ErrTruncated) {
		t.Errorf("Ready changes at the limit: err = %v, want ErrTruncated", err)
	}
	if _, err := g.Ready(t.Context(), "o/r", Filter{}); errors.Is(err, ErrTruncated) {
		t.Errorf("Ready in full at the limit: err = %v, want no ErrTruncated", err)
	}
	if _, err := NewGitHub((&recorder{out: rows(readyLimit - 1)}).run).Ready(t.Context(), "o/r", Filter{Since: since}); err != nil {
		t.Errorf("Ready changes under the limit: %v", err)
	}
	const ownerFull = `{"total_count":1000,"items":[]}`
	o := NewGitHub((&recorder{out: ownerFull}).run)
	if _, err := o.ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o", Since: since}); !errors.Is(err, ErrTruncated) {
		t.Errorf("owner changes at the limit: err = %v, want ErrTruncated", err)
	}
	if _, err := o.ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o"}); err == nil || errors.Is(err, ErrTruncated) {
		t.Errorf("owner in full at the limit: err = %v, want a plain error", err)
	}
}

// TestReadyInOwnerIncompleteResults: a search GitHub marked incomplete_results fails for both a
// full listing and a changes listing, returns no issues, wraps errIncomplete, and does not wrap
// ErrTruncated (so readystate does not fall back to a full listing in the same pass).
func TestReadyInOwnerIncompleteResults(t *testing.T) {
	t.Parallel()
	const item = `{"number":1,"title":"a","html_url":"https://github.com/acme/web/issues/1","state":"open","labels":[{"name":"ready-for-agent"}],"repository_url":"https://api.github.com/repos/acme/web"}`
	onePage := `{"total_count":1,"incomplete_results":true,"items":[` + item + `]}`
	secondPageIncomplete := `{"total_count":2,"incomplete_results":false,"items":[` + item + `]}` +
		`{"total_count":2,"incomplete_results":true,"items":[]}`
	since := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		out   string
		since time.Time
	}{
		{"full", onePage, time.Time{}},
		{"since", onePage, since},
		{"later page full", secondPageIncomplete, time.Time{}},
		{"later page since", secondPageIncomplete, since},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGitHub((&ownerGH{search: tc.out}).run)
			got, err := g.ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Since: tc.since})
			if !errors.Is(err, errIncomplete) {
				t.Errorf("err = %v, want wrapping errIncomplete", err)
			}
			if errors.Is(err, ErrTruncated) {
				t.Errorf("err = %v, must not wrap ErrTruncated", err)
			}
			if len(got) != 0 {
				t.Errorf("got %+v, want no issues", got)
			}
		})
	}
}
