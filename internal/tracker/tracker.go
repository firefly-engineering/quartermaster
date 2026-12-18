// Package tracker is the issue tracker behind every call `refresh`, `task_dispatch` and the
// dispatcher make (ADR 0013): read an issue's state and body, list a project's
// `ready-for-agent` issues, comment, and set a label or a state.
//
// GitHub, Linear and beadwork (ADR 0017) implement it, each refusing the others' refs. Beadwork is a
// project's private tracker, over the bw CLI run in the project's main checkout. PR state (CI, review, merge)
// is not here: code always lives on GitHub, whatever tracks its work. The one PR fact an issue read carries is
// Issue.PullRequest and Merged, because a note links an issue and a PR alike as `/issues/<n>`,
// so a ref alone does not say which it names.
//
// Like every package but main, this one reads neither the environment nor the cwd: the
// GitHub implementation runs gh through a Runner its caller builds, the Beadwork one runs bw
// through a BeadworkRunner and a Checkout its caller builds, and the Linear one gets its HTTP
// client, endpoint and API keys from its caller.
package tracker

import (
	"context"
	"errors"
	"strconv"
)

// Label is the triage label that marks an issue an agent may pick up.
const Label = "ready-for-agent"

// LabelHuman is the triage label that marks an issue only a human works: an agent never picks
// it up, and a tracker's Ready never lists it.
const LabelHuman = "ready-for-human"

// ErrNotFound is the error of a read of a ref the tracker has no issue for.
var ErrNotFound = errors.New("not found")

// Ref names one issue, PR or task: `owner/repo#N` on GitHub, `<workspace>/<TEAM>-<N>` on Linear
// (ADR 0013), or `beadwork:owner/repo/<task>` on beadwork (ADR 0017). Workspace is set only on a
// Linear ref, Task only on a beadwork one, whose N is 0. The zero Ref is no ref.
type Ref struct {
	Repo      string // owner/repo: a GitHub ref, or the repo a beadwork ref's tasks live in
	Task      string // a beadwork task id, such as bw-a1b2: a beadwork ref
	Workspace string // a Linear workspace's URL key: a Linear ref
	Team      string // a Linear team's key, such as ENG
	N         int
}

// Linear reports whether r is a Linear ref.
func (r Ref) Linear() bool { return r.Workspace != "" }

// Beadwork reports whether r is a beadwork ref.
func (r Ref) Beadwork() bool { return r.Task != "" }

// String is the ref as `owner/repo#N`, `<workspace>/<TEAM>-<N>` for a Linear ref, or
// `beadwork:owner/repo/<task>` for a beadwork one.
func (r Ref) String() string {
	if r.Beadwork() {
		return r.URL()
	}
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
	Reason      Reason    // why it closed, when State is Closed
	ClosedBy    string    // the URL of the commit or PR that closed it, "" when none is recorded
	Labels      []string  // the label names
	Assignees   []string  // the logins it is assigned to; Ready fills it, an Issue read need not
	PullRequest bool      // GitHub: the ref names a PR, not an issue
	Priority    int       // Linear's scale: 1 (urgent) to 4 (low), 0 for none; Ready and Issue fill it. GitHub has none: 0. Beadwork's P0 to P4 map onto it (see Beadwork)
	Comments    []Comment // beadwork: the task's comments, oldest first; Issue fills it, Ready too. GitHub and Linear leave it empty
	Project     string    // Linear: the name of the Linear project it is in, "" for none; Ready and Issue fill it
}

// Comment is one comment on a beadwork task.
type Comment struct {
	Author, Text string // Author is "" when none was recorded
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
	// Beadwork is a list of `bw list` flags and their values, such as `--label backend`
	// `--priority 1`: only --type, --label, --priority and --grep (see CheckBeadworkFilter). Only
	// beadwork reads it, which keeps the tasks `bw list` lists too, so it only narrows. Empty is none.
	Beadwork []string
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
