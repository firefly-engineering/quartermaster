// Package ghstack is what merging a PR through `gh api` needs, shared by bosun's merge pass and
// the worklog's review: the open PRs of a repo, the stacks they chain into by base to the default
// branch ([Stacks]), whether a chain is one native GitHub stack, and merge-async on its top PR
// ([API.Merge]).
package ghstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GH runs gh with args and returns its standard output. A failing run returns an error that
// names what gh wrote.
type GH = func(ctx context.Context, args ...string) ([]byte, error)

// API reads and merges PRs through gh api.
type API struct {
	run GH
	// Sleep waits d, or until ctx is done: the pacing of merge-async's polling, which tests
	// replace so they run in milliseconds.
	Sleep func(ctx context.Context, d time.Duration) error
	// Poll is the wait between two polls of a merge, and MaxPolls the polls before giving up.
	Poll     time.Duration
	MaxPolls int
}

// New is an API over run, polling a merge every 5 seconds for up to 5 minutes.
func New(run GH) *API {
	return &API{run: run, Sleep: Sleep, Poll: 5 * time.Second, MaxPolls: 60}
}

// Sleep waits d, or until ctx is done.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run runs gh with args, as the API's runner does.
func (g *API) Run(ctx context.Context, args ...string) ([]byte, error) { return g.run(ctx, args...) }

// Get runs `gh api [--paginate] endpoint` and decodes every JSON value it prints: a
// paginated call prints one per page.
func (g *API) Get(ctx context.Context, endpoint string, paginate bool) ([]json.RawMessage, error) {
	args := []string{"api"}
	if paginate {
		args = append(args, "--paginate")
	}
	out, err := g.run(ctx, append(args, endpoint)...)
	if err != nil {
		return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	var pages []json.RawMessage
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return pages, nil
		} else if err != nil {
			return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
		}
		pages = append(pages, raw)
	}
}

// List decodes every page of an array-valued call into one slice.
func List[T any](ctx context.Context, g *API, endpoint string) ([]T, error) {
	pages, err := g.Get(ctx, endpoint, true)
	if err != nil {
		return nil, err
	}
	var all []T
	for _, p := range pages {
		var page []T
		if err := json.Unmarshal(p, &page); err != nil {
			return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
		}
		all = append(all, page...)
	}
	return all, nil
}

// One decodes a call's single object.
func One[T any](ctx context.Context, g *API, endpoint string) (v T, err error) {
	pages, err := g.Get(ctx, endpoint, false)
	if err != nil {
		return v, err
	}
	if len(pages) != 1 {
		return v, fmt.Errorf("gh api %s: want one JSON value, got %d", endpoint, len(pages))
	}
	if err := json.Unmarshal(pages[0], &v); err != nil {
		return v, fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	return v, nil
}

// Label is a label as the API names it.
type Label struct {
	Name string `json:"name"`
}

// Names are the names of ls.
func Names(ls []Label) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Name
	}
	return out
}

// DefaultBranch is the repo's default branch.
func (g *API) DefaultBranch(ctx context.Context, repo string) (string, error) {
	r, err := One[struct {
		DefaultBranch string `json:"default_branch"`
	}](ctx, g, "repos/"+repo)
	if err == nil && r.DefaultBranch == "" {
		err = errors.New("no default branch")
	}
	return r.DefaultBranch, err
}

// OpenPRs lists the repo's open PRs.
func (g *API) OpenPRs(ctx context.Context, repo string) ([]Open, error) {
	type pull struct {
		Number int     `json:"number"`
		URL    string  `json:"html_url"`
		Draft  bool    `json:"draft"`
		Labels []Label `json:"labels"`
		Head   struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	pulls, err := List[pull](ctx, g, "repos/"+repo+"/pulls?state=open&per_page=100")
	if err != nil {
		return nil, err
	}
	out := make([]Open, len(pulls))
	for i, p := range pulls {
		// A head repo that is gone (a deleted fork) is a fork all the same.
		fork := p.Head.Repo == nil || p.Head.Repo.FullName != repo
		out[i] = Open{Number: p.Number, URL: p.URL, Head: p.Head.Ref, Base: p.Base.Ref, HeadSHA: p.Head.SHA,
			Fork: fork, Draft: p.Draft, Labels: Names(p.Labels)}
	}
	return out, nil
}

// Merge merges top and everything beneath it: PUT merge-async on top, which returns
// `{"status":"pending","details":{"uuid":…}}`, then a poll of GET merge-async/<uuid> until its
// status is "merged" (it reads "pending" before). Both shapes were observed on GitHub. The
// failure statuses are not: a status of failed, error, cancelled or conflict, or MaxPolls
// polls with neither, is an error.
func (g *API) Merge(ctx context.Context, repo string, top int) error {
	base := "repos/" + repo + "/pulls/" + strconv.Itoa(top) + "/merge-async"
	out, err := g.run(ctx, "api", "--method", "PUT", base)
	if err != nil {
		return fmt.Errorf("gh api PUT %s: %w", base, err)
	}
	var started struct {
		Details struct {
			UUID string `json:"uuid"`
		} `json:"details"`
	}
	if err := json.Unmarshal(out, &started); err != nil || started.Details.UUID == "" {
		return fmt.Errorf("gh api PUT %s: no details.uuid in %q", base, bytes.TrimSpace(out))
	}
	poll := base + "/" + started.Details.UUID
	for range g.MaxPolls {
		if err := g.Sleep(ctx, g.Poll); err != nil {
			return err
		}
		s, err := One[struct {
			Status string `json:"status"`
		}](ctx, g, poll)
		if err != nil {
			return err
		}
		switch s.Status {
		case "merged":
			return nil
		case "failed", "error", "cancelled", "conflict":
			return fmt.Errorf("merge of #%d: %s", top, s.Status)
		}
	}
	return fmt.Errorf("merge of #%d: still running after %d polls", top, g.MaxPolls)
}

// Stack makes numbers, bottom to top, one native GitHub stack. A 422 saying they "are already
// part of a stack" means a PR is in one already. When an open stack holds a prefix of numbers,
// bottom first, the rest is added on top of it, so a change a later report adds joins it; with
// none left, it is done. Any other stack is an error: adding on top would not follow the chain.
func (g *API) Stack(ctx context.Context, repo string, numbers []int) error {
	_, err := g.run(ctx, appendPRs([]string{"api", "--method", "POST", "repos/" + repo + "/stacks"}, numbers)...)
	if err == nil {
		return nil
	}
	if len(numbers) == 0 || !strings.Contains(err.Error(), "already part of a stack") {
		return fmt.Errorf("gh api POST repos/%s/stacks: %w", repo, err)
	}
	stacks, lerr := g.openStacks(ctx, repo)
	if lerr != nil {
		return lerr
	}
	for _, s := range stacks {
		have := s.numbers()
		if !slices.Contains(have, numbers[0]) {
			continue
		}
		if len(have) > len(numbers) || !slices.Equal(have, numbers[:len(have)]) {
			return fmt.Errorf("stack %d of %s holds %v, not a prefix of %v", s.Number, repo, have, numbers)
		}
		if len(have) == len(numbers) {
			return nil
		}
		add := "repos/" + repo + "/stacks/" + strconv.Itoa(s.Number) + "/add"
		if _, err := g.run(ctx, appendPRs([]string{"api", "--method", "POST", add}, numbers[len(have):])...); err != nil {
			return fmt.Errorf("gh api POST %s: %w", add, err)
		}
		return nil
	}
	return fmt.Errorf("gh api POST repos/%s/stacks: %w, and no open stack holds #%d", repo, err, numbers[0])
}

// appendPRs appends a pull_requests[] field per number to args.
func appendPRs(args []string, numbers []int) []string {
	for _, n := range numbers {
		args = append(args, "-F", "pull_requests[]="+strconv.Itoa(n))
	}
	return args
}

// nativeStack is a native stack as GET repos/{o}/{r}/stacks lists it.
type nativeStack struct {
	Number int  `json:"number"`
	Open   bool `json:"open"`
	PRs    []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

// numbers are the stack's PRs, bottom to top.
func (s nativeStack) numbers() []int {
	out := make([]int, len(s.PRs))
	for i, p := range s.PRs {
		out[i] = p.Number
	}
	return out
}

// openStacks lists the repo's open native stacks.
func (g *API) openStacks(ctx context.Context, repo string) ([]nativeStack, error) {
	all, err := List[nativeStack](ctx, g, "repos/"+repo+"/stacks?per_page=100")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(s nativeStack) bool { return !s.Open }), nil
}

// NativeStack reports whether GET repos/{o}/{r}/stacks lists exactly the PRs numbers, bottom
// to top, as one open native stack. merge-async on the top PR of a chain that is not one would
// merge it into its parent branch, not the default branch.
func (g *API) NativeStack(ctx context.Context, repo string, numbers []int) (bool, error) {
	stacks, err := g.openStacks(ctx, repo)
	if err != nil {
		return false, err
	}
	for _, s := range stacks {
		if slices.Equal(s.numbers(), numbers) {
			return true, nil
		}
	}
	return false, nil
}
