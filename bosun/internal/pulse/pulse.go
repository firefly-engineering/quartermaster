// Package pulse is bosun's last step of a tick (docs/bosun.md, The pulse, ADR 0022): it reads
// each configured account's budget from the Meter and, with the `[dispatch] max` cap, tells the
// worklog's `pulse` verb, which brings the pulse up to date on each surface that is on.
// The worklog counts the records and decides the verdict; bosun brings the cap and the budgets.
package pulse

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// Notes is the worklog's client as the pulse uses it.
type Notes interface {
	Rituals(ctx context.Context) (worklog.Rituals, error)
	Pulse(ctx context.Context, p worklog.Pulse) (worklog.PulseResult, error)
}

// Budgets reads an account's budget; quota.Meter is one.
type Budgets interface {
	Budget(ctx context.Context, a quota.Account) quota.Budget
}

// Pass writes the pulse.
type Pass struct {
	Notes   Notes
	Budgets Budgets // nil reads none
	Cap     int     // [dispatch] max, 0 when none is set
	Out     io.Writer
}

// Run tells the worklog the cap and every configured quota's budget. The quotas are those the
// worklog's channels draw on (ADR 0024), whether or not a tier reaches one. When the worklog
// cannot say which, the pulse is written with no budgets and Out says why: the pipeline is still
// worth showing. Out says too when the worklog could not keep the budgets for its terminal
// dashboard. The worklog's own failure is returned.
func (p Pass) Run(ctx context.Context) error {
	in := worklog.Pulse{Cap: p.Cap}
	rs, err := p.Notes.Rituals(ctx)
	if err != nil {
		if _, werr := fmt.Fprintf(p.Out, "pulse: no budgets, the quotas are unknown: %v\n", err); werr != nil {
			return werr
		}
	}
	if p.Budgets != nil {
		for _, a := range quotas(rs) {
			in.Budgets = append(in.Budgets, budget(a, p.Budgets.Budget(ctx, a)))
		}
	}
	res, err := p.Notes.Pulse(ctx, in)
	if err != nil {
		return fmt.Errorf("pulse: %w", err)
	}
	if res.NotKept != "" {
		_, err = fmt.Fprintf(p.Out, "pulse: its budgets were not kept for worklog dash: %s\n", res.NotKept)
	}
	return err
}

// quotas lists the paced quotas the channels of rs's models draw on, once each, as the account
// the meter reads, in order. The harness of a channel gives the kind.
func quotas(rs worklog.Rituals) []quota.Account {
	var out []quota.Account
	for _, m := range rs.Models {
		for _, ch := range m.Channels {
			kind := rs.Harnesses[ch.Harness].Kind
			if !quota.Paced(kind) {
				continue
			}
			a := quota.Account{Name: ch.Quota.Account, Kind: kind, Pool: ch.Quota.Pool}
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	slices.SortFunc(out, func(a, b quota.Account) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Kind, b.Kind))
	})
	return out
}

func budget(a quota.Account, b quota.Budget) worklog.Budget {
	out := worklog.Budget{Account: a.Name, Pool: a.Pool, Failed: b.Failed}
	switch b.State {
	case quota.Unknown:
		out.Unknown = b.Why
	case quota.Over:
		out.Over = true
	}
	if b.State != quota.Unknown {
		out.Taken = b.Taken
	}
	for _, u := range b.Windows {
		out.Windows = append(out.Windows, worklog.Window{Name: u.Name, Used: u.Used, Elapsed: u.Elapsed, Reset: u.Reset})
	}
	return out
}
