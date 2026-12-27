package config

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/skills"
)

func tier(t *testing.T) string {
	t.Helper()
	tiers, err := skills.Tiers()
	if err != nil || len(tiers) == 0 {
		t.Fatalf("tiers: %v, %v", tiers, err)
	}
	return tiers[0]
}

func TestLoadWildcard(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: "/h", Config: write(t, "[dispatch]\nmax = 3\n[projects.\"acme/*\"]\nfilter = { assignee = [\"me\"] }\nprivate = { remote = \"priv\" }\n[projects.\"acme/*\".dispatch]\nmax = 1\ntier = \""+tier(t)+"\"\n[projects.\"acme/*\".auto_merge]\nmax_files = 1\nmax_lines = 1\n")})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := cfg.Wildcards["acme"]
	if !ok || len(cfg.Projects) != 0 || w.Dispatch == nil || w.AutoMerge == nil || w.Filter == nil || w.Private == nil {
		t.Fatalf("Wildcards = %+v, Projects = %v", cfg.Wildcards, cfg.Projects)
	}
}

func TestLoadWildcardMalformed(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"*/repo", "owner/x*", "*/*", "owner/**", "a b/*"} {
		_, err := Load(Options{Home: "/h", Config: write(t, "[projects.\""+key+"\"]\n")})
		if err == nil || !strings.Contains(err.Error(), "want owner/repo, or <owner>/* for every repo of an owner") || !strings.Contains(err.Error(), key) {
			t.Errorf("%q: err = %v", key, err)
		}
	}
}

func TestLoadWildcardNeedsGlobalCap(t *testing.T) {
	t.Parallel()
	_, err := Load(Options{Home: "/h", Config: write(t, "[projects.\"acme/*\".dispatch]\nmax = 1\ntier = \""+tier(t)+"\"\n")})
	if err == nil || !strings.Contains(err.Error(), "dispatch.max is required") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadWildcardChecksSubtables(t *testing.T) {
	t.Parallel()
	_, err := Load(Options{Home: "/h", Config: write(t, "[projects.\"acme/*\"]\nprivate = { remote = \"origin\" }\n")})
	if err == nil || !strings.Contains(err.Error(), `projects."acme/*".private`) {
		t.Fatalf("err = %v", err)
	}
}

func repoNames(c Config) []string {
	var out []string
	for repo := range c.Projects {
		out = append(out, repo)
	}
	slices.Sort(out)
	return out
}

func TestExpand(t *testing.T) {
	t.Parallel()
	l := trackertest.NewRepos()
	l.Add("acme/web", "acme/api", "acme/nocheckout", "acme/explicit", "other/x")
	l.Archive("acme/old")
	have := map[string]bool{"/r/acme/web": true, "/r/acme/api": true, "/r/acme/explicit": true, "/r/acme/old": true, "/r/other/x": true}
	cfg := Config{
		ProjectsRoot: "/r",
		Wildcards:    map[string]Project{"acme": {Dispatch: &Dispatch{Max: 2}}},
		Projects:     map[string]Project{"acme/explicit": {Dispatch: &Dispatch{Max: 9}}},
	}
	got, ex := cfg.Expand(t.Context(), l, func(dir string) bool { return have[dir] })

	if want := []string{"acme/api", "acme/explicit", "acme/web"}; !slices.Equal(repoNames(got), want) {
		t.Errorf("projects = %v, want %v (archived and unchecked-out left out, other owners untouched)", repoNames(got), want)
	}
	if len(ex.Skipped) != 1 || !strings.Contains(ex.Skipped[0], "acme/nocheckout: no checkout at /r/acme/nocheckout") {
		t.Errorf("Skipped = %q", ex.Skipped)
	}
	if got.Projects["acme/explicit"].Dispatch.Max != 9 {
		t.Error("the explicit table must win, whole")
	}
	if got.Projects["acme/web"].Dispatch.Max != 2 || got.Projects["acme/api"].Dispatch.Max != 2 {
		t.Error("each listed repo takes the wildcard's own cap")
	}
	if len(cfg.Projects) != 1 {
		t.Errorf("Expand mutated its receiver: %v", cfg.Projects)
	}
	if !slices.Equal(l.Listings(), []string{"acme"}) {
		t.Errorf("listings = %v", l.Listings())
	}
}

func TestExpandExplicitWinsAcrossCase(t *testing.T) {
	t.Parallel()
	l := trackertest.NewRepos()
	l.Add("Acme/Web")
	cfg := Config{ProjectsRoot: "/r", Wildcards: map[string]Project{"Acme": {Dispatch: &Dispatch{Max: 2}}},
		Projects: map[string]Project{"acme/web": {}}}
	got, _ := cfg.Expand(t.Context(), l, func(string) bool { return true })
	if want := []string{"acme/web"}; !slices.Equal(repoNames(got), want) {
		t.Errorf("projects = %v, want %v", repoNames(got), want)
	}
}

func TestExpandListingFailure(t *testing.T) {
	t.Parallel()
	l := trackertest.NewRepos()
	l.Add("good/r", "bad/r")
	l.Fail("bad", errors.New("boom"))
	cfg := Config{ProjectsRoot: "/r", Wildcards: map[string]Project{"good": {}, "bad": {}}}
	got, ex := cfg.Expand(t.Context(), l, func(string) bool { return true })
	if want := []string{"good/r"}; !slices.Equal(repoNames(got), want) {
		t.Errorf("projects = %v, want %v", repoNames(got), want)
	}
	if len(ex.Failed) != 1 || ex.Failed[0].Key() != "bad/*" || ex.Failed[0].Err.Error() != "boom" {
		t.Errorf("Failed = %+v", ex.Failed)
	}
}

func TestExpandWithoutWildcardsListsNothing(t *testing.T) {
	t.Parallel()
	l := trackertest.NewRepos()
	cfg := Config{Projects: map[string]Project{"a/b": {}}}
	if got, _ := cfg.Expand(t.Context(), l, nil); len(got.Projects) != 1 || len(l.Listings()) != 0 {
		t.Errorf("projects = %v, listings = %v", got.Projects, l.Listings())
	}
}

func TestExpandRecordsTheWildcardOfEachRepo(t *testing.T) {
	t.Parallel()
	repos := trackertest.NewRepos()
	repos.Add("acme/web", "acme/api")
	c := Config{
		Projects:  map[string]Project{"acme/api": {}},
		Wildcards: map[string]Project{"acme": {}},
	}
	out, _ := c.Expand(t.Context(), repos, func(string) bool { return true })
	if want := map[string]string{"acme/web": "acme"}; len(out.FromWildcard) != 1 || out.FromWildcard["acme/web"] != "acme" {
		t.Errorf("FromWildcard = %v, want %v (an explicit table is no wildcard's)", out.FromWildcard, want)
	}
	if c.FromWildcard != nil {
		t.Error("Expand changed its receiver")
	}
}

func TestExpandBatchRepoReplacesOwner(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: "/h", Config: write(t, `
[dispatch]
max = 4

[projects."acme/*".dispatch]
max = 2
batch = false

[projects."acme/web".dispatch]
max = 2
batch = true

[projects."acme/default".dispatch]
max = 2
`)})
	if err != nil {
		t.Fatal(err)
	}
	l := trackertest.NewRepos()
	l.Add("acme/api", "acme/web", "acme/default")
	got, _ := cfg.Expand(t.Context(), l, func(string) bool { return true })
	if got.Projects["acme/api"].Dispatch.Batches() {
		t.Error("acme/api should inherit batch = false from acme/*")
	}
	if !got.Projects["acme/web"].Dispatch.Batches() {
		t.Error("acme/web explicit batch = true should replace acme/*")
	}
	if !got.Projects["acme/default"].Dispatch.Batches() {
		t.Error("acme/default explicit table without batch should default to true, replacing acme/*")
	}
}
