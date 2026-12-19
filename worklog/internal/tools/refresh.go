package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
)

// RefreshInput is refresh's input.
type RefreshInput struct {
	Date string `json:"date,omitempty" jsonschema:"the note's date, YYYY-MM-DD; today (UTC) when absent"`
}

// RefreshOutput is refresh's result.
type RefreshOutput struct {
	Written
	Applied      []refresh.Applied `json:"applied" jsonschema:"what the evidence proved and refresh changed, in note order"`
	SkippedItems []refresh.Skipped `json:"skipped_items" jsonschema:"the work items refresh checked and left as they were, and why"`
	Rituals      []ritual.State    `json:"rituals,omitempty" jsonschema:"every configured ritual's state, as the rituals tool returns it; absent when none is configured"`
	Warnings     []string          `json:"warnings,omitempty" jsonschema:"one line each: a project's tracker that could not list its triage candidates (ADR 0018), a project's private tracker (ADR 0017) that is not guarded, as a beadwork branch jj would push or another remote carries, whose bw sync failed, or whose task of a DONE item bw would not read or close; none when all is well"`
}

// refresh reconciles the note with GitHub and rex (spec §6, §11). It asks them before it
// takes the note's lock, from a read of the note, then applies what they proved in one write;
// that write also ticks paired checkboxes and derives icons, as every write does, so a refresh
// that proves nothing still settles the note.
func (d Deps) refresh(ctx context.Context, in RefreshInput) (RefreshOutput, error) {
	return d.refreshWith(ctx, in, d.reconciler())
}

// reconciler asks GitHub, Linear, rex, jj and git through the commands d resolved. A router
// sends each ref to its tracker; with no Linear built, a Linear ref is skipped with why.
func (d Deps) reconciler() refresh.Reconciler {
	trk := tracker.Router{GitHub: tracker.NewGitHub(d.GHCache.Wrap(refresh.Command("gh", d.GH, d.Env)))}
	if d.Linear != nil {
		trk.Linear = d.Linear
	}
	if d.Beadwork != nil {
		trk.Beadwork = d.Beadwork
	}
	return refresh.Reconciler{
		Tracker: trk, Rex: rex.New(d.Rex, d.Env),
		JJ: refresh.Command("jj", d.JJ, d.Env), Git: refresh.Command("git", d.Git, d.Env),
		GH:       ghBudget(d),
		Projects: d.Config.Projects,
		Sources:  trk,
		Insert: func(n *note.Note, src []byte, repo, bucket string, u note.ItemUnit) ([]byte, error) {
			return insertItem(n, src, note.Renderer{}, repo, bucket, u)
		},
	}
}

// refreshWith is refresh asking GitHub, rex, jj and git through rec, which tests stand fakes in.
func (d Deps) refreshWith(ctx context.Context, in RefreshInput, rec refresh.Reconciler) (RefreshOutput, error) {
	vault, err := d.vault()
	if err != nil {
		return RefreshOutput{}, err
	}
	date := in.Date
	if date == "" {
		date = d.today().Format(time.DateOnly)
	}
	if !note.IsDate(date) {
		return RefreshOutput{}, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	src, err := os.ReadFile(filepath.Join(vault, date+".md"))
	if errors.Is(err, fs.ErrNotExist) || err == nil && note.Empty(src) {
		return RefreshOutput{}, fmt.Errorf("no note for %s: day_open creates today's", date)
	}
	if err != nil {
		return RefreshOutput{}, err
	}
	n, err := note.Parse(src)
	if err != nil {
		return RefreshOutput{}, fmt.Errorf("the note does not parse: %w", err)
	}
	budget := rec.BudgetWarnings(ctx)
	plan := rec.Gather(ctx, n)
	var rituals []ritual.State // checked before the lock, as the plan is gathered
	if rs := d.Config.Rituals; len(rs) > 0 {
		rituals = ritual.CheckAll(ctx, d.Ritual, rs)
	}

	var applied []refresh.Applied
	var skipped []refresh.Skipped
	_, w, err := d.write(ctx, date, "refresh", func(_ *note.Note, src []byte, r note.Renderer) ([]byte, string, error) {
		out, a, s, err := plan.Apply(src)
		applied, skipped = a, s
		head := headline(a)
		if err != nil || rituals == nil {
			return out, head, err
		}
		out, changes, err := ritual.Apply(out, r, d.Config.Rituals, rituals)
		if len(changes) > 0 {
			head += "; " + ritualHeadline(changes)
		}
		return out, head, err
	})
	if err != nil {
		return RefreshOutput{}, err
	}
	if applied == nil {
		applied = []refresh.Applied{}
	}
	if skipped == nil {
		skipped = []refresh.Skipped{}
	}
	warnings := append(budget, rec.PrivateWarnings(ctx)...)
	warnings = append(warnings, plan.Warnings()...)
	if d.Beadwork != nil {
		warnings = append(warnings, d.Beadwork.Warnings()...)
	}
	return RefreshOutput{Written: w, Applied: applied, SkippedItems: skipped, Rituals: rituals, Warnings: warnings}, nil
}

// headline sums up a refresh's changes for its commit message.
func headline(applied []refresh.Applied) string {
	if len(applied) == 0 {
		return "no evidence of a change"
	}
	var parts []string
	for _, a := range applied {
		part := "^" + a.Item
		if a.From != a.To {
			part += " " + a.From + " to " + a.To
		}
		if a.Status != "" {
			part += " " + a.Status
		}
		switch {
		case a.Task != "":
			part += " private task closed"
		case a.Workspace != "":
			part += " checkout removed"
		case a.Tab != "":
			part += " tab " + a.Tab + " closed"
		case a.Pane != "":
			part += " pane " + a.Pane + " dropped"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// ghBudget is the runner refresh reads the rate-limit budget through; nil when gh was not found,
// so a refresh without gh warns of nothing here.
func ghBudget(d Deps) refresh.Runner {
	if d.GH == "" {
		return nil
	}
	return refresh.Command("gh", d.GH, d.Env)
}
