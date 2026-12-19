package trackertest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Repos is an in-memory tracker.RepoLister, safe for parallel use. Like gh with --no-archived,
// it leaves an archived repo out of a listing.
type Repos struct {
	mu       sync.Mutex
	repos    map[string]bool // owner/repo -> archived
	fail     map[string]error
	listings []string
}

var _ tracker.RepoLister = (*Repos)(nil)

// NewRepos is a lister with no repos.
func NewRepos() *Repos { return &Repos{repos: map[string]bool{}, fail: map[string]error{}} }

// Add makes each of repos, owner/repo, a live repo.
func (r *Repos) Add(repos ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, repo := range repos {
		r.repos[repo] = false
	}
}

// Archive adds each of repos as an archived repo, which no listing returns.
func (r *Repos) Archive(repos ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, repo := range repos {
		r.repos[repo] = true
	}
}

// Fail makes every listing of owner return err; nil lifts it.
func (r *Repos) Fail(owner string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.fail, owner)
		return
	}
	r.fail[owner] = err
}

// Listings is the owner of each listing made, in order.
func (r *Repos) Listings() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.listings)
}

// ListRepos is the owner's live repos, sorted; an owner with none is an error, as an unknown one
// is to GitHub.
func (r *Repos) ListRepos(_ context.Context, owner string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listings = append(r.listings, owner)
	if err := r.fail[owner]; err != nil {
		return nil, err
	}
	var out []string
	known := false
	for repo, archived := range r.repos {
		if o, _, _ := strings.Cut(repo, "/"); o == owner {
			known = true
			if !archived {
				out = append(out, repo)
			}
		}
	}
	if !known {
		return nil, fmt.Errorf("list repos of %s: no such owner", owner)
	}
	slices.Sort(out)
	return out, nil
}
