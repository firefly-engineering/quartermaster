// Package run is the path of a sandboxed worker's run from its report to its PRs (ADR 0025, spec
// §9.2): which records have a run to look at, the report read and checked, the follow-ups, the
// reviewer and its recommendations, the publisher (fetch, gates through package publish, format, sign,
// push, PRs), the change to the record that results, and the removal of the run's checkout.
//
// [Deps.Settle] is the one way in: it takes a record and leaves it written, under the run lock
// (ADR 0028, spec §7). The reconciler (package refresh), `worklog publish` and `worklog reports`
// are its callers, and hold none of a run's fields. The reconciler alone makes three more calls, each
// for the order of a refresh: [Deps.RetryFollowups] before any record is settled, which writes the
// follow-ups owed as Settle does, and [Deps.RemoveCheckout] and [Deps.SweepBookmarks] once a tab is
// closed, which write no record.
//
// Like every package but main, this one reads neither the environment nor the cwd: everything
// comes in through [Deps].
package run

import (
	"context"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Deps is what settling a run needs.
type Deps struct {
	Settings

	Tracker  tracker.Tracker // reads the ticket the reviewer is given; nil is no tracker
	Rex      rex.Client      // calls rex, about a worker's and a reviewer's pane
	JJ, Git  Runner          // run jj and git
	GH       Runner          // runs gh, to publish; nil publishes nothing
	Projects config.Projects // where a run's project is checked out
	// Environment hands over a run's commits, report and recommendations; required.
	Environment environment.Runs
	// Agents lists rex's agents, for a caller that reads them once; nil asks Rex.
	Agents func(context.Context) ([]rex.Agent, error)
}

// Settings is what only a run needs: what the reconciler has no other use for.
type Settings struct {
	// Boxed reports whether a record's run is sandboxed (dispatch.Boxed, over the whole
	// configuration): one whose is has its worker's report file read (report.go). Nil is none.
	Boxed func(*record.Record) bool
	// Publish is a project's publisher gates (config.PublishFor): a sandboxed run's reported
	// changes are published (publish.go). Nil publishes nothing: they wait, awaiting.
	Publish func(repo string) config.Publish
	// Format runs a project's formatter, argv, in dir, for the publisher; nil runs none, and a
	// project that names one has its changes refused.
	Format func(ctx context.Context, dir string, argv []string) error
	// Store holds the records, and Date, YYYY-MM-DD, dates what a run writes on its own. Only a
	// probe needs neither.
	Store *record.Store
	Date  string
	// PublisherDir holds the publisher's own jj repositories, one per git project,
	// <PublisherDir>/<owner>/<repo>, over the checkout's git store (publisher.go), and the
	// repository a jj project's run is fetched through, for the fetch (jjFetchRun). "" has
	// neither: a git project's run, and a clone of a jj one, waits, awaiting.
	PublisherDir string
	// Stages is the stages of a project's runs (config.StagesFor); nil is none but implementing
	// and publishing. A run that owes a review has one whatever this says (Deps.stages).
	Stages func(repo string) config.Stages
	// OptOutLabel is the label that keeps an issue's run from every optional stage; "" is none.
	OptOutLabel string
	// Review dispatches the reviewer of a run with a review stage
	// (dispatch.Dispatcher.Review) and returns its pane; nil dispatches none, and such a run
	// waits, awaiting.
	Review func(ctx context.Context, r dispatch.ReviewRun) (string, error)
	// Respond starts the agent that answers a review's recommendations in the run's checkout
	// (dispatch.Dispatcher.Stage); nil starts none, and such a run waits.
	Respond func(ctx context.Context, r dispatch.StageRun) (dispatch.Started, error)
	// Rework makes the second checkout of a run's rework stage and starts its agent
	// (dispatch.Dispatcher.Rework); nil starts none, and such a run waits.
	Rework func(ctx context.Context, r dispatch.ReworkRun) (dispatch.Started, error)
	// Decisions is what a run may put to a cheap model (decide.go); the zero value asks nothing.
	Decisions Decisions
	// Filer files the issues of a sandboxed worker's follow-ups (followup.go); nil files them
	// on GitHub through GH.
	Filer tracker.Filer
}

// collect is the work of the run in c (dispatch.CheckoutOf): this package reads its files,
// and the commits of a run with a store of its own, in no other way.
func (d Deps) collect(c environment.Placed) environment.Collected {
	return d.Environment.Collect(c)
}
