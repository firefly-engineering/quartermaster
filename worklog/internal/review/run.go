package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// Runs is what a review does with the run of a record that waits on it (record.ToReview).
type Runs interface {
	// ReviewCopy is where the run's change is read, to be closed once it was.
	ReviewCopy(ctx context.Context, r *record.Record) (run.ReviewCopy, error)
	// PublishReviewed publishes r's run past the gates past, when its changes are still those r says were
	// stopped and no other gate refuses them.
	PublishReviewed(ctx context.Context, date string, r *record.Record, past []string) (a run.Applied, warnings []string, err error)
}

// reviewRun reviews r's run before it is published: tuicr on its whole change, then its comments to a
// new worker, or one question, whose `y` alone publishes. Anything else leaves the record as it is, as
// does a run that is no longer the one that was read.
func (v Reviewer) reviewRun(ctx context.Context, date string, store *record.Store, r *record.Record) (res Result, err error) {
	res = Result{Outcome: Unchanged, Subject: r.ID}
	if v.Runs == nil {
		return res, errors.New("review: no way to read the run")
	}
	change, err := v.Runs.ReviewCopy(ctx, r)
	if err != nil {
		return res, fmt.Errorf("the changes of %s cannot be shown: %w", r.ID, err)
	}
	defer func() { err = errors.Join(err, change.Close()) }()
	if _, err := fmt.Fprint(v.Out, stopped(r)); err != nil {
		return res, err
	}
	if err := v.Attach(ctx, change.Dir, v.tuicr("--revisions", change.Range)); err != nil {
		return res, fmt.Errorf("review.command %q on %s: %w", v.Config.Review.Command[0], r.ID, err)
	}
	sessions, comments, err := v.left(ctx, change.Dir)
	if err != nil {
		return res, err
	}
	if err := unmoved(store, r); err != nil {
		return res, err
	}
	if len(comments) > 0 {
		return v.sendRunBack(ctx, date, store, r, sessions, comments)
	}
	past := passes(r)
	yes, err := v.yes(fmt.Sprintf("publish %s as it is, past the gates it was stopped for (%s)?", r.ID, strings.Join(past, ", ")))
	if err != nil || !yes {
		return res, err
	}
	if err := unmoved(store, r); err != nil {
		return res, err
	}
	a, warnings, err := v.Runs.PublishReviewed(ctx, date, r, past)
	res.Warnings = warnings
	if err != nil {
		return res, err
	}
	res.Outcome, res.Did = Judged, fmt.Sprintf("%s %s %s", a.Item, a.To, publish.Printable(a.Summary))
	if a.Publish == run.PublishDone {
		res.Outcome = Published
	} else {
		res.Warnings = append(res.Warnings, r.ID+" is not published")
	}
	return res, nil
}

// stopped says what r's run is and what stopped it, with the recommendations that publishing it ignores.
func stopped(r *record.Record) string {
	var b strings.Builder
	why := viewmodel.Stopped(r)
	fmt.Fprintf(&b, "%s\n%s\n", publish.Printable(r.Title), publish.Printable(cmp.Or(why, r.Summary)))
	for _, i := range r.Recommendations {
		if i.OpenBlocking(r.ReviewRound) {
			fmt.Fprintf(&b, "- %s\n", publish.Printable(i.String()))
		}
	}
	// Said once: Stopped tells of a missing review where the refusal keeps one.
	f := r.Refusal // ReviewCopy reads no run without one
	told := why != "" && (f.Unreviewed || r.Gate == publish.GateReview && f.Reason != "")
	if !r.Reviewed() && !told {
		b.WriteString("no review of these changes is on record\n")
	}
	return b.String()
}

// passes are the gates that publishing r's run passes.
func passes(r *record.Record) []string {
	f := r.Refusal // ReviewCopy reads no run without one
	return slices.DeleteFunc(slices.Clone(publish.ForceGates), func(g string) bool {
		return g != r.Gate && (g != publish.GateSize || !f.Oversize) && (g != publish.GateReview || !f.Blocking && !f.Unreviewed)
	})
}

// session is one of `tuicr review list`.
type session struct {
	Path string `json:"path"` // of its file, which names it whatever the repository
}

// left are the sessions tuicr keeps of the repository at dir, and their comments: more than one when the
// developer looked at some of its commits alone, and none when they left nothing.
func (v Reviewer) left(ctx context.Context, dir string) (all []session, comments []Comment, err error) {
	if err := v.ask(ctx, &all, "list", "--repo", dir); err != nil {
		return nil, nil, err
	}
	for _, s := range all {
		cs, err := v.comments(ctx, s.Path)
		if err != nil {
			return nil, nil, err
		}
		comments = append(comments, cs...)
	}
	return all, comments, nil
}

// unmoved is an error when r's run is no longer the one read: what was said is about the other.
func unmoved(store *record.Store, r *record.Record) error {
	now, err := store.Get(r.ID)
	if err != nil {
		return err
	}
	if !now.ToReview() || now.Gate != r.Gate || now.Report != r.Report || !now.Refusal.Equal(r.Refusal) {
		return fmt.Errorf("%s changed meanwhile: its review is left alone", r.ID)
	}
	return nil
}

// sendRunBack starts r's run again with the comments. tuicr forgets them then: the same change stopped
// again would otherwise be sent back with them, unasked.
func (v Reviewer) sendRunBack(ctx context.Context, date string, store *record.Store, r *record.Record, sessions []session, comments []Comment) (Result, error) {
	var told strings.Builder
	fmt.Fprintf(&told, "I reviewed it before it is published and left %d comments. Address them, commit, and write your report.\n", len(comments))
	list(&told, comments)
	d, err := v.Fresh.SendBackTold(ctx, date, r.ID, told.String())
	if err != nil {
		return Result{}, fmt.Errorf("not sent back, and the comments are kept for the next review: %w", err)
	}
	res := Result{Outcome: Sent, Comments: len(comments), Pane: d.Pane, Subject: r.ID, Warnings: d.Warnings}
	for _, s := range sessions {
		if _, err := v.Capture(ctx, v.tuicr("review", "clear", "--session", s.Path)); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("tuicr keeps the comments sent: %v", err))
		}
	}
	if _, err := store.Update(ctx, date, tool, r.ID, func(r *record.Record) error {
		r.SetSummary(fmt.Sprintf("review: %d comments sent", len(comments)))
		return nil
	}); err != nil {
		return res, fmt.Errorf("a new agent has the comments in pane %s, but the summary of %s is not updated: %w", d.Pane, r.ID, err)
	}
	return res, nil
}
