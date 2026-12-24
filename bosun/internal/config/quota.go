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
	// Grace is the fraction of a window's allowance an account may spend and never be held,
	// however little of the window has elapsed. quota.DefaultGrace by default.
	Grace float64 `toml:"grace"`
}

func (q Quota) validate() error {
	if m := q.PaceMargin; math.IsNaN(m) || m < 0 || m > 1 {
		return fmt.Errorf("pace_margin: %v is not a fraction, want 0 to 1", m)
	}
	if g := q.Grace; math.IsNaN(g) || g < 0 || g > 1 {
		return fmt.Errorf("grace: %v is not a fraction, want 0 to 1", g)
	}
	return nil
}

// Account is an [account.<name>] table in bosun.toml: an optional way to read a claude
// account's usage without a live session (ADR 0020, ADR 0025).
type Account struct {
	// UsageCommand is an optional argv, for a claude account only, that prints status-line JSON
	// (rate_limits) on stdout. Never a shell line; its first word is looked up on PATH.
	UsageCommand []string `toml:"usage_command"`
	// TokenCommand, in place of UsageCommand, is an optional argv that prints the subscription's
	// OAuth token, with which the usage endpoint is read (quota.TokenRunner).
	TokenCommand []string `toml:"token_command"`
}

func (a Account) validate() error {
	if a.UsageCommand != nil && (len(a.UsageCommand) == 0 || a.UsageCommand[0] == "") {
		return errors.New("usage_command: the first word is the program, not empty: leave the key out to use none")
	}
	if a.TokenCommand != nil && (len(a.TokenCommand) == 0 || a.TokenCommand[0] == "") {
		return errors.New("token_command: the first word is the program, not empty: leave the key out to use none")
	}
	if a.UsageCommand != nil && a.TokenCommand != nil {
		return errors.New("usage_command and token_command are two ways to read the same usage: keep one")
	}
	return nil
}
