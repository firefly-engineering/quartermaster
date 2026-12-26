package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// ClosingReviewer ends a reviewer's prompt (the review stage, spec §9.2): the recommendations
// file and its shape. The worklog skill keys the reviewer's instructions off it. It names no
// tool of the worklog: the reviewer runs sandboxed. final is for a run's final review.
func ClosingReviewer(final bool) string {
	return publish.RecommendationsFormat(final) + " Change nothing else. " + send.NoPush + "Then stop."
}

// ReviewRun is a reviewer's run on a sandboxed run's reported changes.
type ReviewRun struct {
	ID     string // the record's id, for errors
	Repo   string // the project, owner/repo
	WS     string // the run's checkout, which the reviewer reads and never writes
	Pane   string // the run's worker's pane, whose tab closes first; "" for none
	Prompt string // what to judge; ClosingReviewer follows it
	Diff   []byte // the changes, written as sandbox.DiffFile in the reviewer's directory
	Docs   []Doc  // the design documents, written under sandbox.DocsDir there
	Tier   string // the reviewer's tier; "" is config.ReviewTier
	// Answered is set for the run's final review alone (publish.FinalReview), and makes it one: the
	// earlier rounds' recommendations with their answers, written as sandbox.AnsweredFile there.
	Answered []byte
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
// earlier review left goes first. The worker's tab, and any of an agent a fresh dispatch of the
// checkout named, closes before, under CloseTab's guards. The reviewer bears the name a fresh
// dispatch of the checkout gives, so refresh closes its tab as it would the worker's. Nobody chose
// it, so its tab is labelled as an unattended dispatch's. It returns the reviewer's pane; it writes
// no record.
func (d Dispatcher) Review(ctx context.Context, r ReviewRun) (string, error) {
	if d.Sandbox.Dir == "" {
		return "", errors.New("no sandbox state directory for the reviewer")
	}
	owner, repo, name := SplitCheckout(r.WS)
	dir := sandbox.ReviewDir(d.Sandbox.Dir, owner+"/"+repo, name)
	out, err := d.launch(ctx, &launch{
		id: r.ID, repo: r.Repo, ws: r.WS, pane: r.Pane, prevWS: r.WS,
		tier: cmp.Or(r.Tier, config.ReviewTier), sandboxed: true, unattended: true, role: config.RoleReview,
		review: dir, prompt: r.Prompt, closing: ClosingReviewer(r.Answered != nil),
		prepare: func(channel.Resolved) (bool, error) { return false, r.writeInto(dir) },
	})
	return out.Pane, err
}

// writeInto makes dir, the reviewer's directory, anew, holding the diff and the design documents.
func (r ReviewRun) writeInto(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, sandbox.DiffFile), r.Diff, 0o444); err != nil {
		return err
	}
	if r.Answered != nil {
		if err := os.WriteFile(filepath.Join(dir, sandbox.AnsweredFile), r.Answered, 0o444); err != nil {
			return err
		}
	}
	for _, doc := range r.Docs {
		rel := filepath.FromSlash(doc.Path)
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("the design document %q is not inside the repository", doc.Path)
		}
		at := filepath.Join(dir, sandbox.DocsDir, rel)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(at, doc.Data, 0o444); err != nil {
			return err
		}
	}
	return nil
}
