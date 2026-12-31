package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
)

// RefreshInput is refresh's input.
type RefreshInput struct {
	Date string `json:"date,omitempty" jsonschema:"the date that names the commit and a close date, YYYY-MM-DD; today (UTC) when absent; records are not dated, so it picks none"`
	// SkipIdentities is how bosun holds the projects of a GitHub identity with little rate-limit budget left.
	SkipIdentities []string `json:"skip_identities,omitempty" jsonschema:"GitHub identities, by name, the empty string being the default one, whose projects to leave alone: nothing is asked about their records, which stay as they are, and their triage candidates are not listed; none when absent"`
}

// RefreshOutput is refresh's result.
type RefreshOutput struct {
	Written
	Applied      []refresh.Applied `json:"applied" jsonschema:"what the evidence proved and refresh changed, in record-id order"`
	SkippedItems []refresh.Skipped `json:"skipped_items" jsonschema:"the records refresh checked and left as they were, and why"`
	Held         []refresh.Held    `json:"held,omitempty" jsonschema:"the sandboxed runs whose publish was held for the signing agent, and why"`
	Waits        []refresh.Wait    `json:"waits,omitempty" jsonschema:"the sandboxed runs whose rework, response or rebase waits for its environment to be prepared for the project, which only the developer does"`
	Started      []refresh.Started `json:"started,omitempty" jsonschema:"the sandboxed runs whose agent for a rework, response or rebase this refresh started in a named environment, which is so prepared for the project"`
	KeptTabs     []refresh.KeptTab `json:"kept_tabs,omitempty" jsonschema:"the DONE or DROPPED records whose tabs refresh could not close because their agents are working or blocked, once that has lasted longer than the configured time"`
	// Unanswered is what refresh knows nothing of: bosun raises an event for each (ADR 0018).
	Unanswered []refresh.Unanswered `json:"unanswered,omitempty" jsonschema:"the configured machines that are not this one and whose rex server does not answer, each with its records, which were left as they are; absent when all answer"`
	Rituals    []ritual.State       `json:"rituals,omitempty" jsonschema:"every configured ritual's state, as the rituals tool returns it; absent when none is configured"`
	Warnings   []string             `json:"warnings,omitempty" jsonschema:"one line each: a project's tracker that could not list its triage candidates (ADR 0018), a project's private tracker (ADR 0017) that is not guarded, as a beadwork branch jj would push or another remote carries, whose bw sync failed, or whose task of a DONE item bw would not read or close, or a trust_file that still names a checkout refresh removed, or a run claimed in an environment the config no longer has, or a vm guest that no record accounts for, deleted or not, or a deprecated config key, or a dashboard file with the developer's edits of what is now generated differently, or lacking a view or formula; none when all is well"`
}

// refresh reconciles the records with GitHub, Linear, Jira, beadwork and rex (spec §6, §11).
// `vault.lock` stays free during Gather for other mutations. A run is settled there, and written in
// a mutation of its own under the run lock (spec §7): what is applied here is the rest.
func (d Deps) refresh(ctx context.Context, in RefreshInput) (RefreshOutput, error) {
	vault, err := d.vault()
	if err != nil {
		return RefreshOutput{}, err
	}
	date, err := d.dayOf(in.Date)
	if err != nil {
		return RefreshOutput{}, err
	}
	for _, name := range in.SkipIdentities {
		if _, ok := d.Config.Identity[name]; name != "" && !ok {
			return RefreshOutput{}, fmt.Errorf("skip_identities %q: no [identity.%s]", name, name)
		}
	}
	rec, s := d.reconciler(date), d.records()
	rec.Skip = func(repo string) bool { return slices.Contains(in.SkipIdentities, d.Config.IdentityOf(repo).Name) }
	recs, listErr := s.List(nil) // a record that does not read is a warning: the others are good
	var budget []string
	if !slices.Contains(in.SkipIdentities, "") { // the budget read is the default identity's
		budget = rec.BudgetWarnings(ctx)
	}
	plan := rec.Gather(ctx, recs)
	if err := plan.Err(); err != nil {
		return RefreshOutput{}, plan.Interrupted(err)
	}
	var rituals []ritual.State // checked before the lock, as the plan is gathered
	if rs := d.Config.Rituals; len(rs) > 0 {
		rituals = ritual.CheckAll(ctx, d.Ritual, rs)
	}
	runURL, err := d.ritualRunURL(vault, date)
	if err != nil {
		return RefreshOutput{}, plan.Interrupted(err)
	}
	cmdID, err := d.shellCommandID(vault)
	if err != nil {
		return RefreshOutput{}, plan.Interrupted(err)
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
		if n, err := d.backfillRun(tx, cmdID, date, rec.Skips); err != nil {
			return "", err
		} else if n > 0 {
			head += fmt.Sprintf("; %d run links", n)
		}
		if n, err := backfillPhase(tx, rec.Skips); err != nil {
			return "", err
		} else if n > 0 {
			head += fmt.Sprintf("; %d phases", n)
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
		return RefreshOutput{}, plan.Interrupted(err)
	}
	if applied == nil {
		applied = []refresh.Applied{}
	}
	if skipped == nil {
		skipped = []refresh.Skipped{}
	}
	silent := plan.Unanswered()
	closed, kept, err := rec.CloseRead(ctx, s, date, "refresh", func(r *record.Record) bool {
		return !rec.Skips(r) && !slices.ContainsFunc(silent, func(u refresh.Unanswered) bool { return slices.Contains(u.Items, r.ID) })
	})
	applied = append(applied, closed...)
	for _, k := range kept {
		// An IN_REVIEW record's is skipped by the plan already.
		if !slices.ContainsFunc(skipped, func(s refresh.Skipped) bool { return s.Item == k.Item }) {
			skipped = append(skipped, k)
		}
	}
	warnings := append(budget, d.Config.Warnings...)
	warnings = append(warnings, rec.PrivateWarnings(ctx)...)
	warnings = append(warnings, plan.Warnings()...)
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	warnings = append(warnings, d.keepDashboard(ctx, date)...)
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
	w := recordWritten(filepath.Join(vault, record.Dir), plan.Written(res))
	return RefreshOutput{Written: Written(w),
		Applied: applied, SkippedItems: skipped, Held: plan.Held(), Waits: plan.Waits(), Started: plan.Started(), KeptTabs: plan.KeptTabs(), Unanswered: silent, Rituals: rituals, Warnings: warnings}, nil
}

// reconciler asks GitHub, Linear, rex, jj and git through the commands d resolved, its writes dated
// date. A router sends each ref to its tracker; with no Linear built, a Linear ref is skipped with why.
func (d Deps) reconciler(date string) refresh.Reconciler {
	trk, runs, own := d.router(), d.runs(date), programs(d.Host)
	// router always makes GitHub's a *tracker.GitHub, which reads by what changed.
	changes, _ := trk.GitHub.(tracker.ChangeReader)
	return refresh.Reconciler{
		Watch:        &refresh.Watch{GitHub: changes, Dir: d.CacheDir, Now: d.Now},
		KeptTabs:     &refresh.KeptTabs{Dir: d.StateDir, After: time.Duration(d.Config.Refresh.KeptTabAfter), Now: d.Now},
		BlockedPanes: &refresh.BlockedPanes{Dir: d.StateDir, After: time.Duration(d.Config.Refresh.BlockedAfter), Now: d.Now},
		Tracker:      trk, Rex: runs.Rex, Machines: runs.Machines, JJ: own.JJ, Git: own.Git, GH: own.GH,
		Projects: runs.Projects, TrustFiles: d.Config.TrustFiles(), Environment: runs.Environment, Models: d.Config.Models, Harnesses: d.Config.Harness,
		Sources: trk,
		Run:     runs.Settings,
	}
}

// router sends each ref to its tracker: GitHub through gh, under the identity of the ref's project and
// with that identity's own cached reads, Linear, Jira and beadwork when built.
func (d Deps) router() tracker.Router {
	trk := tracker.Router{GitHub: tracker.NewGitHubAs(func(project string) (string, tracker.Runner) {
		h := d.Host.For(project)
		who := h.Identity
		return who.Name, d.GHCache.WrapAs(who.GHConfigDir, refresh.Command(who.Called("gh"), h.GH))
	})}
	if d.Linear != nil {
		trk.Linear = d.Linear
	}
	if d.Jira != nil {
		trk.Jira = d.Jira
	}
	if d.Beadwork != nil {
		trk.Beadwork = d.Beadwork
	}
	return trk
}

// ritualRunURL is the function that gives the ▶ URL of a ritual's record, or of a choice of profile or view (note.RunURL): the vault's
// Shell commands command run with the record's id. It gives "" when there is no command
// (shellCommandID) or the config no vault name, so a ritual then has no ▶. It is nil when
// Obsidian's surface is off: a ritual then keeps the ▶ it has, as every record does.
func (d Deps) ritualRunURL(vault, date string) (func(id string) string, error) {
	if !d.Config.Shows(config.Obsidian) {
		return nil, nil
	}
	cmdID, err := d.shellCommandID(vault)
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

// headline sums up a refresh's changes for its commit message, but for those a run wrote, whose
// commits have their own.
func headline(applied []refresh.Applied) string {
	var parts []string
	for _, a := range applied {
		if a.Settled {
			continue
		}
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
		if a.Ticket != "" {
			part += " ticket to " + a.Ticket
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
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "no evidence of a change"
	}
	return strings.Join(parts, ", ")
}
