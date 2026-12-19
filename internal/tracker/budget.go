package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Resource is one of GitHub's separately metered rate-limit resources.
type Resource string

// The resources gh's calls draw on: REST, GraphQL and search have a budget each.
const (
	Core    Resource = "core"
	GraphQL Resource = "graphql"
	Search  Resource = "search"
)

// DefaultBudgetFloor is the percentage of a resource's limit below which a caller that asked
// for the budget holds back its own calls.
const DefaultBudgetFloor = 10

// Budget is what is left of one resource's rate limit.
type Budget struct {
	Limit     int       // the most calls in a window
	Remaining int       // the calls left in this one
	Reset     time.Time // when the window ends and Remaining is Limit again
}

// Below reports whether less than percent of the limit is left. A budget with no limit, as an
// unknown resource reads, is never below.
func (b Budget) Below(percent int) bool {
	return b.Limit > 0 && b.Remaining*100 < b.Limit*percent
}

// Budgets is the budget of each resource GitHub reported.
type Budgets map[Resource]Budget

// Low is a resource whose budget is below the floor.
type Low struct {
	Resource Resource
	Budget   Budget
}

func (l Low) String() string {
	return fmt.Sprintf("%s %d/%d left, resets %s", l.Resource, l.Budget.Remaining, l.Budget.Limit, l.Budget.Reset.UTC().Format("15:04 MST"))
}

// Low returns, in the order given, the resources among rs whose budget is below percent of the
// limit. A resource the budgets do not name is not low.
func (bs Budgets) Low(percent int, rs ...Resource) []Low {
	var lows []Low
	for _, r := range rs {
		if b, ok := bs[r]; ok && b.Below(percent) {
			lows = append(lows, Low{Resource: r, Budget: b})
		}
	}
	return lows
}

// Reset is the latest reset among lows: when every one of them has recovered. The zero time
// when lows is empty.
func Reset(lows []Low) time.Time {
	var t time.Time
	for _, l := range lows {
		if l.Budget.Reset.After(t) {
			t = l.Budget.Reset
		}
	}
	return t
}

// Describe is lows as one phrase, as `core 12/5000 left, resets 14:05 UTC; search ...`.
func Describe(lows []Low) string {
	parts := make([]string, len(lows))
	for i, l := range lows {
		parts[i] = l.String()
	}
	return strings.Join(parts, "; ")
}

// ReadBudgets asks GitHub for the remaining budget of every resource, through `gh api
// rate_limit`, which GitHub does not count against any limit.
func ReadBudgets(ctx context.Context, run Runner) (Budgets, error) {
	if run == nil {
		return nil, fmt.Errorf("gh: not available")
	}
	out, err := run(ctx, "api", "rate_limit")
	if err != nil {
		return nil, fmt.Errorf("gh: rate_limit: %w", err)
	}
	var r struct {
		Resources map[string]struct {
			Limit     int   `json:"limit"`
			Remaining int   `json:"remaining"`
			Reset     int64 `json:"reset"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("gh: rate_limit: %w", err)
	}
	bs := Budgets{}
	for _, name := range []Resource{Core, GraphQL, Search} {
		if v, ok := r.Resources[string(name)]; ok {
			bs[name] = Budget{Limit: v.Limit, Remaining: v.Remaining, Reset: time.Unix(v.Reset, 0)}
		}
	}
	if len(bs) == 0 {
		return nil, fmt.Errorf("gh: rate_limit: no resources in the answer")
	}
	return bs, nil
}
