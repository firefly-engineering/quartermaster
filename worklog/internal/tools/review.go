package tools

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/ghstack"
	"github.com/firefly-engineering/quartermaster/worklog/internal/review"
)

// Review is `worklog review <id>`, the program of the tab a send opens on an IN_REVIEW record, or on
// one whose run is to be reviewed before it is published (spec §9.1): tuicr on the record's PR, or its
// run's change, in this terminal, then the comments to the worker, or a merge or the publish asked for
// on in and out. date, "" for today (UTC), names the commit of the update. Not
// a tool: it blocks on the developer, which an agent never is.
func (d Deps) Review(ctx context.Context, date, id string, in io.Reader, out io.Writer) (review.Result, error) {
	if _, err := d.vault(); err != nil {
		return review.Result{}, err
	}
	if d.Act == nil || d.Capture == nil {
		return review.Result{}, errors.New("review: no way to run tuicr")
	}
	date, err := d.dayOf(date)
	if err != nil {
		return review.Result{}, err
	}
	v := review.Reviewer{
		Config: d.Config, Engine: d.engine(), Host: d.Host, Exe: d.Exe, ClosingFlags: d.ClosingFlags,
		Attach: d.Act, Capture: d.Capture, Fresh: d.dispatcher(), Runs: reviewed{d}, In: in, Out: out,
	}
	host := d.Host
	// One with no PR is a run to review, read through no gh, or Run's to refuse.
	if rec, err := d.records().Get(id); err == nil {
		if pr, err := review.ParsePR(rec.PR); err == nil {
			host = host.For(pr.Ref.Repo)
		}
	}
	if who := host.Identity; !who.Default() {
		if err := host.LoggedIn(ctx); err != nil {
			return review.Result{}, fmt.Errorf("review: %w", err)
		}
		// tuicr reads the PR through gh.
		v.Attach = func(ctx context.Context, dir string, argv []string) error { return d.Act(ctx, dir, who.Argv(argv)) }
		v.Capture = func(ctx context.Context, argv []string) ([]byte, error) { return d.Capture(ctx, who.Argv(argv)) }
	}
	if host.GH != nil {
		// Not through the ETag cache: a merge reads the PRs as they are now.
		v.GH = ghstack.New(func(ctx context.Context, args ...string) ([]byte, error) {
			b, err := host.GH(ctx, "", args...)
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, fmt.Errorf("%s %s: %s", host.Identity.Called("gh"), args[0], exit.Message())
			}
			return b, err
		})
	}
	return v.Run(ctx, date, id)
}
