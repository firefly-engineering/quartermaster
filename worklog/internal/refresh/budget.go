package refresh

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// BudgetWarnings reads GitHub's remaining rate-limit budget, which costs none, and returns one
// line when a resource is below tracker.DefaultBudgetFloor percent of its limit. refresh warns
// and runs anyway, unlike bosun, which skips its passes: the developer invoked it. A Reconciler
// with no GH, or a budget that cannot be read, warns of nothing: the evidence says what failed.
func (r Reconciler) BudgetWarnings(ctx context.Context) []string {
	if r.GH == nil {
		return nil
	}
	budgets, err := tracker.ReadBudgets(ctx, r.GH)
	if err != nil {
		return nil
	}
	lows := budgets.Low(tracker.DefaultBudgetFloor, tracker.Core, tracker.GraphQL, tracker.Search)
	if len(lows) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("GitHub's rate-limit budget is low (%s); refresh ran anyway, and calls it makes may fail until the reset",
		tracker.Describe(lows))}
}
