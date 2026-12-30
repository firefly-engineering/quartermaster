package refresh

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// watchGH is a gh that answers the changes search and the batched reads, every issue open unless
// closed names it, and records its calls.
type watchGH struct {
	t       *testing.T
	updated []tracker.Ref // what a search lists
	closed  map[tracker.Ref]bool
	fail    bool // every search fails
	calls   []string
}

func (g *watchGH) run(_ context.Context, args ...string) ([]byte, error) {
	switch {
	case args[0] == "api" && args[1] == "--paginate" && strings.HasPrefix(args[2], "search/issues?"):
		u, err := url.Parse(args[2])
		if err != nil {
			g.t.Fatal(err)
		}
		q := u.Query().Get("q")
		owner, _, _ := strings.Cut(strings.TrimPrefix(q, "user:"), " ")
		g.calls = append(g.calls, "search "+owner)
		if g.fail {
			return nil, errors.New("HTTP 502")
		}
		var items []string
		for _, r := range g.updated {
			if o, _, _ := strings.Cut(r.Repo, "/"); o == owner {
				items = append(items, fmt.Sprintf(`{"number":%d,"repository_url":"https://api.github.com/repos/%s"}`, r.N, r.Repo))
			}
		}
		return fmt.Appendf(nil, `{"total_count":%d,"items":[%s]}`, len(items), strings.Join(items, ",")), nil
	case args[0] == "api" && args[1] == "graphql":
		field := func(name string) string {
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, name+"="); ok {
					return v
				}
			}
			return ""
		}
		repo := field("owner") + "/" + field("name")
		var nodes []string
		for _, rest := range strings.Split(field("query"), "issueOrPullRequest(number: ")[1:] {
			num, _, _ := strings.Cut(rest, ")")
			n, err := strconv.Atoi(num)
			if err != nil {
				g.t.Fatal(err)
			}
			state := `"issueState":"OPEN"`
			if g.closed[tracker.Ref{Repo: repo, N: n}] {
				state = `"issueState":"CLOSED","stateReason":"COMPLETED","timelineItems":{"nodes":[{"closer":{"url":"https://github.com/o/r/pull/9"}}]}`
			}
			nodes = append(nodes, fmt.Sprintf(`"i%d":{"__typename":"Issue","title":"t","url":"https://github.com/%s/issues/%d",%s}`, n, repo, n, state))
		}
		g.calls = append(g.calls, fmt.Sprintf("batch %s %d", repo, len(nodes)))
		return fmt.Appendf(nil, `{"data":{"repository":{%s}}}`, strings.Join(nodes, ",")), nil
	}
	g.t.Errorf("unexpected gh call %q", args)
	return nil, errors.New("unexpected")
}

// take returns the calls since the last take.
func (g *watchGH) take() []string {
	c := g.calls
	g.calls = nil
	return c
}

func TestRefreshReadsWhatChanged(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	repos := []string{"a/one", "a/two", "b/three"}
	for i := range 40 {
		v.add(fmt.Sprintf("r%02d", i), fmt.Sprintf("state: TODO\nkind: issue\nref: %s#%d\n", repos[i%3], i+1))
	}
	gh := &watchGH{t: t, closed: map[tracker.Ref]bool{}}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	trk := tracker.NewGitHub(gh.run)
	rec := Reconciler{Tracker: trk, Rex: rextest.New(t).Client(),
		Watch: &Watch{GitHub: trk, Dir: t.TempDir(), Now: func() time.Time { return now }}}
	refresh := func() (Plan, []Applied, []Skipped) {
		t.Helper()
		p := v.gather(rec)
		applied, skipped, err := v.apply(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.KeepRead(); err != nil {
			t.Fatal(err)
		}
		return p, applied, skipped
	}
	full := []string{"batch a/one 14", "batch a/two 13", "batch b/three 13"}
	quiet := []string{"search a", "search b"}
	check := func(what string, want []string) {
		t.Helper()
		if got := gh.take(); !slices.Equal(got, want) {
			t.Errorf("%s: calls %q, want %q", what, got, want)
		}
	}

	_, applied, first := refresh()
	check("no watermark", full)
	if len(applied) != 0 || len(first) != 40 {
		t.Fatalf("applied %+v, %d skipped", applied, len(first))
	}

	now = now.Add(10 * time.Minute)
	_, applied, skipped := refresh()
	check("quiet", quiet)
	if len(applied) != 0 || !slices.Equal(skipped, first) {
		t.Errorf("quiet: applied %+v, skipped %+v, want as the full read", applied, skipped)
	}

	// One issue closed: one batched read of its repository, and its record moves.
	now = now.Add(10 * time.Minute)
	closed := tracker.Ref{Repo: "a/two", N: 2}
	gh.closed[closed], gh.updated = true, []tracker.Ref{closed}
	_, applied, _ = refresh()
	// The searches first, then the reads.
	check("one closed", []string{"search a", "search b", "batch a/two 1"})
	if len(applied) != 1 || applied[0].Item != "r01" || applied[0].To != "DONE" || applied[0].Summary != "closed by https://github.com/o/r/pull/9" {
		t.Errorf("applied %+v", applied)
	}
	gh.updated = nil

	// A record new since, and one reopened, are read whatever the search says.
	v.add("new", "state: TODO\nkind: issue\nref: a/one#99\n")
	refresh()
	check("new record", []string{"search a", "search b", "batch a/one 1"})

	// A failed search: the full read, said once, and the watermark stays.
	now = now.Add(10 * time.Minute)
	gh.fail = true
	p, _, _ := refresh()
	check("failed search", []string{"search a", "search b", "batch a/one 15", "batch a/two 12", "batch b/three 13"})
	if w := p.Warnings(); len(w) != 1 || !strings.Contains(w[0], "HTTP 502") {
		t.Errorf("warnings %q, want one", w)
	}
	if got := p.watch.state.Owners["a"].Watermark; !got.Equal(now.Add(-10 * time.Minute)) {
		t.Errorf("watermark moved to %v", got)
	}

	gh.fail = false
	now = now.Add(time.Hour)
	refresh()
	check("an hour on", []string{"batch a/one 15", "batch a/two 12", "batch b/three 13"})
}

// A watermark moves only once the mutation is committed: without KeepRead, the change is seen
// again.
func TestRefreshWatermarkWaitsForCommit(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("fix", "state: TODO\nkind: issue\nref: o/r#1\n")
	gh := &watchGH{t: t}
	trk := tracker.NewGitHub(gh.run)
	dir := t.TempDir()
	rec := Reconciler{Tracker: trk, Rex: rextest.New(t).Client(), Watch: &Watch{GitHub: trk, Dir: dir}}
	v.gather(rec)
	v.gather(rec)
	if got, want := gh.take(), []string{"batch o/r 1", "batch o/r 1"}; !slices.Equal(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

// The search of an owner is made as the owner's identity: the refs of a repo that has another are read every time, and
// an owner with none but those is not searched.
func TestRefreshReadsAnotherIdentitysRepo(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	for id, ref := range map[string]string{"r1": "a/one#1", "r2": "a/two#2", "r3": "b/three#3"} {
		v.add(id, "state: TODO\nkind: issue\nref: "+ref+"\n")
	}
	gh := &watchGH{t: t, closed: map[tracker.Ref]bool{}}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	trk := tracker.NewGitHubAs(func(project string) (string, tracker.Runner) {
		if project == "a/two" || project == "b/three" {
			return "other", gh.run
		}
		return "", gh.run
	})
	rec := Reconciler{Tracker: trk, Rex: rextest.New(t).Client(),
		Watch: &Watch{GitHub: trk, Dir: t.TempDir(), Now: func() time.Time { return now }}}
	for _, want := range [][]string{
		{"batch a/one 1", "batch a/two 1", "batch b/three 1"},
		{"search a", "batch a/two 1", "batch b/three 1"},
		{"search a", "batch a/two 1", "batch b/three 1"},
	} {
		p := v.gather(rec)
		if _, _, err := v.apply(p); err != nil {
			t.Fatal(err)
		}
		if err := p.KeepRead(); err != nil {
			t.Fatal(err)
		}
		if got := gh.take(); !slices.Equal(got, want) {
			t.Errorf("calls %q, want %q", got, want)
		}
		now = now.Add(10 * time.Minute)
	}
}

// What was read as another identity is not used: once an owner's identity changes, or a repo no longer has its own,
// those refs are read again.
func TestRefreshReadsAgainAsAnotherIdentity(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("r1", "state: TODO\nkind: issue\nref: a/one#1\n")
	v.add("r2", "state: TODO\nkind: issue\nref: a/two#2\n")
	gh := &watchGH{t: t, closed: map[tracker.Ref]bool{}}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	for _, step := range []struct {
		owner, two string // the identities of a/* and of a/two
		want       []string
	}{
		{"", "", []string{"batch a/one 1", "batch a/two 1"}},
		{"", "", []string{"search a"}},
		{"work", "work", []string{"batch a/one 1", "batch a/two 1"}},
		{"work", "work", []string{"search a"}},
		{"work", "other", []string{"search a", "batch a/two 1"}},
		{"work", "work", []string{"search a", "batch a/two 1"}},
		{"work", "work", []string{"search a"}},
	} {
		trk := tracker.NewGitHubAs(func(project string) (string, tracker.Runner) {
			if project == "a/two" {
				return step.two, gh.run
			}
			return step.owner, gh.run
		})
		p := v.gather(Reconciler{Tracker: trk, Rex: rextest.New(t).Client(),
			Watch: &Watch{GitHub: trk, Dir: dir, Now: func() time.Time { return now }}})
		if _, _, err := v.apply(p); err != nil {
			t.Fatal(err)
		}
		if err := p.KeepRead(); err != nil {
			t.Fatal(err)
		}
		if got := gh.take(); !slices.Equal(got, step.want) {
			t.Errorf("%+v: calls %q", step, got)
		}
		now = now.Add(time.Minute)
	}
}
