package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingRework ends the prompt of a rework (spec §9.2): a sandboxed worker's closing, whose
// report may keep the first implementation.
func ClosingRework() string {
	return send.ClosingSandboxed() + " " + publish.ReworkFormat()
}

// ReworkRun is the second implementer of a record's run (the rework stage).
type ReworkRun struct {
	Record *record.Record // the run's: its WS is the first implementation's checkout
	Repo   string         // the project, owner/repo
	// Tier and Previous pick the channel, as StageRun's.
	Tier     string
	Previous channel.Previous
	// GitDir and Top are the first implementation's commits, as ReviewRun's.
	GitDir, Top string
	// About is what the prompt says of the first implementation, whose checkout the agent finds at first,
	// after the ticket's own prompt and before ClosingRework.
	About func(first string) string
	Files map[string][]byte // as StageRun's
}

// Rework makes the second checkout of r's record, a clone of the project at trunk whatever the
// project's sandbox_checkout, so it shares no store with the first, and starts a new agent in
// it that may read the first and write nothing of it. The prompt is the one a fresh dispatch of
// the record gives, then r.About. What an earlier try left in the second checkout goes first,
// and a try that fails leaves none. It writes no record.
func (d Dispatcher) Rework(ctx context.Context, r ReworkRun) (Started, error) {
	var none Started
	d, err := d.as(ctx, r.Repo)
	if err != nil {
		return none, err
	}
	rec := r.Record
	first := rec.WS
	on := machineOf(d.Config, rec.Machine)
	at, err := d.spot(on)
	if err != nil {
		return none, err
	}
	if err := at.checkRunCheckout(ctx, first); err != nil {
		return none, fmt.Errorf("the first implementation: %w", err)
	}
	j := job{repo: r.Repo, rec: rec}
	if rec.Ref != (note.Ref{}) {
		j.ref = &rec.Ref
	}
	text, err := d.prompt(ctx, j, "", true)
	if err != nil {
		return none, err
	}
	name := j.name() + reworkSuffix
	ws := checkoutPath(at.root, r.Repo, name)
	if ws == first {
		return none, fmt.Errorf("%s is the first implementation's checkout", ws)
	}
	remove := func() error {
		if at.away {
			return d.removeAway(at, ws, rec.Environment)
		}
		return os.RemoveAll(ws)
	}
	made := false
	l := &launch{
		id: rec.ID, repo: r.Repo, ws: ws, claimed: rec.Environment, machine: on, pane: rec.Pane, paneOn: rec.PaneMachine, prevWS: first,
		tier: r.Tier, previous: r.Previous, sandboxed: true, unattended: true, role: config.RoleRework,
		readOnly: []string{first}, files: r.Files,
		prepare: func(channel.Resolved) (bool, error) {
			made = true
			if err := remove(); err != nil {
				return false, err
			}
			project := d.Config.Projects.Project(r.Repo).Path
			if at.away {
				return false, d.awayClone(ctx, at, project, ws, j.name())
			}
			if d.offHost(PlacedOf(rec, first)) {
				if err := d.takeCommit(ctx, first, r.GitDir, r.Top); err != nil {
					return false, fmt.Errorf("bringing the first implementation to %s: %w", first, err)
				}
			}
			// A git clone starts on a branch: the one the prompt names, as the first's, not the
			// checkout's name.
			_, err := d.cloneWorkspace(ctx, at.m, project, ws, j.name())
			return false, err
		},
	}
	l.claim = func(a launched) error {
		if at := a.line.ReadOnly; len(at) > 0 {
			first = at[0]
		}
		l.prompt = text + "\n\n" + r.About(first) + "\n\n" + ClosingRework()
		return nil
	}
	out, err := d.launch(ctx, l)
	if err != nil {
		// Before prepare, ws is not this try's: an agent of an earlier one may be at work there.
		if !made {
			return none, err
		}
		// An agent that started and was not prompted is idle: its tab goes with the checkout.
		_, repo, wsName := SplitCheckout(ws)
		if _, cerr := d.closeNamed(ctx, at, rec.ID, repo, agentSuffix(wsName), ws); cerr != nil {
			return none, errors.Join(err, cerr)
		}
		return none, errors.Join(err, remove())
	}
	out.Workspace = ws
	return out.Started, nil
}
