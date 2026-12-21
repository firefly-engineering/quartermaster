package tools

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/ghstack"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/review"
)

// Review is `worklog review <id>`, the program of the tab a send on an IN_REVIEW record opens
// (spec §9.1): tuicr on the record's PR in this terminal, then the comments to the worker, or a
// merge asked for on in and out. date, "" for today (UTC), names the commit of the update. Not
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
	dd := dispatch.Dispatcher{Config: d.Config, Meter: d.Meter, Engine: d.engine(), Rex: d.Rex, JJ: d.JJ, Git: d.Git, Env: d.Env, Sandbox: d.Sandbox}
	if d.Beadwork != nil { // a nil *SyncedBeadwork in the interface would not be nil
		dd.Beadwork = d.Beadwork
	}
	v := review.Reviewer{
		Config: d.Config, Engine: d.engine(), Rex: d.Rex, Env: d.Env,
		Attach: d.Act, Capture: d.Capture, Fresh: dd, In: in, Out: out,
	}
	if d.GH != "" {
		// Not through the ETag cache: a merge reads the PRs as they are now.
		v.GH = ghstack.New(func(ctx context.Context, args ...string) ([]byte, error) {
			b, err := command.Run(ctx, d.GH, "", d.Env, args)
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, fmt.Errorf("gh %s: %s", args[0], exit.Message())
			}
			return b, err
		})
	}
	return v.Run(ctx, date, id)
}
