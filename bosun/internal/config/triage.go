package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Triage is the top-level [triage] table: what holds for the triage pass of every project.
type Triage struct {
	// TrustedAuthors are the logins that are the developer's own, or their agents', besides the
	// one gh is authenticated as: only their issues may be settled by a triage agent, and only
	// their comments are taken as the developer's answer (ADR 0027). They are GitHub's: a Jira site's
	// are the worklog's to declare (JiraSource).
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
	for _, a := range t.TrustedAuthors {
		if strings.HasPrefix(a, tracker.JiraAuthor) {
			return fmt.Errorf("trusted_authors: %q is a Jira account: declare it in worklog.toml, as [jira.<site>] trusted_authors; bosun reads it from the worklog", a)
		}
	}
	return nil
}
