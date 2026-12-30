package tracker

import (
	"context"
	"errors"
	"fmt"
)

// Router is a Tracker that sends each call about a ref to the tracker that owns it: a Linear
// ref to Linear, a Jira ref to Jira, a beadwork ref to beadwork, any other to GitHub. A nil side is a tracker that is not available: its refs
// fail with an error, so one tracker's absence fails no other's calls.
type Router struct {
	GitHub, Linear, Jira, Beadwork Tracker
}

var (
	_ Tracker     = Router{}
	_ StatusMover = Router{}

	_ Discusser     = Router{}
	_ PrivacyReader = Router{}
)

// pick is the tracker that owns ref.
func (r Router) pick(ref Ref) (Tracker, error) {
	if ref.Beadwork() {
		if r.Beadwork == nil {
			return nil, errors.New("bw: not available")
		}
		return r.Beadwork, nil
	}
	if ref.Linear() {
		if r.Linear == nil {
			return nil, errors.New("linear: not available")
		}
		return r.Linear, nil
	}
	if ref.Jira() {
		if r.Jira == nil {
			return nil, errors.New("jira: not available")
		}
		return r.Jira, nil
	}
	if r.GitHub == nil {
		return nil, errors.New("gh: not available")
	}
	return r.GitHub, nil
}

// Issue reads ref from its tracker.
func (r Router) Issue(ctx context.Context, ref Ref) (Issue, error) {
	t, err := r.pick(ref)
	if err != nil {
		return Issue{}, err
	}
	return t.Issue(ctx, ref)
}

// Ready is refused: a project, `owner/repo`, `<workspace>/<TEAM>` or `<site>/<KEY>`, does not say whose it is.
// Ask the tracker itself.
func (r Router) Ready(context.Context, string, Filter) ([]Issue, error) {
	return nil, errors.New("tracker router: Ready needs the project's own tracker")
}

// Triage is refused for the same reason as Ready.
func (r Router) Triage(context.Context, string) ([]Issue, error) {
	return nil, errors.New("tracker router: Triage needs the project's own tracker")
}

// Comment comments on ref through its tracker.
func (r Router) Comment(ctx context.Context, ref Ref, body string) error {
	t, err := r.pick(ref)
	if err != nil {
		return err
	}
	return t.Comment(ctx, ref, body)
}

// Comments reads ref's comments through its tracker, which must be a Triager.
func (r Router) Comments(ctx context.Context, ref Ref) ([]Comment, error) {
	t, err := r.pick(ref)
	if err != nil {
		return nil, err
	}
	c, ok := t.(Triager)
	if !ok {
		return nil, fmt.Errorf("%s: its tracker lists no comments", ref)
	}
	return c.Comments(ctx, ref)
}

// Discussion reads ref's comments through its tracker, which must be a Discusser.
func (r Router) Discussion(ctx context.Context, ref Ref) ([]Comment, error) {
	t, err := r.pick(ref)
	if err != nil {
		return nil, err
	}
	d, ok := t.(Discusser)
	if !ok {
		return nil, fmt.Errorf("%s: its tracker does not tell whose its comments are", ref)
	}
	return d.Discussion(ctx, ref)
}

// Private asks GitHub whether repo is private.
func (r Router) Private(ctx context.Context, repo string) (bool, error) {
	p, ok := r.GitHub.(PrivacyReader)
	if !ok {
		return false, errors.New("gh: not available")
	}
	return p.Private(ctx, repo)
}

// SetLabel sets a label on ref through its tracker.
func (r Router) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	t, err := r.pick(ref)
	if err != nil {
		return err
	}
	return t.SetLabel(ctx, ref, label, on)
}

// MoveTo moves ref through its tracker, which must be a StatusMover.
func (r Router) MoveTo(ctx context.Context, ref Ref, status string) error {
	t, err := r.pick(ref)
	if err != nil {
		return err
	}
	m, ok := t.(StatusMover)
	if !ok {
		return fmt.Errorf("%s: its tracker has no statuses to move it to", ref)
	}
	return m.MoveTo(ctx, ref, status)
}

// SetState sets ref's state through its tracker.
func (r Router) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	t, err := r.pick(ref)
	if err != nil {
		return err
	}
	return t.SetState(ctx, ref, state, reason)
}
