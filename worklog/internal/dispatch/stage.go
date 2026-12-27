package dispatch

import (
	"cmp"
	"context"
	"fmt"
	"os"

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
	Pane        string // the pane of the agent before, whose tab closes first; "" for none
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
	Pane, Model, Harness, Session, Account string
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
	if err := checkRunCheckout(r.WS); err != nil {
		return Started{}, err
	}
	out, err := d.launch(ctx, &launch{
		id: r.ID, repo: r.Repo, ws: r.WS, claimed: r.Environment, machine: cmp.Or(r.Machine, d.Config.MainMachine()), pane: r.Pane, prevWS: r.WS,
		tier: r.Tier, previous: r.Previous, sandboxed: true, unattended: true,
		role:  config.RoleRespond,
		files: r.Files, prompt: r.Prompt,
	})
	return out.Started, err
}

// checkRunCheckout refuses a run's checkout ws that is not there: an agent that goes on with the
// run's work would not find it in a new one.
func checkRunCheckout(ws string) error {
	if fi, err := os.Stat(ws); err != nil || !fi.IsDir() {
		return fmt.Errorf("the run's checkout %s is gone", ws)
	}
	return nil
}
