// Package run is the path of a sandboxed worker's run from its report to its PRs (ADR 0025, spec
// §9.2): which records have a run to look at, the report read and checked, the follow-ups, the
// reviewer and its recommendations, the publisher (fetch, gates through package publish, format, sign,
// push, PRs) and the change to the record that results. The reconciler (package refresh) asks it,
// per record, what the run proves, and applies what it gets back ([Update]) before it releases
// the run lock ([Hold]). [Deps.Look] is the one way in, for `worklog publish` and `worklog
// reports` too.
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
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Deps is what looking at and publishing a run needs.
type Deps struct {
	Settings

	Tracker  tracker.Tracker // reads the ticket the reviewer is given; nil is no tracker
	Rex      rex.Client      // calls rex, about a worker's and a reviewer's pane
	JJ, Git  Runner          // run jj and git
	GH       Runner          // runs gh, to publish; nil publishes nothing
	Projects config.Projects // where a run's project is checked out
	// SandboxDir is the worklog's sandbox state (package sandbox), where a reviewer's recommendations are.
	// "" has none.
	SandboxDir string
	// Agents lists rex's agents, for a caller that reads them once; nil asks Rex.
	Agents func(context.Context) ([]rex.Agent, error)
}

// Settings is what only a run needs: what the reconciler has no other use for.
type Settings struct {
	// Harnesses are the configured harnesses, by name: a record whose harness sets a sandbox has
	// its worker's report file read (report.go).
	Harnesses map[string]config.Harness
	// Publish is a project's publisher gates (config.PublishFor): a sandboxed run's reported
	// changes are published (publish.go). Nil publishes nothing: they wait, awaiting.
	Publish func(repo string) config.Publish
	// Format runs a project's formatter, argv, in dir, for the publisher; nil runs none, and a
	// project that names one has its changes refused.
	Format func(ctx context.Context, dir string, argv []string) error
	// Store and Date are used by the publisher to record a run's branch names on its record in
	// one engine mutation before the first push (publish.go). Both are required when Publish is
	// set.
	Store *record.Store
	Date  string
	// PublisherDir holds the publisher's own jj repositories, one per git project,
	// <PublisherDir>/<owner>/<repo>, over the checkout's git store (publisher.go). "" has none,
	// and a git project's run waits, awaiting.
	PublisherDir string
	// Stages is the stages of a project's runs (config.StagesFor); nil is none but implementing
	// and publishing.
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
