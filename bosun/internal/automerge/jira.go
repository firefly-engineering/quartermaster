package automerge

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// JiraRef is the Jira ticket a dispatch branch names, `eng-412`, read through the project's Jira
// project (`<site>/<KEY>`): the branch's prefix has to be its key, compared without regard to case (a
// dispatch lowercases it). The error says why the branch maps to no ticket.
func JiraRef(branch string, src *config.JiraSource) (tracker.Ref, error) {
	site, key, err := tracker.ParseJiraProject(src.Project)
	if err != nil {
		return tracker.Ref{}, err
	}
	prefix, n, ok := strings.Cut(branch, "-")
	if ok && strings.EqualFold(prefix, key) {
		ref := tracker.Ref{Site: site, Team: key}
		// Atoi takes a sign and leading zeros, which a key has not.
		if ref.N, err = strconv.Atoi(n); err == nil && strconv.Itoa(ref.N) == n && ref.Valid() {
			return ref, nil
		}
	}
	return tracker.Ref{}, fmt.Errorf("branch %s names no GitHub issue nor a ticket of the project's Jira project %s", branch, src.Project)
}
