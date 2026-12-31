// Package run is the path of a sandboxed worker's run from its report to its PRs (ADR 0025, spec
// §9.2): which records have a run to look at, the report read and checked, the run's `stage`
// (ADR 0029), the follow-ups, the reviewer and its recommendations, the rework and responder, the
// publisher (fetch, gates through package publish, format, sign, push, PRs), the change to the
// record that results, and the removal of the run's checkout.
//
// [Deps.Settle] (settle.go) is the one way in: it takes a record and leaves it written, under the
// run lock and with the one check that it is still the record judged (ADR 0028, spec §7). The
// reconciler (package refresh), `worklog publish` and `worklog reports` are its callers, and hold
// none of a run's fields. The reconciler alone also calls [Deps.RetryFollowups] before any record
// is settled (which writes the follow-ups owed as Settle does), [Deps.RemoveCheckout] and
// [Deps.SweepBookmarks] once a tab is closed (which write no record), and warns of what
// [Deps.Unplaced] finds (a run whose environment is not configured).
//
// File roles: outcome.go holds what a run proves of its record and is the one place that turns it
// into fields; report.go reads the worker's report and recommendations.go reads a reviewer's
// recommendations for publish to parse—a run's files and its own store's commits are read only
// through its environment's Collect; docs.go reads trunk's design documents for the reviewer;
// followup.go handles follow-ups and their retry; worker.go handles a worker that stopped;
// publish.go publishes reported changes (fetch, gates from the run's fork point with trunk, a
// first publish rebased onto trunk's head unless it conflicts, format, sign, push, PRs), and
// publisher.go handles a git project through a jj repository of the publisher's own over its
// store; review.go dispatches one reviewer per report, rework.go runs the rework (a second
// implementer in a checkout of its own before any review, and the way back to the first
// implementation), and respond.go dispatches the responder that answers it, each when
// publish.Next says so; conflict.go finds a run whose first publish would conflict with trunk
// and sends it back to its worker; decide.go puts decisions ("worth reworking" and "nothing new") to the
// decision module, each asked once and kept on the record (ADR 0030); diff.go computes the diff
// of the files a run was refused for (for `worklog dash`); reviewcopy.go the repository a stopped run is reviewed in; checkout.go
// and clone.go remove a finished run's checkout—a clone after fetching its commits into the
// project and abandoning those only the run keeps, with the sweep of stale fetch-back bookmarks.
//
// Like every package but main, this one reads neither the environment nor the cwd: everything
// comes in through [Deps].
package run

import (
	"context"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Deps is what settling a run needs.
type Deps struct {
	Settings

	Tracker tracker.Tracker // reads the ticket the reviewer is given; nil is no tracker
	Rex     rex.Client      // calls this machine's rex, about a worker's and a reviewer's pane
	// Machines are the rex clients of the machines that are not this one, by their names.
	Machines map[string]rex.Client
	Projects config.Projects // where a run's project is checked out
	// Environment hands over a run's commits, report and recommendations; required.
	Environment environment.Runs
	// Servers is Rex and Machines for a caller that reads each one's agents once; nil asks them anew.
	Servers *machine.Servers
}

// Settings is what only a run needs: what the reconciler has no other use for.
type Settings struct {
	// Published reports whether a record's run is published from outside (dispatch.Published, over the
	// whole configuration): one that is has its worker's report file read (report.go). Nil is none.
	Published func(*record.Record) bool
	// Away reports whether ws, a checkout of a record, its run's or its spare one, is on another machine
	// (dispatch.Away), so that its path is none here, and PaneAway whether a record's pane is
	// (dispatch.PaneAway). Nil is none.
	Away     func(rec *record.Record, ws string) bool
	PaneAway func(*record.Record) bool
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
	// HeldAfter is how long a publish may be held for the signing agent before it is the developer's to
	// resolve; config.DefaultHeldAfter when <= 0. The hold is timed by Store's clock.
	HeldAfter time.Duration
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
	// SendBack sends a run whose first publish would conflict with trunk back to its worker
	// (dispatch.Dispatcher.SendBackConflict); nil sends none, and such a run waits.
	SendBack func(ctx context.Context, date string, c dispatch.ConflictRun) (dispatch.Result, error)
	// Decisions is what a run may put to a cheap model (decide.go); the zero value asks nothing.
	Decisions Decisions
	// Filer files the issues of a sandboxed worker's follow-ups (followup.go); nil files them
	// on GitHub through gh, as the identity of the repo they are filed in.
	Filer tracker.Filer
	// Programs gives the programs for the work of a project, owner/repo, under its GitHub identity; nil gives
	// none. Every caller resolves a project's programs through [Settings.ProgramsFor] (and under within this
	// package), so nothing runs as an identity by omission.
	Programs func(repo string) Programs
}

// ProgramsFor is the programs for the work of project repo, owner/repo, under its GitHub identity, or zero
// when Programs is nil.
func (s Settings) ProgramsFor(repo string) Programs {
	if s.Programs == nil {
		return Programs{}
	}
	return s.Programs(repo)
}

// Programs run jj, git and gh as one GitHub identity. One that is nil was not found; with no GH nothing is
// published.
type Programs struct{ JJ, Git, GH Runner }

// under is Deps at the work of one project, with the programs of that project's identity. What runs one is a
// method of under, not of Deps, so an entry that did not say whose work it does (as) does not compile.
type under struct {
	Deps
	Programs
}

// as is d at the work of project repo.
func (d Deps) as(repo string) under {
	return under{Deps: d, Programs: d.ProgramsFor(repo)}
}

// asRun is d.as for the project of the run in ws, a checkout.
func (d Deps) asRun(ws string) under { return d.as(dispatch.CheckoutAt(ws).Repo) }

// server is the rex server that has rec's pane.
func (d Deps) server(rec *record.Record) *machine.Server {
	servers := d.Servers
	if servers == nil {
		servers = machine.NewServers(d.Rex, d.Machines)
	}
	if d.PaneAway != nil && d.PaneAway(rec) {
		return servers.On(rec.PaneMachine)
	}
	return servers.On("")
}

// collect is the work of the run in c (dispatch.CheckoutOf): this package reads its files,
// and the commits of a run with a store of its own, in no other way.
func (d Deps) collect(c environment.Placed) environment.Collected {
	return d.Environment.Collect(c)
}
