package dispatch

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// wildcardCfg is a config whose acme/* wildcard is expanded over the repos, of which only those
// with a checkout (not "acme/nocheckout") are opted in; acme/archived is archived.
func wildcardCfg(t *testing.T, explicit map[string]config.Project, filter *config.Filter) config.Config {
	t.Helper()
	repos := trackertest.NewRepos()
	repos.Add("acme/web", "acme/api", "acme/docs", "acme/nocheckout")
	repos.Archive("acme/archived")
	cfg := ghCfg(10)
	cfg.ProjectsRoot = "/src"
	cfg.Projects = explicit
	cfg.Wildcards = map[string]config.Project{"acme": {Dispatch: &config.Dispatch{Tier: tier, Max: 3}, Filter: filter}}
	cfg, ex := cfg.Expand(t.Context(), repos, func(dir string) bool { return !strings.Contains(dir, "nocheckout") })
	if len(ex.Skipped) != 1 || len(ex.Failed) != 0 {
		t.Fatalf("expansion = %+v", ex)
	}
	return cfg
}

func TestWildcardOwnerIsOneSearch(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("acme/web", 1))
	f.Add(ready("acme/api", 2))
	f.Add(ready("acme/docs", 3))
	f.Add(ready("acme/archived", 4))
	f.Add(ready("acme/nocheckout", 5))
	f.Add(ready("other/x", 6)) // another owner: never seen
	n := &notes{}
	if _, err := exec(t, n, f, nil, wildcardCfg(t, nil, &config.Filter{GitHub: "label:backend"})); err != nil {
		t.Fatal(err)
	}
	qs := f.OwnerQueries()
	if len(qs) != 1 || qs[0].Owner != "acme" || qs[0].Filter.GitHub != "label:backend" {
		t.Errorf("owner searches = %+v, want one of acme with the filter", qs)
	}
	if got := f.Filters(); len(got) != 0 {
		t.Errorf("per-repo Ready ran %d times, want none", len(got))
	}
	var items []string
	for _, l := range n.log {
		if strings.HasPrefix(l, "item ") {
			items = append(items, strings.Fields(l)[2])
		}
	}
	slices.Sort(items)
	if want := []string{"repo=acme/api", "repo=acme/docs", "repo=acme/web"}; !slices.Equal(items, want) {
		t.Errorf("items = %v, want one per opted-in repo %v", items, want)
	}
}

func TestExplicitTableKeepsItsPerRepoList(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("acme/web", 1))
	f.Add(ready("acme/api", 2))
	explicit := map[string]config.Project{"acme/api": {Dispatch: &config.Dispatch{Tier: "explicit", Max: 1}}}
	n := &notes{}
	if _, err := exec(t, n, f, nil, wildcardCfg(t, explicit, nil)); err != nil {
		t.Fatal(err)
	}
	if len(f.OwnerQueries()) != 1 || len(f.Filters()) != 1 {
		t.Errorf("owner searches %d, per-repo lists %d, want 1 and 1", len(f.OwnerQueries()), len(f.Filters()))
	}
	want := []string{
		`item api-2 repo=acme/api kind="issue" ref=acme/api#2 tier=explicit title="issue 2"`, "dispatch api-2 fresh",
		`item web-1 repo=acme/web kind="issue" ref=acme/web#1 tier=design title="issue 1"`, "dispatch web-1 fresh",
	}
	if !slices.Equal(n.log, want) {
		t.Errorf("log\n got %q\nwant %q", n.log, want)
	}
}

func TestWildcardSearchFailureIsEachProjectsFailure(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("acme/web", 1))
	f.FailOwner("acme", errors.New("rate limited"))
	n := &notes{day: worklog.Day{}}
	_, err := exec(t, n, f, nil, wildcardCfg(t, nil, nil))
	if err == nil || !strings.Contains(err.Error(), "acme/web: rate limited") || !strings.Contains(err.Error(), "acme/api: rate limited") {
		t.Errorf("err = %v, want a failure of each repo", err)
	}
	if len(f.OwnerQueries()) != 1 {
		t.Errorf("owner searches = %d, want 1 even on failure", len(f.OwnerQueries()))
	}
	if len(n.log) != 0 {
		t.Errorf("log = %q", n.log)
	}
}

func TestWildcardAtCapsSearchesNothing(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("acme/web", 1))
	cfg := wildcardCfg(t, nil, nil)
	cfg.Dispatch.Max = 1
	n := &notes{day: worklog.Day{Items: []worklog.Item{{Repo: "acme/web", ID: "x", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w"}}}}}
	if _, err := exec(t, n, f, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if len(f.OwnerQueries()) != 0 {
		t.Errorf("searched at the global cap: %v", f.OwnerQueries())
	}
}
