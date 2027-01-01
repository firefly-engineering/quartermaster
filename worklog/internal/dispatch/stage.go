package dispatch

import (
	"context"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingResponder ends the prompt of an implementer that answers a review (the respond stage,
// spec §9.2): a sandboxed worker's closing, whose report also answers every recommendation.
func ClosingResponder() string {
	return send.ClosingSandboxed() + " " + publish.ResponsesFormat()
}

// StageRun is a later stage's agent in a run's checkout, which is there already.
type StageRun struct {
	ID          string // the record's id, for errors
	Repo        string // the project, owner/repo
	WS          string // the run's checkout, where the agent works
	Environment string // the one the run was claimed in, as its record keeps it
	Machine     string // the one it was claimed on, likewise; "" for this one
	// Pane is the pane of the agent before, whose tab closes first; "" for none. PaneMachine is the
	// machine it is on, as its record keeps it: a reviewer's is this one, wherever the run is.
	Pane, PaneMachine string
	// Tier and Previous pick the channel, among the sandboxed ones, as a fresh dispatch of the
	// record would.
	Tier     string
	Previous channel.Previous
	Prompt   string // the whole prompt
	// Files are written into the checkout before the agent starts, by their slash-separated
	// path, each directly under publish.ReportDir.
	Files map[string][]byte
}

// Started is the agent a stage started: what its record keeps of it.
type Started struct {
	// PaneMachine is the machine of Pane, as the record keeps it (record.AgentRun): "" is this one.
	Pane, PaneMachine                                string
	Model, Harness, HarnessVersion, Session, Account string
	// Workspace is the checkout made for the agent, a rework's; "" when it works in the run's.
	Workspace string
	Warnings  []string
}

// Stage starts a new agent on r in the run's checkout, sandboxed as the run's worker was. It
// never reuses a pane or a session: the tab of the agent before, and of any agent a fresh
// dispatch of the checkout named, closes first under CloseTab's guards, and one still running
// refuses. Nobody chose it, so its tab is labelled as an unattended dispatch's. It writes no
// record.
func (d Dispatcher) Stage(ctx context.Context, r StageRun) (Started, error) {
	d, err := d.as(ctx, r.Repo)
	if err != nil {
		return Started{}, err
	}
	on := machineOf(d.Config, r.Machine)
	at, err := d.spot(on)
	if err != nil {
		return Started{}, err
	}
	if err := at.checkRunCheckout(ctx, r.WS); err != nil {
		return Started{}, err
	}
	out, err := d.launch(ctx, &launch{
		id: r.ID, repo: r.Repo, ws: r.WS, claimed: r.Environment, machine: on, pane: r.Pane, paneOn: r.PaneMachine, prevWS: r.WS,
		tier: r.Tier, previous: r.Previous, sandboxed: true, unattended: true, goesOn: true,
		role:  config.RoleRespond,
		files: r.Files, prompt: r.Prompt,
	})
	return out.Started, err
}
