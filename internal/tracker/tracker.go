// Package tracker is the issue tracker behind every call `refresh`, `task_dispatch` and the
// dispatcher make (ADR 0013): read an issue's state and body, list a project's
// `ready-for-agent` issues, comment, and set a label or a state.
//
// GitHub and Linear implement it, each refusing the other's refs. PR state (CI, review, merge)
// is not here: code always lives on GitHub, whatever tracks its work. The one PR fact an issue read carries is
// Issue.PullRequest and Merged, because a note links an issue and a PR alike as `/issues/<n>`,
// so a ref alone does not say which it names.
//
// Like every package but main, this one reads neither the environment nor the cwd: the
// GitHub implementation runs gh through a Runner its caller builds, and the Linear one gets
// its HTTP client, endpoint and API keys from its caller.
package tracker

import (
	"context"
	"errors"
	"strconv"
)

// Label is the triage label that marks an issue an agent may pick up.
const Label = "ready-for-agent"

// ErrNotFound is the error of a read of a ref the tracker has no issue for.
var ErrNotFound = errors.New("not found")

// Ref names one issue or PR: `owner/repo#N` on GitHub, or `<workspace>/<TEAM>-<N>` on Linear
// (ADR 0013). Workspace is set only on a Linear ref. The zero Ref is no ref.
type Ref struct {
	Repo      string // owner/repo: a GitHub ref
	Workspace string // a Linear workspace's URL key: a Linear ref
	Team      string // a Linear team's key, such as ENG
	N         int
}

// Linear reports whether r is a Linear ref.
func (r Ref) Linear() bool { return r.Workspace != "" }

// String is the ref as `owner/repo#N`, or `<workspace>/<TEAM>-<N>` for a Linear ref.
func (r Ref) String() string {
	if r.Linear() {
		return r.Workspace + "/" + r.Team + "-" + strconv.Itoa(r.N)
	}
	return r.Repo + "#" + strconv.Itoa(r.N)
}

// State is where an issue stands.
type State int

const (
	Open State = iota + 1
	Closed
	Merged // a GitHub PR merged; an issue is never Merged
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case Closed:
		return "closed"
	case Merged:
		return "merged"
	}
	return "unknown"
}

// Reason is why a closed issue closed, as the tracker recorded it: "" when it recorded none.
// A reason the constants do not name is kept, lowercased.
type Reason string

const (
	Completed  Reason = "completed"
	NotPlanned Reason = "not_planned"
	Duplicate  Reason = "duplicate"
)

// Issue is what a tracker knows of one issue, or of one PR when PullRequest is set.
type Issue struct {
	Ref         Ref
	Title, Body string
	URL         string
	State       State
	Reason      Reason   // why it closed, when State is Closed
	ClosedBy    string   // the URL of the commit or PR that closed it, "" when none is recorded
	Labels      []string // the label names
	Assignees   []string // the logins it is assigned to; Ready fills it, an Issue read need not
	PullRequest bool     // GitHub: the ref names a PR, not an issue
	Priority    int      // Linear: its priority, 1 (urgent) to 4 (low), 0 for none; Ready and Issue fill it. GitHub has none: 0
	Project     string   // Linear: the name of the Linear project it is in, "" for none; Ready and Issue fill it
}

// Me is the login a Filter names the tracker key's own user by: GitHub's `@me`, Linear's
// viewer.
const Me = "me"

// Filter narrows the issues Ready lists. The zero Filter lists them all.
type Filter struct {
	// Assignees passes an issue assigned to any of these logins, Me among them; empty is no
	// assignee filter. A login is a GitHub login, or a Linear user's display name.
	Assignees []string
	// GitHub is a query in GitHub's issue search syntax, such as `label:backend -milestone:Q1`.
	// Only GitHub reads it. Empty is none.
	GitHub string
	// Linear is a Linear IssueFilter as a generic map (what a TOML table decodes to). Only
	// Linear reads it. Empty is none.
	Linear map[string]any
}

// Tracker is one issue tracker. Every method but Ready takes the issue's Ref; Ready takes a
// project: `owner/repo` on GitHub, a team as `<workspace>/<TEAM>` on Linear.
type Tracker interface {
	// Issue reads one issue. A ref the tracker has none for returns an error wrapping
	// ErrNotFound.
	Issue(ctx context.Context, ref Ref) (Issue, error)
	// Ready lists the project's open issues labelled Label that pass filter, in the tracker's
	// order.
	Ready(ctx context.Context, project string, filter Filter) ([]Issue, error)
	// Comment adds a comment.
	Comment(ctx context.Context, ref Ref, body string) error
	// SetLabel adds the label when on, else removes it.
	SetLabel(ctx context.Context, ref Ref, label string, on bool) error
	// SetState opens an issue (reason ignored), or closes it for reason ("" for none).
	// Merged is refused: only a PR merges.
	SetState(ctx context.Context, ref Ref, state State, reason Reason) error
}
