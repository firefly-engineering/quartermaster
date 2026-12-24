package config

import (
	"errors"
	"slices"
)

// Triage is the top-level [triage] table: what holds for the triage pass of every project.
type Triage struct {
	// TrustedAuthors are the logins that are the developer's own, or their agents', besides the
	// one gh is authenticated as: only their issues may be settled by a triage agent, and only
	// their comments are taken as the developer's answer (ADR 0027).
	TrustedAuthors []string `toml:"trusted_authors"`
}

// validate reports why t is not a triage table.
func (t Triage) validate() error {
	if slices.Contains(t.TrustedAuthors, "") {
		return errors.New("trusted_authors: a login is empty")
	}
	return nil
}
