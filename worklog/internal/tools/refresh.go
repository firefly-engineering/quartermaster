package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// RefreshInput is refresh's input.
type RefreshInput struct {
	Date string `json:"date,omitempty" jsonschema:"the date that names the commit and a close date, YYYY-MM-DD; today (UTC) when absent; records are not dated, so it picks none"`
}

// RefreshOutput is refresh's result.
type RefreshOutput struct {
	Written
	Applied      []refresh.Applied `json:"applied" jsonschema:"what the evidence proved and refresh changed, in record-id order"`
	SkippedItems []refresh.Skipped `json:"skipped_items" jsonschema:"the records refresh checked and left as they were, and why"`
	Held         []refresh.Held    `json:"held,omitempty" jsonschema:"the sandboxed runs whose publish was held for the signing agent, and why"`
	KeptTabs     []refresh.KeptTab `json:"kept_tabs,omitempty" jsonschema:"the DONE or DROPPED records whose tabs refresh could not close because their agents are working or blocked, once that has lasted longer than the configured time"`
	Rituals      []ritual.State    `json:"rituals,omitempty" jsonschema:"every configured ritual's state, as the rituals tool returns it; absent when none is configured"`
	Warnings     []string          `json:"warnings,omitempty" jsonschema:"one line each: a project's tracker that could not list its triage candidates (ADR 0018), a project's private tracker (ADR 0017) that is not guarded, as a beadwork branch jj would push or another remote carries, whose bw sync failed, or whose task of a DONE item bw would not read or close, or a trust_file that still names a checkout refresh removed, or a deprecated config key; none when all is well"`
}

// refresh reconciles the records with GitHub, Linear, beadwork and rex (spec §6, §11).
// `vault.lock` stays free during Gather for other mutations. The run lock (spec §7) is package
// run's, held by the plan until the mutation is written.
func (d Deps) refresh(ctx context.Context, in RefreshInput) (RefreshOutput, error) {
	rec := d.reconciler()
	vault, err := d.vault()
	if err != nil {
		return RefreshOutput{}, err
	}
	date, err := d.dayOf(in.Date)
	if err != nil {
		return RefreshOutput{}, err
	}
	s := d.records()
	rec.Run.Store, rec.Run.Date = s, date
	recs, listErr := s.List(nil) // a record that does not read is a warning: the others are good
	budget := rec.BudgetWarnings(ctx)
	plan := rec.Gather(ctx, recs)
	defer plan.Close()
	if err := plan.Err(); err != nil {
		return RefreshOutput{}, err
	}
	var rituals []ritual.State // checked before the lock, as the plan is gathered
	if rs := d.Config.Rituals; len(rs) > 0 {
		rituals = ritual.CheckAll(ctx, d.Ritual, rs)
	}
	runURL, err := d.ritualRunURL(vault, date)
	if err != nil {
		return RefreshOutput{}, err
	}
	cmdID, err := shellCommandID(vault)
	if err != nil {
		return RefreshOutput{}, err
	}

	var applied []refresh.Applied
	var skipped []refresh.Skipped
	res, err := s.Mutate(ctx, date, "refresh", func(tx *record.Tx) (string, error) {
		var err error
		applied, skipped, err = plan.Apply(tx, date)
		if err != nil {
			return "", err
		}
		head := headline(applied)
		// Records written before every open record had an action get its link now, after the
		// plan: a record it just reopened has one too.
		if n, err := d.backfillRun(tx, cmdID, date); err != nil {
			return "", err
		} else if n > 0 {
			head += fmt.Sprintf("; %d run links", n)
		}
		if rituals == nil {
			return head, nil
		}
		changes, err := ritual.Apply(tx, date, d.Config.Rituals, rituals, runURL)
		if len(changes) > 0 {
			head += "; " + ritualHeadline(changes)
		}
		return head, err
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
	warnings := append(budget, d.Config.Warnings...)
	warnings = append(warnings, rec.PrivateWarnings(ctx)...)
	warnings = append(warnings, plan.Warnings()...)
	if err := plan.KeepRead(); err != nil {
		warnings = append(warnings, err.Error())
	}
	if err := plan.KeepKeptTabs(); err != nil {
		warnings = append(warnings, err.Error())
	}
	if err := plan.KeepBlockedPanes(); err != nil {
		warnings = append(warnings, err.Error())
	}
	if listErr != nil {
		warnings = append(warnings, "records that could not be read: "+listErr.Error())
	}
	if d.Beadwork != nil {
		warnings = append(warnings, d.Beadwork.Warnings()...)
	}
	w := recordWritten(filepath.Join(vault, record.Dir), res)
	return RefreshOutput{Written: Written(w),
		Applied: applied, SkippedItems: skipped, Held: plan.Held(), KeptTabs: plan.KeptTabs(), Rituals: rituals, Warnings: warnings}, nil
}

// reconciler asks GitHub, Linear, rex, jj and git through the commands d resolved. A router
// sends each ref to its tracker; with no Linear built, a Linear ref is skipped with why.
func (d Deps) reconciler() refresh.Reconciler {
	trk := d.router()
	// A run's reviewer and responder write no record: refresh records their panes.
	reviewer := d.dispatcher()
	// router always makes GitHub's a *tracker.GitHub, which reads by what changed.
	changes, _ := trk.GitHub.(tracker.ChangeReader)
	return refresh.Reconciler{
		Watch:        &refresh.Watch{GitHub: changes, Dir: d.CacheDir, Now: d.Now},
		KeptTabs:     &refresh.KeptTabs{Dir: d.StateDir, After: time.Duration(d.Config.Refresh.KeptTabAfter), Now: d.Now},
		BlockedPanes: &refresh.BlockedPanes{Dir: d.StateDir, After: time.Duration(d.Config.Refresh.BlockedAfter), Now: d.Now},
		Tracker:      trk, Rex: d.Host.Rex,
		JJ: refresh.Command("jj", d.Host.JJ), Git: refresh.Command("git", d.Host.Git),
		GH:       ghBudget(d),
		Projects: d.Config.Projects, TrustFiles: d.Config.TrustFiles(), SandboxDir: d.Sandbox.Dir, SandboxAgents: d.Sandbox.Agents, Models: d.Config.Models,
		Sources: trk,
		Run: run.Settings{Harnesses: d.Config.Harness, Publish: d.Config.PublishFor, Stages: d.Config.StagesFor, OptOutLabel: d.Config.Stages.OptOutLabel, Format: d.Format, Store: d.records(),
			PublisherDir: d.PublisherDir, Review: reviewer.Review, Respond: reviewer.Stage, Rework: reviewer.Rework,
			Decisions: run.Decisions{Module: d.Decisions, WorthReworking: d.Config.Decisions.WorthReworking, NothingNew: d.Config.Decisions.NothingNew}},
	}
}

// router sends each ref to its tracker: GitHub through gh, Linear and beadwork when built.
func (d Deps) router() tracker.Router {
	trk := tracker.Router{GitHub: tracker.NewGitHub(d.GHCache.Wrap(refresh.Command("gh", d.Host.GH)))}
	if d.Linear != nil {
		trk.Linear = d.Linear
	}
	if d.Beadwork != nil {
		trk.Beadwork = d.Beadwork
	}
	return trk
}

// ritualRunURL is the function that gives a ritual record's ▶ URL (note.RunURL): the vault's
// Shell commands command run with the record's id. It gives "" when the vault names no command or
// the config no vault name, so a ritual then has no ▶.
func (d Deps) ritualRunURL(vault, date string) (func(id string) string, error) {
	cmdID, err := shellCommandID(vault)
	if err != nil {
		return nil, err
	}
	return func(id string) string {
		if cmdID == "" || d.Config.Vault.Name == "" {
			return ""
		}
		return note.RunURL(d.Config.Vault.Name, cmdID, date, id)
	}, nil
}

// headline sums up a refresh's changes for its commit message.
func headline(applied []refresh.Applied) string {
	if len(applied) == 0 {
		return "no evidence of a change"
	}
	var parts []string
	for _, a := range applied {
		part := a.Item
		if a.From != a.To {
			part += " " + a.From + " to " + a.To
		}
		if a.Status != "" {
			part += " " + a.Status
		}
		if a.Task != "" {
			part += " private task closed"
		}
		switch {
		case a.Tab != "":
			part += " tab " + a.Tab + " closed"
		case a.Pane != "":
			part += " pane " + a.Pane + " dropped"
		}
		if a.Workspace != "" {
			part += " checkout removed"
		}
		if a.PR != "" {
			part += " pr set"
		}
		if a.Blocked != "" {
			part += " " + a.Blocked
		}
		if a.Publish != "" {
			part += " " + a.Publish
		}
		if len(a.Followups) > 0 {
			part += " follow-ups filed"
		}
		if len(a.Forced) > 0 {
			part += " forced past " + strings.Join(a.Forced, ", ")
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// ghBudget is the runner refresh reads the rate-limit budget through; nil when gh was not found,
// so a refresh without gh warns of nothing here.
func ghBudget(d Deps) refresh.Runner {
	if d.Host.GH == nil {
		return nil
	}
	return refresh.Command("gh", d.Host.GH)
}
