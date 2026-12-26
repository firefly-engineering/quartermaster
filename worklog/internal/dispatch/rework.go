package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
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
	// About is what the prompt says of the first implementation, after the ticket's own prompt
	// and before ClosingRework.
	About string
	Files map[string][]byte // as StageRun's
}

// Rework makes the second checkout of r's record, a clone of the project at trunk whatever the
// project's sandbox_checkout, so it shares no store with the first, and starts a new agent in
// it that may read the first and write nothing of it. The prompt is the one a fresh dispatch of
// the record gives, then r.About. What an earlier try left in the second checkout goes first,
// and a try that fails leaves none. It writes no record.
func (d Dispatcher) Rework(ctx context.Context, r ReworkRun) (Started, error) {
	var none Started
	rec := r.Record
	first := rec.WS
	project := d.Config.Projects.Project(r.Repo).Path
	switch {
	case project == "":
		return none, fmt.Errorf("the checkout of %s is not known", r.Repo)
	case d.Host.Rex.Run == nil:
		return none, errors.New("rex not found on PATH")
	}
	if fi, err := os.Stat(first); err != nil || !fi.IsDir() {
		return none, fmt.Errorf("the first implementation's checkout %s is gone", first)
	}
	j := job{repo: r.Repo, rec: rec}
	if rec.Ref != (note.Ref{}) {
		j.ref = &rec.Ref
	}
	text, err := d.prompt(ctx, j, "", true)
	if err != nil {
		return none, err
	}
	// The first implementer's tab goes before the second starts.
	c := d.client()
	if rec.Pane != "" {
		_, err := CloseTab(ctx, c, c.AgentList, rec.Pane, first)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return none, fmt.Errorf("the first implementer is still running: %w", kept)
		case err != nil:
			return none, err
		}
	}
	name := j.name() + reworkSuffix
	ws := checkoutPath(d.Config.Dispatch.WorkspaceRoot, r.Repo, name)
	if ws == first {
		return none, fmt.Errorf("%s is the first implementation's checkout", ws)
	}
	_, repo, _ := strings.Cut(r.Repo, "/")
	// An agent an earlier try left at work there refuses the try.
	if _, err := d.closeNamed(ctx, rec, repo, agentSuffix(name), ws); err != nil {
		return none, err
	}
	if err := os.RemoveAll(ws); err != nil {
		return none, err
	}
	// A git clone starts on a branch: the one the prompt names, as the first's, not the
	// checkout's name.
	if _, err := d.cloneWorkspace(ctx, project, ws, j.name()); err != nil {
		return none, err
	}
	out, err := d.Stage(ctx, StageRun{
		ID: rec.ID, Repo: r.Repo, WS: ws, Tier: r.Tier, Previous: r.Previous, Files: r.Files,
		Prompt: text + "\n\n" + r.About + "\n\n" + ClosingRework(), ReadOnly: []string{first},
	})
	if err != nil {
		// An agent that started and was not prompted is idle: its tab goes with the checkout.
		if _, cerr := d.closeNamed(ctx, rec, repo, agentSuffix(name), ws); cerr != nil {
			return none, errors.Join(err, cerr)
		}
		return none, errors.Join(err, os.RemoveAll(ws))
	}
	out.Workspace = ws
	return out, nil
}
