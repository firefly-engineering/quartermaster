package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// BeadworkRunner runs bw with args in dir and returns its standard output. A run that fails
// returns an error whose text carries what bw wrote to standard error, which Beadwork passes on
// behind a `bw: ` prefix. dir is always the project's main checkout: bw finds its repository by
// walking up from its working directory to a `.git`, which a fresh jj checkout lacks (ADR 0017).
type BeadworkRunner = func(ctx context.Context, dir string, args ...string) ([]byte, error)

// Checkout is the path of the main checkout of project, an `owner/repo`, where bw runs.
type Checkout = func(project string) (string, error)

// Beadwork is a Tracker over the bw CLI (ADR 0017): the private tracker of a project, whose
// tasks live on a branch of its own repo. It refuses every ref that is not a beadwork one.
//
// bw has no accounts: it records an assignee as free text. Ready's filter can therefore name
// logins, but not Me, which only the caller can resolve.
type Beadwork struct {
	run      BeadworkRunner
	checkout Checkout
}

// NewBeadwork is a Beadwork that runs bw through run, in the directory checkout gives for a
// task's repo. A nil run is a bw that is not available, which every call reports.
func NewBeadwork(run BeadworkRunner, checkout Checkout) *Beadwork {
	return &Beadwork{run: run, checkout: checkout}
}

var _ Tracker = (*Beadwork)(nil)

// beadwork refuses a ref that is not a beadwork one, which bw cannot name.
func beadwork(ref Ref) error {
	if !ref.Beadwork() || !ref.Valid() {
		return fmt.Errorf("bw: %s is not a beadwork ref", ref)
	}
	return nil
}

func (b *Beadwork) bw(ctx context.Context, project string, args ...string) ([]byte, error) {
	if b.run == nil || b.checkout == nil {
		return nil, errors.New("bw: not available")
	}
	dir, err := b.checkout(project)
	if err != nil {
		return nil, fmt.Errorf("bw: %s: %w", project, err)
	}
	out, err := b.run(ctx, dir, args...)
	if err != nil {
		return nil, fmt.Errorf("bw: %w", err)
	}
	return out, nil
}

// bwTask is one task in bw's JSON, from `bw show`, `bw ready` and `bw list` alike.
type bwTask struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Labels      []string `json:"labels"`
	Priority    int      `json:"priority"`
	Assignee    string   `json:"assignee"`
	CloseReason string   `json:"close_reason"`
	Comments    []struct {
		Text   string `json:"text"`
		Author string `json:"author"`
	} `json:"comments"`
}

// priorityOf maps beadwork's priority, 0 (P0, most urgent) to 4, onto Linear's scale, 1 (urgent)
// to 4 (low): P0 urgent, P1 high, P2 medium, and P3 and P4 low. A value outside 0 to 4 is none.
func priorityOf(p int) int {
	if p < 0 || p > 4 {
		return 0
	}
	return min(p+1, 4)
}

// issue is t as an Issue of project.
func (t bwTask) issue(project string) (Issue, error) {
	ref := Ref{Repo: project, Task: t.ID}
	if !ref.Valid() {
		return Issue{}, fmt.Errorf("bw: task id %q is not a beadwork task id", t.ID)
	}
	is := Issue{Ref: ref, Title: t.Title, Body: t.Description, URL: ref.URL(), Labels: t.Labels,
		Priority: priorityOf(t.Priority)}
	switch t.Status {
	case "open", "in_progress", "deferred":
		is.State = Open
	case "closed":
		is.State = Closed
		is.Reason = Reason(strings.ToLower(t.CloseReason))
	default:
		return Issue{}, fmt.Errorf("bw: %s has status %q", ref, t.Status)
	}
	if t.Assignee != "" {
		is.Assignees = []string{t.Assignee}
	}
	for _, c := range t.Comments {
		is.Comments = append(is.Comments, Comment{Author: c.Author, Text: c.Text})
	}
	return is, nil
}

// bwNotFound reports whether err is bw saying it has no such task: `no issue found matching "x"`
// (bw resolves an id it does not know as a prefix or suffix of another) or `issue x not found`.
func bwNotFound(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no issue found matching") || strings.Contains(msg, "not found")
}

// Issue runs `bw show <id> --json`. bw takes a partial id for a task, so a reply for another
// task than ref names is not found.
func (b *Beadwork) Issue(ctx context.Context, ref Ref) (Issue, error) {
	if err := beadwork(ref); err != nil {
		return Issue{}, err
	}
	out, err := b.bw(ctx, ref.Repo, "show", ref.Task, "--json")
	if err != nil {
		if bwNotFound(err) {
			return Issue{}, fmt.Errorf("%s: %w: %w", ref, err, ErrNotFound)
		}
		return Issue{}, err
	}
	var t bwTask
	if err := json.Unmarshal(out, &t); err != nil {
		return Issue{}, fmt.Errorf("bw: %s: %w", ref, err)
	}
	if t.ID != ref.Task {
		return Issue{}, fmt.Errorf("bw: %s is not a task: %w", ref, ErrNotFound)
	}
	return t.issue(ref.Repo)
}

// Ready runs `bw ready --json` in project's main checkout: its open tasks, and its deferred
// ones whose date has passed, that no open task blocks, in bw's order (most urgent first).
// It keeps those labelled Label and never those labelled LabelHuman. Only Filter.Assignees is
// read, naming the assignees to keep; Me is refused, as bw has no accounts to resolve it.
func (b *Beadwork) Ready(ctx context.Context, project string, filter Filter) ([]Issue, error) {
	if !ValidRepo(project) {
		return nil, fmt.Errorf("bw: project %q: want owner/repo", project)
	}
	if slices.Contains(filter.Assignees, Me) {
		return nil, errors.New("bw: cannot resolve the assignee \"me\": bw has no accounts, so name a login")
	}
	out, err := b.bw(ctx, project, "ready", "--json")
	if err != nil {
		return nil, err
	}
	var ts []bwTask
	if err := json.Unmarshal(out, &ts); err != nil { // "null" when none are ready
		return nil, fmt.Errorf("bw: %s: %w", project, err)
	}
	issues := make([]Issue, 0, len(ts))
	for _, t := range ts {
		if !slices.Contains(t.Labels, Label) || slices.Contains(t.Labels, LabelHuman) {
			continue
		}
		if len(filter.Assignees) > 0 && !slices.Contains(filter.Assignees, t.Assignee) {
			continue
		}
		is, err := t.issue(project)
		if err != nil {
			return nil, err
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// exists refuses a ref bw would not take as written: a write with an id bw does not know acts
// on the one task it is a prefix or suffix of, so every write reads the task first.
func (b *Beadwork) exists(ctx context.Context, ref Ref) error {
	if err := beadwork(ref); err != nil {
		return err
	}
	_, err := b.Issue(ctx, ref)
	return err
}

// Comment runs `bw comment <id> <body>`.
func (b *Beadwork) Comment(ctx context.Context, ref Ref, body string) error {
	if err := b.exists(ctx, ref); err != nil {
		return err
	}
	_, err := b.bw(ctx, ref.Repo, "comment", ref.Task, body)
	return err
}

// SetLabel runs `bw label <id> +<label>`, or `-<label>` to remove it.
func (b *Beadwork) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	if label == "" || strings.ContainsAny(label, " \t\n") || strings.HasPrefix(label, "-") || strings.HasPrefix(label, "+") {
		return fmt.Errorf("bw: %s: cannot set label %q", ref, label)
	}
	if err := b.exists(ctx, ref); err != nil {
		return err
	}
	sign := "-"
	if on {
		sign = "+"
	}
	_, err := b.bw(ctx, ref.Repo, "label", ref.Task, sign+label)
	return err
}

// SetState runs `bw reopen <id>`, or `bw close <id>` with --reason.
func (b *Beadwork) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	if state != Open && state != Closed {
		return fmt.Errorf("bw: %s: cannot set state %s", ref, state)
	}
	if err := b.exists(ctx, ref); err != nil {
		return err
	}
	if state == Open {
		_, err := b.bw(ctx, ref.Repo, "reopen", ref.Task)
		return err
	}
	args := []string{"close", ref.Task}
	if reason != "" {
		args = append(args, "--reason", string(reason))
	}
	_, err := b.bw(ctx, ref.Repo, args...)
	return err
}
