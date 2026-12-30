package tick

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// passName is a pass that reads GitHub, as the output names it.
type passName string

const (
	passRefresh  passName = "refresh"
	passMerge    passName = "auto-merge"
	passDispatch passName = "dispatch"
)

// readsGitHub is a pass that does, with whether it works on a project and the rate-limit resources it
// draws on.
type readsGitHub struct {
	name      passName
	of        func(config.Project) bool
	resources []tracker.Resource
}

// passes are those passes. The merge pass reads and merges through gh api; the dispatch pass lists issues,
// which gh answers through GraphQL and search, and reads PRs.
var passes = []readsGitHub{
	{passMerge, func(p config.Project) bool { return p.AutoMerge != nil }, []tracker.Resource{tracker.Core, tracker.GraphQL}},
	{passDispatch, func(p config.Project) bool { return p.Dispatch != nil }, []tracker.Resource{tracker.Core, tracker.GraphQL, tracker.Search}},
	{passRefresh, worksOn, []tracker.Resource{tracker.Core, tracker.GraphQL}},
}

// worksOn reports whether the merge or the dispatch pass works on p.
func worksOn(p config.Project) bool { return p.AutoMerge != nil || p.Dispatch != nil }

// holds is, by pass, the projects that the pass leaves alone this tick. The refresh, which reads the records
// of any project, is given their identities (identitiesOf).
type holds map[passName]map[string]bool

// projectsOf is the projects that pass name works on, sorted. The refresh, when it runs, works on those the
// worklog's config declares too, with a pass or not, a table of an owner's among them as `<owner>/*`.
func (r *run) projectsOf(name passName) []string {
	i := slices.IndexFunc(passes, func(p readsGitHub) bool { return p.name == name })
	repos := projectsWith(r.cfg.Projects, passes[i].of)
	if name == passRefresh && len(repos) > 0 {
		repos = append(repos, r.declared...)
		slices.Sort(repos)
		repos = slices.Compact(repos)
	}
	return repos
}

// unheld is the projects that pass name works on, without those held.
func (r *run) unheld(name passName, held map[string]bool) []string {
	return slices.DeleteFunc(r.projectsOf(name), func(repo string) bool { return held[repo] })
}

// unlessHeld runs pass name, given the projects it is to leave alone, unless those are all it has.
func (r *run) unlessHeld(h holds, name passName, pass func(held map[string]bool) error) error {
	if len(h[name]) > 0 && len(r.unheld(name, h[name])) == 0 {
		return nil
	}
	return pass(h[name])
}

// identityName names the GitHub identity of project repo, "" for the default one.
func (r *run) identityName(repo string) string {
	if r.identity == nil {
		return ""
	}
	return r.identity(repo).Name
}

// identitiesOf names the GitHub identities of the projects held, sorted.
func (r *run) identitiesOf(held map[string]bool) []string {
	names := map[string]bool{}
	for repo := range held {
		names[r.identityName(repo)] = true
	}
	return slices.Sorted(maps.Keys(names))
}

// holdForBudget reads, before the passes, the remaining rate-limit budget of each GitHub identity that a
// project of theirs uses, the refresh's included, which costs none, and returns the projects each pass is to
// leave alone: those of an identity with a resource the pass draws on below [github] budget_floor. low says
// that every identity of a project that the merge or dispatch pass works on is held in some pass, so that
// bosun has no reason to hurry.
//
// It prints one line and raises one event for each identity held; the event belongs to no project. It
// clears the event of an identity whose every resource is above the floor, and of one that no project uses,
// unless an owner's repos could not be listed, as that may hide a project that does. A budget it cannot read
// holds nothing and changes no event of that identity: its passes run, as they did before the check.
func (r *run) holdForBudget(ctx context.Context) (h holds, low bool) {
	floor := r.cfg.GitHub.Floor()
	if floor == 0 || r.clients.GitHubErr != nil {
		return nil, false // nothing to protect, or nothing to check with: the passes report a missing gh
	}
	users := map[string]string{} // by identity, one project that uses it
	var names []string           // those identities, the default one first
	for _, repo := range r.projectsOf(passRefresh) {
		if name := r.identityName(repo); users[name] == "" {
			users[name] = repo
			names = append(names, name)
		}
	}
	if len(names) == 0 && len(r.off) == 0 {
		return nil, false // no project has a pass
	}
	slices.Sort(names)
	works := map[string]bool{} // the identities of the projects that the merge or dispatch pass works on
	for _, repo := range projectsWith(r.cfg.Projects, worksOn) {
		works[r.identityName(repo)] = true
	}
	h, low = holds{}, len(names) > 0
	gh := r.gh(nil, r.identity)
	var unknown []string
	for _, name := range names {
		_, run := gh(users[name])
		budgets, err := tracker.ReadBudgets(ctx, run)
		if err != nil {
			unknown, low = append(unknown, name), low && !works[name]
			_, _ = fmt.Fprintf(r.out, "bosun: GitHub rate-limit budget%s unknown, running the passes: %v\n", ofIdentity(name, false), err)
			continue
		}
		if !r.holdIdentity(h, name, len(names) > 1, budgets, floor) {
			low = low && !works[name]
			r.ev.Clear(events.BudgetKind(name), "")
		}
	}
	if !r.unlisted {
		if !slices.Contains(names, "") {
			r.ev.Clear(events.Budget, "")
		}
		r.ev.SettleAll(events.BudgetAs, unknown...)
	}
	return h, low
}

// holdIdentity adds to h the projects of identity name, for each pass that draws on a resource of budgets
// below floor, says so and raises the identity's event. It reports whether there was one. shared says that
// the projects use another identity too. The line names the projects that the merge or dispatch pass leaves
// alone, not the refresh's, which may be every one the worklog declares.
func (r *run) holdIdentity(h holds, name string, shared bool, budgets tracker.Budgets, floor int) bool {
	mine := func(repo string) bool { return r.identityName(repo) == name }
	var skipped, repos []string
	var lows []tracker.Low
	for _, p := range passes {
		l := budgets.Low(floor, p.resources...)
		of := slices.DeleteFunc(r.projectsOf(p.name), func(repo string) bool { return !mine(repo) })
		if len(l) == 0 || len(of) == 0 {
			continue
		}
		skipped = append(skipped, string(p.name))
		if p.name != passRefresh {
			repos = append(repos, of...)
		}
		for _, low := range l {
			if !slices.ContainsFunc(lows, func(o tracker.Low) bool { return o.Resource == low.Resource }) {
				lows = append(lows, low)
			}
		}
		if h[p.name] == nil {
			h[p.name] = map[string]bool{}
		}
		for _, repo := range of {
			h[p.name][repo] = true
		}
	}
	if len(lows) == 0 {
		return false
	}
	whose := ""
	switch {
	case len(repos) == 0:
		whose = " of its projects"
	case shared:
		slices.Sort(repos)
		whose = " of " + strings.Join(slices.Compact(repos), ", ")
	}
	what := tracker.Describe(lows)
	_, _ = fmt.Fprintf(r.out, "bosun: GitHub rate-limit budget%s is low (%s): skipping the %s pass(es)%s until the reset\n",
		ofIdentity(name, shared), what, strings.Join(skipped, ", "), whose)
	r.ev.Raise(events.BudgetLow(name, shared, what))
	return true
}

// ofIdentity says whose budget a line is about: nothing for the default identity, unless it is one of
// several (shared).
func ofIdentity(name string, shared bool) string {
	switch {
	case name != "":
		return " of identity " + name
	case shared:
		return " of the default identity"
	}
	return ""
}
