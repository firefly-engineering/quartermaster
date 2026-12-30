package config

import (
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// GitHub is the [github] table: how bosun treats GitHub's rate limit.
type GitHub struct {
	// BudgetFloor is the percentage of a resource's rate limit below which bosun skips the passes
	// that use it, for the projects of the GitHub identity whose resource it is, until it resets.
	// Nil is tracker.DefaultBudgetFloor (10); 0 turns the check off.
	BudgetFloor *int `toml:"budget_floor"`
}

// Floor is the floor in percent, the default when unset.
func (g GitHub) Floor() int {
	if g.BudgetFloor == nil {
		return tracker.DefaultBudgetFloor
	}
	return *g.BudgetFloor
}

func (g GitHub) validate() error {
	if f := g.BudgetFloor; f != nil && (*f < 0 || *f > 100) {
		return fmt.Errorf("budget_floor: %d is not a percentage, want 0 to 100", *f)
	}
	return nil
}
