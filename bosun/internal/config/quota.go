package config

import (
	"fmt"
	"math"
)

// Quota is the [quota] table: how bosun paces each account's agent quota (ADR 0020).
type Quota struct {
	// PaceMargin is the fraction of a window's allowance an account may be ahead of the
	// pro-rated line before bosun holds its picks: 0.05 lets it spend 5% of the window more than
	// has elapsed. 0, the default, is the line itself.
	PaceMargin float64 `toml:"pace_margin"`
}

func (q Quota) validate() error {
	if m := q.PaceMargin; math.IsNaN(m) || m < 0 || m > 1 {
		return fmt.Errorf("pace_margin: %v is not a fraction, want 0 to 1", m)
	}
	return nil
}
