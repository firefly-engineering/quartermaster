package config

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Expansion is what [Config.Expand] met besides the projects it added.
type Expansion struct {
	// Skipped is one line per listed repo with no checkout, which the wildcard leaves out.
	Skipped []string
	// Failed is the owners whose listing failed: their wildcard adds nothing this tick.
	Failed []OwnerFailure
}

// OwnerFailure is the failed listing of the repos of Owner, the owner of an <owner>/* table.
type OwnerFailure struct {
	Owner string
	Err   error
}

// Key is the projects key the failure belongs to, `<owner>/*`.
func (f OwnerFailure) Key() string { return f.Owner + "/*" }

// Expand returns c with every <owner>/* table turned into one project per listed repo, in
// Projects, which is where every pass reads them. The listing is live, each call: lister gives
// the owner's unarchived repos, and a repo with no checkout (hasCheckout of its Checkout path
// reports false) is left out and reported in Expansion.Skipped, since dispatch needs it.
//
// An explicit owner/repo table wins over the wildcard for that repo, whole: the two are never
// merged. Repos match case-insensitively, as GitHub's names do. A wildcard's limits apply to each
// of its repos, as an explicit table's do to its own. A listing that fails leaves that owner's
// repos out and is reported in Expansion.Failed; the other owners are still listed.
//
// c itself is left as it was. With no wildcard, lister is not called.
func (c Config) Expand(ctx context.Context, lister tracker.RepoLister, hasCheckout func(dir string) bool) (Config, Expansion) {
	var ex Expansion
	if len(c.Wildcards) == 0 {
		return c, ex
	}
	out := c
	out.Projects = maps.Clone(c.Projects)
	if out.Projects == nil {
		out.Projects = map[string]Project{}
	}
	out.FromWildcard = map[string]string{}
	explicit := map[string]bool{}
	for repo := range c.Projects {
		explicit[strings.ToLower(repo)] = true
	}
	for _, owner := range slices.Sorted(maps.Keys(c.Wildcards)) {
		repos, err := lister.ListRepos(ctx, owner)
		if err != nil {
			ex.Failed = append(ex.Failed, OwnerFailure{owner, err})
			continue
		}
		for _, repo := range repos {
			if explicit[strings.ToLower(repo)] {
				continue
			}
			if dir := c.Checkout(repo); !hasCheckout(dir) {
				ex.Skipped = append(ex.Skipped, fmt.Sprintf("%s: no checkout at %s, so projects.%q leaves it out", repo, dir, owner+"/*"))
				continue
			}
			out.Projects[repo] = c.Wildcards[owner]
			out.FromWildcard[repo] = owner
		}
	}
	return out, ex
}
