package config

import (
	"errors"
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

// Account is an [account.<name>] table in bosun.toml: an optional command that reads a claude
// account's usage without a live session (ADR 0020, ADR 0025).
type Account struct {
	// UsageCommand is an optional argv, for a claude account only, that prints status-line JSON
	// (rate_limits) on stdout. Never a shell line; its first word is looked up on PATH.
	UsageCommand []string `toml:"usage_command"`
}

func (a Account) validate() error {
	if a.UsageCommand != nil && (len(a.UsageCommand) == 0 || a.UsageCommand[0] == "") {
		return errors.New("usage_command: the first word is the program, not empty: leave the key out to use none")
	}
	return nil
}
