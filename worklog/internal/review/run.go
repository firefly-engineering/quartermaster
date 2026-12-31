package review

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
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

// reviewRun reviews r's run before it is published: tuicr on its change, then its comments to a
// new worker, or one question, whose `y` alone publishes. Anything else leaves the record as it is, as
// does a run that is no longer the one that was read. One reviewed before shows the answers to the
// comments of then, and opens on what changed since, or on nothing when nothing did: the question
// then offers the whole change too.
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
	view, note := opens(r, change)
	var views []string
	if view != "" {
		views = []string{view}
	}
	if view != change.Range {
		// Comments that did not get through are still there, to be seen before anything is asked.
		_, kept, err := v.left(ctx, change.Dir)
		if err != nil {
			return res, err
		}
		if len(kept) > 0 {
			// tuicr keeps them by the commits they were left on, and shows them on no others: each view opens,
			// so that they can be deleted, and all are said, as one may be on some of the commits alone.
			views = append(views, change.Range)
			var b strings.Builder
			b.WriteString(note + "tuicr still keeps comments of a review that did not get through, which go to the worker unless you delete them there:\n")
			for _, c := range kept {
				b.WriteString("- " + publish.Printable(strings.Join(strings.Fields(c.kept().String()), " ")) + "\n")
			}
			if view == "" {
				b.WriteString("The whole change opens.\n")
			} else {
				b.WriteString("The whole change opens after it.\n")
			}
			note = b.String()
		}
	}
	if _, err := fmt.Fprint(v.Out, stopped(r)+note); err != nil {
		return res, err
	}
	if v.In != nil {
		v.In = bufio.NewReader(v.In) // the question may be asked twice
	}
	past := passes(r)
	question := fmt.Sprintf("publish %s as it is, past the gates it was stopped for (%s)?", r.ID, strings.Join(past, ", "))
	for whole := false; ; views = []string{change.Range} {
		for _, view := range views {
			if err := v.Attach(ctx, change.Dir, v.tuicr("--revisions", view)); err != nil {
				return res, fmt.Errorf("review.command %q on %s: %w", v.Config.Review.Command[0], r.ID, err)
			}
			whole = whole || view == change.Range
		}
		if len(views) > 0 {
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
		}
		keys := " [y/N] "
		if !whole {
			keys = " [y/N, or w to read the whole change first] "
		}
		answer, err := v.answer(question + keys)
		if err != nil {
			return res, err
		}
		if answer == "y" {
			break
		}
		if answer != "w" || whole {
			return res, nil
		}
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

// opens is the range a review of r opens on, "" for none, and what is said of that.
func opens(r *record.Record, change run.ReviewCopy) (view, note string) {
	switch {
	case r.DevReview == nil:
		return change.Range, ""
	case change.SinceErr != nil:
		return change.Range, "What changed since your last review cannot be shown, so the whole change opens: " + publish.Printable(change.SinceErr.Error()) + "\n"
	case change.Since != "":
		return change.Since, "What changed since your last review opens.\n"
	case r.DevReview.Head == r.Refusal.Head:
		return "", "Nothing changed since your last review.\n"
	}
	return "", "Its commits were rewritten since your last review, with the same content.\n"
}

// stopped says what r's run is and what stopped it, with the recommendations that publishing it ignores,
// and the comments of the last review with their answers.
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
	if rv := r.DevReview; rv != nil {
		b.WriteString("the comments of your last review:\n")
		for i, c := range rv.Comments {
			fmt.Fprintf(&b, "%d. %s\n", i+1, publish.Printable(strings.Join(strings.Fields(c.String()), " ")))
		}
		if len(rv.Open()) > 0 {
			b.WriteString("those not answered go back to the worker with any new comment\n")
		}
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
// again would otherwise be sent back with them, unasked. The comments of the last review that have no
// answer go with them, so that none is dropped for a newer one.
func (v Reviewer) sendRunBack(ctx context.Context, date string, store *record.Store, r *record.Record, sessions []session, comments []Comment) (Result, error) {
	var told strings.Builder
	fmt.Fprintf(&told, "I reviewed it before it is published and left %d comments. Address them, commit, and write your report.\n", len(comments))
	list(&told, comments)
	kept := make([]runlog.DevComment, len(comments))
	for i, c := range comments {
		kept[i] = c.kept()
	}
	open := slices.DeleteFunc(r.DevReview.Open(), func(c runlog.DevComment) bool { return slices.Contains(kept, c) })
	if len(open) > 0 {
		numbered := make([]runlog.NumberedComment, len(open))
		for i, c := range open {
			kept = append(kept, c)
			numbered[i] = runlog.NumberedComment{Number: len(kept), DevComment: c}
		}
		told.WriteString("\n" + publish.OpenComments("These are of my review before that, and the last report did not answer them. Address them too", numbered))
	}
	d, err := v.Fresh.SendBackTold(ctx, date, r.ID, told.String(), kept)
	if err != nil {
		return Result{}, fmt.Errorf("not sent back, and the comments are kept for the next review: %w", err)
	}
	res := Result{Outcome: Sent, Comments: len(kept), Pane: d.Pane, Subject: r.ID, Warnings: d.Warnings}
	for _, s := range sessions {
		if _, err := v.Capture(ctx, v.tuicr("review", "clear", "--session", s.Path)); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("tuicr keeps the comments sent: %v", err))
		}
	}
	if _, err := store.Update(ctx, date, tool, r.ID, func(r *record.Record) error {
		r.SetSummary(fmt.Sprintf("review: %d comments sent", len(kept)))
		return nil
	}); err != nil {
		return res, fmt.Errorf("a new agent has the comments in pane %s, but the summary of %s is not updated: %w", d.Pane, r.ID, err)
	}
	return res, nil
}
