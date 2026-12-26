package dispatch

import (
	"cmp"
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
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingReviewer ends a reviewer's prompt (the review stage, spec §9.2): the recommendations
// file and its shape. The worklog skill keys the reviewer's instructions off it. It names no
// tool of the worklog: the reviewer runs sandboxed.
func ClosingReviewer() string {
	return publish.RecommendationsFormat() + " Change nothing else. " + send.NoPush + "Then stop."
}

// ReviewRun is a reviewer's run on a sandboxed run's reported changes.
type ReviewRun struct {
	Repo   string // the project, owner/repo
	WS     string // the run's checkout, which the reviewer reads and never writes
	Pane   string // the run's worker's pane, whose tab closes first; "" for none
	Prompt string // what to judge; ClosingReviewer follows it
	Diff   []byte // the changes, written as sandbox.DiffFile in the reviewer's directory
	Docs   []Doc  // the design documents, written under sandbox.DocsDir there
	Tier   string // the reviewer's tier; "" is config.ReviewTier
}

// Doc is a design document as trunk has it: its slash-separated path in the repository, and its
// content.
type Doc struct {
	Path string
	Data []byte
}

// Review starts a reviewer on r (the review stage, spec §9.2): a fresh agent of tier r.Tier on
// a sandboxed channel only, in its own directory (sandbox.ReviewDir) holding the diff and the
// design documents, with the run's checkout granted read-only and no GitHub route. What an
// earlier review left goes first. The worker's tab closes before, under CloseTab's guards, and the
// reviewer bears the name a fresh dispatch of the checkout gives, so refresh closes its tab as it
// would the worker's. It returns the reviewer's pane; it writes no record.
func (d Dispatcher) Review(ctx context.Context, r ReviewRun) (string, error) {
	project := d.Config.Projects.Project(r.Repo).Path
	switch {
	case project == "":
		return "", fmt.Errorf("the checkout of %s is not known", r.Repo)
	case d.Host.Rex.Run == nil:
		return "", errors.New("rex not found on PATH")
	case d.Sandbox.Dir == "":
		return "", errors.New("no sandbox state directory for the reviewer")
	}
	cfg := d.Config
	cfg.Models = sandboxedModels(cfg)
	on, err := channel.Resolver{Config: cfg, Meter: d.Meter}.Tier(ctx, r.Repo, cmp.Or(r.Tier, config.ReviewTier), channel.Previous{})
	if err != nil {
		return "", fmt.Errorf("the reviewer runs sandboxed: %w", err)
	}
	harness := on.Harness
	if harness.Sandbox == "" {
		return "", fmt.Errorf("the reviewer's channel %s is not sandboxed", on)
	}
	c := d.client()
	if r.Pane != "" {
		_, err := CloseTab(ctx, c, c.AgentList, r.Pane, r.WS)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return "", fmt.Errorf("its worker is still running: %s in pane %s is %s", kept.Name, kept.Pane, kept.Status)
		case err != nil:
			return "", err
		}
	}
	owner, repo, name := SplitCheckout(r.WS)
	dir := sandbox.ReviewDir(d.Sandbox.Dir, owner+"/"+repo, name)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, sandbox.DiffFile), r.Diff, 0o444); err != nil {
		return "", err
	}
	for _, doc := range r.Docs {
		rel := filepath.FromSlash(doc.Path)
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("the design document %q is not inside the repository", doc.Path)
		}
		at := filepath.Join(dir, sandbox.DocsDir, rel)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(at, doc.Data, 0o444); err != nil {
			return "", err
		}
	}
	run := sandbox.Run{
		Repo: r.Repo, Project: project, Checkout: r.WS, Name: name, Review: dir,
		Program: harness.SandboxProgram(), Args: on.SandboxArgv(), Account: d.Config.Account[harness.AccountName()],
		Kind: harness.Kind, Harness: on.HarnessName, AccountName: harness.AccountName(), Toolchain: harness.SandboxToolchain,
		Devshells: d.Config.DevshellRefs(r.Repo), Library: d.Config.SandboxDevshell,
	}
	// The profile's launch lock is held until the reviewer has reported its first status.
	unlock, err := d.Sandbox.Lock(ctx, run)
	if err != nil {
		return "", fmt.Errorf("sandboxing the reviewer: %w", err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	argv, err := d.Sandbox.Prepare(ctx, run)
	if err != nil {
		return "", fmt.Errorf("sandboxing the reviewer: %w", err)
	}
	harness.Command = argv[0]
	ws, _, err := send.ProjectWorkspace(ctx, c, d.Config.Projects, r.Repo)
	if err != nil {
		return "", err
	}
	taken, err := d.agentNames(ctx)
	if err != nil {
		return "", err
	}
	agent := send.AgentName(repo, strings.TrimPrefix(name, wsPrefix), taken)
	pane, err := send.Start(ctx, c, harness, argv[1:], ws.ID, dir, agent, agent, refused)
	release()
	if err != nil {
		return "", err
	}
	if err := c.AgentPrompt(ctx, pane, harness.Prompt(r.Prompt+"\n\n"+ClosingReviewer())); err != nil {
		return "", fmt.Errorf("%w; the reviewer's tab, pane %s, is left in place", err, pane)
	}
	return pane, nil
}

// sandboxedModels is cfg's models with only their channels on a sandboxed harness. Every model
// stays, so the ranks hold; one left with none has nothing to resolve to.
func sandboxedModels(cfg config.Config) []config.Model {
	out := make([]config.Model, len(cfg.Models))
	for i, m := range cfg.Models {
		out[i] = config.Model{Name: m.Name}
		for _, ch := range m.Channels {
			if cfg.Sandboxed(ch) {
				out[i].Channels = append(out[i].Channels, ch)
			}
		}
	}
	return out
}
