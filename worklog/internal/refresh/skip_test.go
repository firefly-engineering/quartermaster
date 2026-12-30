package refresh

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// only is a Reconciler's Skip that has repos.
func only(repos ...string) func(string) bool {
	return func(repo string) bool { return slices.Contains(repos, repo) }
}

// The records of a skipped project stay as they are, whatever their kind and state, and nothing is asked
// about them, while another project's are reconciled.
func TestSkippedProject(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	gh := trackertest.New(t)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "held-3", Status: rex.Blocked, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1"})
	})
	add := func(id, repo string, n int, fm string) {
		ref := tracker.Ref{Repo: repo, N: n}
		gh.Add(tracker.Issue{Ref: ref, Title: "t", State: tracker.Closed, Reason: tracker.Completed})
		v.add(id, "title: t\nrepo: "+repo+"\nref: "+ref.String()+"\n"+fm)
	}
	held := map[string]string{
		"held-1": "state: TODO\nkind: issue\n",
		"held-2": "state: WAITING\nkind: triage\nsummary: \"question: which?\"\n",
		"held-3": "state: IN_PROGRESS\nkind: issue\npane: w1/p1\n",
		"held-4": "state: DONE\nkind: issue\nws: /work/o/held/issue-4\npane: w1/p9\n",
		"held-5": "state: DONE\nkind: issue\nspare_ws: /work/o/held/issue-5\n",
		"held-6": "state: TODO\nkind: issue\npane: w1/p8\n",
		"held-7": "state: DONE\nkind: triage\npane: w1/p7\nold_panes: [w1/p6]\n",
	}
	before := map[string]string{}
	// One that names no project is its ref's.
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/held", N: 8}, Title: "t", State: tracker.Closed, Reason: tracker.Completed})
	v.add("held-8", "title: t\nref: o/held#8\nstate: TODO\nkind: issue\n")
	before["held-8"] = v.raw("held-8")
	for i, id := range []string{"held-1", "held-2", "held-3", "held-4", "held-5", "held-6", "held-7"} {
		add(id, "o/held", i+1, held[id])
		before[id] = v.raw(id)
	}
	add("r-1", "o/r", 1, "state: TODO\nkind: issue\n")
	add("r-2", "o/r", 2, "state: TODO\nkind: triage\n")
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/held", N: 9}, Title: "a candidate"})
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, Title: "a candidate"})

	applied, skipped := v.run(Reconciler{Tracker: gh, Sources: tracker.Router{GitHub: gh}, Rex: rx.Client(), Git: noGit,
		Projects: repos("o/held"), Skip: only("o/held")})
	if want := []string{"r-1 TODO>DONE", "r-9 >TODO", "r-2 TODO>DONE"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
	for _, s := range skipped {
		if strings.HasPrefix(s.Item, "held-") {
			t.Errorf("said to be checked: %+v", s)
		}
	}
	for id, was := range before {
		if now := v.raw(id); now != was {
			t.Errorf("%s changed:\n%s\nwas\n%s", id, now, was)
		}
	}
	for _, ref := range gh.Reads() {
		if ref.Repo == "o/held" {
			t.Errorf("%s was read", ref)
		}
	}
	if w := rx.Writes(); w != "" {
		t.Errorf("rex got %q", w)
	}
}

// The candidates of a tracker that a skipped project shares wait with it: which project's they are is told by
// what the first of them made.
func TestSkippedProjectSharesATeam(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	lin := trackertest.New(t)
	lin.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}, Title: "new"})
	lin.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "OPS", N: 2}, Title: "new"})
	team := func(name string) config.Project { return config.Project{Linear: &config.LinearTeam{Team: name}} }
	projects := config.Projects{Repos: map[string]config.Project{"a/held": team("acme/ENG"), "b/same": team("acme/ENG"), "c/other": team("acme/OPS")}}
	router := tracker.Router{Linear: lin}
	applied, _ := v.run(Reconciler{Tracker: router, Sources: router, Rex: rextest.New(t).Client(), Projects: projects, Skip: only("a/held")})
	if want := []string{"acme-ops-2 >TODO"}; !slices.Equal(ids(applied), want) {
		t.Errorf("applied %q, want %q", ids(applied), want)
	}
}

// A skipped project's refs are not in what is read of GitHub. When the owner was searched meanwhile for another
// project, they are read again once it is not skipped, as a change to them may have gone by.
func TestSkippedProjectIsNotWatched(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("r1", "state: TODO\nkind: issue\nrepo: a/one\nref: a/one#1\n")
	v.add("r2", "state: TODO\nkind: issue\nrepo: a/two\nref: a/two#2\n")
	gh := &watchGH{t: t, closed: map[tracker.Ref]bool{}}
	trk := tracker.NewGitHub(gh.run)
	rec := Reconciler{Tracker: trk, Rex: rextest.New(t).Client(), Watch: &Watch{GitHub: trk, Dir: t.TempDir()}}
	for _, step := range []struct{ skip, want []string }{
		{nil, []string{"batch a/one 1", "batch a/two 1"}},
		{[]string{"a/two"}, []string{"search a"}},
		{nil, []string{"search a", "batch a/two 1"}},
	} {
		rec.Skip = only(step.skip...)
		p := v.gather(rec)
		if err := p.KeepRead(); err != nil {
			t.Fatal(err)
		}
		if got := gh.take(); !slices.Equal(got, step.want) {
			t.Errorf("skipping %q: calls %q, want %q", step.skip, got, step.want)
		}
	}
}

// Skipping every project that an owner's search covers keeps what was read of them and the watermark, also when a
// repo of another identity is still read: the first refresh after asks what changed since, and reads that alone.
func TestSkippedOwnerKeepsItsWatch(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("r1", "state: TODO\nkind: issue\nrepo: a/one\nref: a/one#1\n")
	v.add("r2", "state: TODO\nkind: issue\nrepo: a/one\nref: a/one#2\n")
	v.add("r3", "state: TODO\nkind: issue\nrepo: b/three\nref: b/three#3\n")
	v.add("r4", "state: TODO\nkind: issue\nrepo: b/other\nref: b/other#4\n")
	gh := &watchGH{t: t, closed: map[tracker.Ref]bool{}}
	trk := tracker.NewGitHubAs(func(project string) (string, tracker.Runner) {
		if project == "b/other" {
			return "other", gh.run
		}
		return "", gh.run
	})
	start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := start
	rec := Reconciler{Tracker: trk, Rex: rextest.New(t).Client(),
		Watch: &Watch{GitHub: trk, Dir: t.TempDir(), Now: func() time.Time { return now }}}
	held := only("a/one", "b/three")
	for i, step := range []struct {
		skip func(string) bool
		want []string
	}{
		{nil, []string{"batch a/one 2", "batch b/other 1", "batch b/three 1"}},
		{held, []string{"batch b/other 1"}},
		{held, []string{"batch b/other 1"}},
		{nil, []string{"search a", "search b", "batch a/one 1", "batch b/other 1"}},
	} {
		if i == 3 { // one changed during the hold
			gh.updated = []tracker.Ref{{Repo: "a/one", N: 2}}
		}
		rec.Skip = step.skip
		p := v.gather(rec)
		if err := p.KeepRead(); err != nil {
			t.Fatal(err)
		}
		if got := gh.take(); !slices.Equal(got, step.want) {
			t.Errorf("refresh %d: calls %q, want %q", i, got, step.want)
		}
		if step.skip != nil {
			for _, owner := range []string{"a", "b"} {
				if got := p.watch.state.Owners[owner].Watermark; !got.Equal(start) {
					t.Errorf("refresh %d: %s's watermark moved to %v", i, owner, got)
				}
			}
		}
		now = now.Add(10 * time.Minute)
	}
}

// A project read as another identity than its owner's is not looked for in the owner's search, and the owner is
// not searched for it alone.
func TestTriageListsAnotherIdentitysProjectAlone(t *testing.T) {
	t.Parallel()
	fake := ghcachetest.New()
	var asOwner, asOther []string
	log := func(calls *[]string) tracker.Runner {
		return func(ctx context.Context, args ...string) ([]byte, error) {
			*calls = append(*calls, strings.Join(args, " "))
			if args[0] == "issue" {
				return []byte("[]"), nil
			}
			return fake.Run(ctx, args...)
		}
	}
	gh := tracker.NewGitHubAs(func(project string) (string, tracker.Runner) {
		if project == "o/r" {
			return "other", log(&asOther)
		}
		return "", log(&asOwner)
	})
	_, _, warns := triageRun(t, newVault(t), tracker.Router{GitHub: gh}, repos())
	if len(asOwner) != 0 || len(asOther) == 0 {
		t.Errorf("as the owner's identity %q, as the project's %q, warnings %q", asOwner, asOther, warns)
	}
}
