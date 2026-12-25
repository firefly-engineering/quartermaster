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

// skippable runs pass unless the budget check held it.
func skippable(held map[string]bool, name string, pass func() error) error {
	if held[name] {
		return nil
	}
	return pass()
}

// passResources are the GitHub rate-limit resources each pass draws on: the merge pass reads and
// merges through gh api; the dispatch pass lists issues, which gh answers through GraphQL and
// search, and reads PRs.
var passResources = map[string][]tracker.Resource{
	"refresh":    {tracker.Core, tracker.GraphQL},
	"auto-merge": {tracker.Core, tracker.GraphQL},
	"dispatch":   {tracker.Core, tracker.GraphQL, tracker.Search},
}

// holdForBudget reads GitHub's remaining rate-limit budget, which costs none, before the passes,
// and returns the passes to skip: those that draw on a resource below [github] budget_floor. It
// prints one line and raises one event for the hold, which belongs to no project: its item is
// one of the note's `## Bosun` section (spec §4.1). It clears the event once every resource is
// above the floor. A budget it cannot read holds nothing and changes no event: the passes run,
// as they did before the check.
func (r *run) holdForBudget(ctx context.Context) map[string]bool {
	cfg, h, stdout, ev := r.cfg, r.host, r.out, r.ev
	floor := cfg.GitHub.Floor()
	var active []string // the passes that call GitHub
	for _, name := range []string{"refresh", "auto-merge", "dispatch"} {
		repos := projectsWith(cfg, func(p config.Project) bool {
			switch name {
			case "refresh":
				return p.AutoMerge != nil || p.Dispatch != nil
			case "auto-merge":
				return p.AutoMerge != nil
			}
			return p.Dispatch != nil
		})
		if len(repos) == 0 {
			continue
		}
		active = append(active, name)
	}
	if floor == 0 || len(active) == 0 {
		return nil // nothing to protect
	}
	gh, err := h.LookPath("gh")
	if err != nil {
		return nil // nothing to check with: the passes report a missing gh
	}
	budgets, err := tracker.ReadBudgets(ctx, runner(gh, h.Environ))
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "bosun: GitHub rate-limit budget unknown, running the passes: %v\n", err)
		return nil
	}
	held := map[string]bool{}
	var lows []tracker.Low
	for _, name := range active {
		if l := budgets.Low(floor, passResources[name]...); len(l) > 0 {
			held[name] = true
			for _, x := range l {
				if !slices.ContainsFunc(lows, func(y tracker.Low) bool { return y.Resource == x.Resource }) {
					lows = append(lows, x)
				}
			}
		}
	}
	if len(lows) == 0 {
		ev.Clear(events.Budget, "")
		return nil
	}
	what := tracker.Describe(lows)
	_, _ = fmt.Fprintf(stdout, "bosun: GitHub rate-limit budget is low (%s): skipping the %s pass(es) until the reset\n",
		what, strings.Join(slices.Sorted(maps.Keys(held)), ", "))
	ev.Raise(events.BudgetLow(what))
	return held
}
