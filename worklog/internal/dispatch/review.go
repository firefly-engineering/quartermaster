package dispatch

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"path/filepath"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingReviewer ends a reviewer's prompt (the review stage, spec §9.2): the recommendations
// file and its shape. The worklog skill keys the reviewer's instructions off it. It names no
// tool of the worklog: the reviewer runs sandboxed. final is for a run's final review.
func ClosingReviewer(final bool) string {
	return publish.RecommendationsFormat(final) + " Change nothing else. " + send.NoPush + "Then stop."
}

// The files a reviewer is given beside the prompt that names them, in the directory it starts in.
const (
	// DiffFile is the changes under review.
	DiffFile = "diff.patch"
	// AnsweredFile is, for a run's final reviewer, the recommendations of the rounds before it with
	// their answers.
	AnsweredFile = "answered.json"
	// DocsDir is the directory holding the project's design documents as trunk has them, at their
	// paths in the repository.
	DocsDir = "design"
)

// ReviewRun is a reviewer's run on a sandboxed run's reported changes.
type ReviewRun struct {
	ID          string // the record's id, for errors
	Repo        string // the project, owner/repo
	WS          string // the run's checkout, which the reviewer reads and never writes
	Environment string // the one the run was claimed in, as its record keeps it
	Machine     string // the one its checkout is on, likewise; the reviewer works on this one
	// Tree is, for a run on another machine, the copy here of its commits, which the reviewer reads in
	// WS's place; "" for any other. Its path ends as WS does, in the run's project and name.
	Tree string
	Pane string // the pane of the run's agent before, whose tab closes first; "" for none
	// PaneMachine is the machine that pane is on, as its record keeps it.
	PaneMachine string
	Prompt      string // what to judge; ClosingReviewer follows it
	// GitDir is a repository that has the run's commits, and Top the one under review: what WS is brought
	// to first when the run's environment keeps its checkout itself.
	GitDir, Top string
	Diff        []byte // the changes, written as DiffFile in the reviewer's directory
	Docs        []Doc  // the design documents, written under DocsDir there
	Tier        string // the reviewer's tier; "" is config.ReviewTier
	// Answered is set for the run's final review alone (publish.FinalReview), and makes it one: the
	// earlier rounds' recommendations with their answers, written as AnsweredFile there.
	Answered []byte
}

// Doc is a design document as trunk has it: its slash-separated path in the repository, and its
// content.
type Doc struct {
	Path string
	Data []byte
}

// Review starts a reviewer on r (the review stage, spec §9.2): a fresh agent of tier r.Tier on
// a sandboxed channel only, in a directory of its own holding the diff and the
// design documents, with the run's checkout granted read-only and no GitHub route. What an
// earlier review left goes first. The worker's tab, and any of an agent a fresh dispatch of the
// checkout named, closes before, under CloseTab's guards. The reviewer bears the name a fresh
// dispatch of the checkout gives, so refresh closes its tab as it would the worker's. Nobody chose
// it, so its tab is labelled as an unattended dispatch's. It returns the reviewer's pane; it writes
// no record.
func (d Dispatcher) Review(ctx context.Context, r ReviewRun) (string, error) {
	d, err := d.as(ctx, r.Repo)
	if err != nil {
		return "", err
	}
	l := &launch{
		id: r.ID, repo: r.Repo, ws: cmp.Or(r.Tree, r.WS), claimed: r.Environment, pane: r.Pane, paneOn: r.PaneMachine, prevWS: r.WS, workers: r.Machine,
		tier: cmp.Or(r.Tier, config.ReviewTier), sandboxed: true, unattended: true, role: config.RoleReview,
		review: true, prompt: r.Prompt, closing: ClosingReviewer(r.Answered != nil),
	}
	l.prepare = func(channel.Resolved) (_ bool, err error) {
		if l.files, err = r.files(); err != nil {
			return false, err
		}
		if d.offHost(d.placed(l)) {
			if err := d.takeCommit(ctx, r.WS, r.GitDir, r.Top); err != nil {
				return false, fmt.Errorf("bringing the run's commits to %s: %w", r.WS, err)
			}
		}
		return false, nil
	}
	out, err := d.launch(ctx, l)
	return out.Pane, err
}

// files is what the reviewer is given: the diff, the answers of a final review and the design
// documents.
func (r ReviewRun) files() (map[string][]byte, error) {
	out := map[string][]byte{DiffFile: r.Diff}
	if r.Answered != nil {
		out[AnsweredFile] = r.Answered
	}
	for _, doc := range r.Docs {
		if !filepath.IsLocal(filepath.FromSlash(doc.Path)) {
			return nil, fmt.Errorf("the design document %q is not inside the repository", doc.Path)
		}
		out[path.Join(DocsDir, doc.Path)] = doc.Data
	}
	return out, nil
}
