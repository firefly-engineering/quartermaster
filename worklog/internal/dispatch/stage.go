package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingResponder ends the prompt of an implementer that answers a review (the respond stage,
// spec §9.2): a sandboxed worker's closing, whose report also answers every recommendation.
func ClosingResponder() string {
	return send.ClosingSandboxed() + " " + publish.ResponsesFormat()
}

// StageRun is a later stage's agent in a run's checkout, which is there already.
type StageRun struct {
	ID   string // the record's id, for errors
	Repo string // the project, owner/repo
	WS   string // the run's checkout, where the agent works
	Pane string // the pane of the agent before, whose tab closes first; "" for none
	// Tier and Previous pick the channel, among the sandboxed ones, as a fresh dispatch of the
	// record would.
	Tier     string
	Previous channel.Previous
	Prompt   string // the whole prompt
	// Files are written into the checkout before the agent starts, by their slash-separated
	// path, each directly under publish.ReportDir.
	Files map[string][]byte
	// ReadOnly are directories the agent may read beside its checkout.
	ReadOnly []string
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
// refuses. It writes no record.
func (d Dispatcher) Stage(ctx context.Context, r StageRun) (Started, error) {
	var none Started
	project := d.Config.Projects.Project(r.Repo).Path
	switch {
	case project == "":
		return none, fmt.Errorf("the checkout of %s is not known", r.Repo)
	case d.Host.Rex.Run == nil:
		return none, errors.New("rex not found on PATH")
	}
	if fi, err := os.Stat(r.WS); err != nil || !fi.IsDir() {
		return none, fmt.Errorf("the run's checkout %s is gone", r.WS)
	}
	cfg := d.Config
	cfg.Models = sandboxedModels(cfg)
	on, err := channel.Resolver{Config: cfg, Meter: d.Meter}.Tier(ctx, r.Repo, r.Tier, r.Previous)
	if err != nil {
		return none, fmt.Errorf("the run is sandboxed: %w", err)
	}
	harness := on.Harness
	if harness.Sandbox == "" {
		return none, fmt.Errorf("the channel %s is not sandboxed", on)
	}
	if lacks, _ := sandbox.Preflight(d.Config, d.Sandbox.Host.Env, on.HarnessName); len(lacks) > 0 {
		return none, fmt.Errorf("the sandbox preflight fails:\n%s", strings.Join(lacks, "\n"))
	}
	sandboxCheckout := d.Config.Projects.Project(r.Repo).Checkout()
	_, repo, wsName := SplitCheckout(r.WS)
	suffix := agentSuffix(wsName)

	c := d.client()
	if r.Pane != "" {
		_, err := CloseTab(ctx, c, c.AgentList, r.Pane, r.WS)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return none, fmt.Errorf("the agent before is still running: %w", kept)
		case err != nil:
			return none, err
		}
	}
	if _, err := d.closeNamed(ctx, &record.Record{ID: r.ID}, repo, suffix, r.WS); err != nil {
		return none, err
	}
	if err := writeInto(r.WS, r.Files); err != nil {
		return none, err
	}

	s := newSession(&record.Record{}, on, r.WS, false)
	run := sandbox.Run{
		Repo: r.Repo, Project: project, Checkout: r.WS, Name: wsName,
		Shared:  sandboxCheckout == config.CheckoutWorkspace && !IsClone(r.WS),
		Program: harness.SandboxProgram(), Args: on.SandboxArgv(), Account: d.Config.Account[harness.AccountName()],
		Kind: harness.Kind, Harness: on.HarnessName, AccountName: harness.AccountName(), Toolchain: harness.SandboxToolchain,
		Devshells: d.Config.DevshellRefs(r.Repo), Library: d.Config.SandboxDevshell, ReadOnly: r.ReadOnly,
	}
	// The profile's launch lock is held until the agent has reported its first status.
	unlock, err := d.Sandbox.Lock(ctx, run)
	if err != nil {
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	argv, err := d.Sandbox.Prepare(ctx, run)
	if err != nil {
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	harness.Command = argv[0]
	ws, _, err := send.ProjectWorkspace(ctx, c, d.Config.Projects, r.Repo)
	if err != nil {
		return none, err
	}
	taken, err := d.agentNames(ctx)
	if err != nil {
		return none, err
	}
	agent := send.AgentName(repo, suffix, taken)
	label := agent
	if d.Unattended {
		label = send.PrefixTabLabel(d.Config.Dispatch.UnattendedLabelPrefix, label)
	}
	pane, err := send.Start(ctx, c, harness, s.argv(argv[1:]), ws.ID, r.WS, agent, label, refused)
	release()
	if err != nil {
		return none, err
	}
	if err := c.AgentPrompt(ctx, pane, harness.UnattendedPrompt(r.Prompt)); err != nil {
		return none, fmt.Errorf("%w; the agent's tab, pane %s, is left in place", err, pane)
	}
	out := Started{Pane: pane, Model: on.Model, Harness: on.HarnessName, Session: s.id, Account: s.account}
	if w := on.Warning(); w != "" {
		out.Warnings = []string{w}
	}
	return out, nil
}

// writeInto writes files into checkout ws, each directly under publish.ReportDir. The sandboxed
// agent before could have made that directory, or a file in it, a link out of the checkout: the
// directory must be one, and a file is made anew.
func writeInto(ws string, files map[string][]byte) error {
	dir := filepath.Join(ws, publish.ReportDir)
	if fi, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	for name, data := range files {
		path := filepath.Join(ws, filepath.FromSlash(name))
		if filepath.Dir(path) != dir {
			return fmt.Errorf("%s is not directly under %s", name, publish.ReportDir)
		}
		// RemoveAll follows no link, and takes a directory left in the file's place too.
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}
