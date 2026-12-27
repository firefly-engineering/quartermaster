package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// What pulse did to the page.
const (
	PulseWritten   = "written"
	PulseUnchanged = "unchanged"
	PulseKept      = "kept"
)

// PulseInput is pulse's input: what only bosun knows. The rest the records say.
type PulseInput struct {
	Cap     int           `json:"cap,omitempty" jsonschema:"[dispatch] max, the most agents running at once; 0 or absent when none is set"`
	Budgets []PulseBudget `json:"budgets,omitempty" jsonschema:"each configured account's budget, as bosun reads it"`
}

// PulseBudget is one account's budget.
type PulseBudget struct {
	Account string        `json:"account" jsonschema:"the account's name"`
	Pool    string        `json:"pool,omitempty" jsonschema:"an antigravity account's pool"`
	Unknown string        `json:"unknown,omitempty" jsonschema:"why its usage could not be read; absent when it was"`
	Over    bool          `json:"over,omitempty" jsonschema:"the account is ahead of pace"`
	Windows []PulseWindow `json:"windows,omitempty" jsonschema:"each window's use"`
	Failed  string        `json:"failed,omitempty" jsonschema:"why the last read failed, when the windows are of a kept reading"`
}

// PulseWindow is one window of a budget.
type PulseWindow struct {
	Name    string    `json:"name" jsonschema:"5h or weekly"`
	Used    float64   `json:"used" jsonschema:"the fraction of the allowance spent, 0 to 1"`
	Elapsed float64   `json:"elapsed" jsonschema:"the fraction of the window gone, 0 to 1"`
	Reset   time.Time `json:"reset,omitzero" jsonschema:"when the window renews, RFC 3339; absent when unknown"`
}

// PulseOutput is pulse's result.
type PulseOutput struct {
	Verdict   string `json:"verdict" jsonschema:"AFK ok, quick unblock or design session"`
	Result    string `json:"result" jsonschema:"written (the block changed), unchanged (it says the same, so the page is not touched) or kept (the page has no pulse markers: the developer's layout)"`
	Committed bool   `json:"committed" jsonschema:"the page was committed as one jj change"`
	Skipped   string `json:"skipped,omitempty" jsonschema:"why it was not committed"`
	NotKept   string `json:"budgets_not_kept,omitempty" jsonschema:"why the cap and the budgets could not be kept for worklog dash, which goes on showing the previous ones; the page is up to date all the same"`
}

// pulse rewrites the pulse block of Dashboard.md (ADR 0022) and nothing else on the page: the
// pipeline and what is on the developer from the records, the cap and the budgets from the input.
// A block that differs only in its time is not rewritten, so a tick that changes nothing commits
// nothing. A page not generated yet is created, with the block. The input is kept in the state
// directory for the terminal dashboard (DashboardView), which is no reason to fail when it cannot be.
func (d Deps) pulse(ctx context.Context, in PulseInput) (PulseOutput, error) {
	if _, err := d.vault(); err != nil {
		return PulseOutput{}, err
	}
	rs, err := d.records().List(nil)
	if err != nil && len(rs) == 0 {
		return PulseOutput{}, fmt.Errorf("pulse: %w", err)
	} // a record that does not parse is no reason to leave the pulse stale
	kept := keptPulse{At: d.today(), PulseInput: in}
	p := viewmodel.Of(viewmodel.In{Records: rs, Pulse: kept.model()}).Pulse
	block := dashboard.Render(p)
	result := PulseUnchanged
	res, err := d.engine().MutateFiles(ctx, d.today().Format(time.DateOnly), "pulse",
		func(r engine.Reader) (engine.Plan, error) {
			plan := engine.Plan{Headline: p.Verdict()}
			cur, existed, err := r.Read(dashboard.PageFile)
			if err != nil {
				return engine.Plan{}, err
			}
			if !existed {
				cur = dashboard.Page()
			}
			next, changed := dashboard.WithPulse(cur, block)
			switch {
			case !changed && existed && !dashboard.HasPulse(cur):
				result = PulseKept
			case changed:
				result = PulseWritten
				plan.Writes = append(plan.Writes, engine.Write{Rel: dashboard.PageFile, Src: next})
			default:
				result = PulseUnchanged
			}
			return plan, nil
		})
	if err != nil {
		return PulseOutput{}, fmt.Errorf("pulse: %w", err)
	}
	out := PulseOutput{Verdict: p.Verdict(), Result: result, Committed: res.Committed, Skipped: res.Skipped}
	if err := d.keepPulse(kept); err != nil {
		out.NotKept = err.Error()
	}
	return out, nil
}
