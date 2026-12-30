package config

import (
	"errors"
	"slices"
)

// Triage is the top-level [triage] table: what holds for the triage pass of every project.
type Triage struct {
	// TrustedAuthors are the logins that are the developer's own, or their agents', besides the
	// one gh is authenticated as: only their issues may be settled by a triage agent, and only
	// their comments are taken as the developer's answer (ADR 0027). A Jira account is named by its
	// account id, as `jira:<accountId>` (ADR 0034).
	TrustedAuthors []string `toml:"trusted_authors"`
	// FollowupLabel marks an issue filed from a sandboxed agent's follow-up, which is never the
	// developer's: the tick takes it from `worklog note projects`, not from a file.
	FollowupLabel string `toml:"-"`
}

// validate reports why t is not a triage table.
func (t Triage) validate() error {
	if slices.Contains(t.TrustedAuthors, "") {
		return errors.New("trusted_authors: a login is empty")
	}
	return nil
}
