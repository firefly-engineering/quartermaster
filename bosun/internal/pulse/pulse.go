// Package pulse is bosun's last step of a tick (docs/bosun.md, The pulse, ADR 0022): it reads
// each configured account's budget and tells the worklog to rewrite the dashboard's pulse block.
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

// Run tells the worklog the cap and every configured account's budget. The accounts are those of
// the harnesses the worklog configures, whether or not a tier routes to one. When the worklog
// cannot say which, the pulse is written with no budgets and Out says why: the pipeline is still
// worth showing. The worklog's own failure is returned.
func (p Pass) Run(ctx context.Context) error {
	in := worklog.Pulse{Cap: p.Cap}
	rs, err := p.Notes.Rituals(ctx)
	if err != nil {
		if _, werr := fmt.Fprintf(p.Out, "pulse: no budgets, the harnesses are unknown: %v\n", err); werr != nil {
			return werr
		}
	}
	if p.Budgets != nil {
		for _, a := range accounts(rs) {
			in.Budgets = append(in.Budgets, budget(a, p.Budgets.Budget(ctx, a)))
		}
	}
	if _, err := p.Notes.Pulse(ctx, in); err != nil {
		return fmt.Errorf("pulse: %w", err)
	}
	return nil
}

// accounts lists the paced accounts of rs's harnesses, once per account and pool, in order.
func accounts(rs worklog.Rituals) []quota.Account {
	var out []quota.Account
	for _, h := range rs.Harnesses {
		if !quota.Paced(h.Kind) {
			continue
		}
		a := quota.Account{Name: h.Account, Kind: h.Kind, Pool: h.Pool}
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b quota.Account) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Kind, b.Kind))
	})
	return out
}

func budget(a quota.Account, b quota.Budget) worklog.Budget {
	out := worklog.Budget{Account: a.Name, Pool: a.Pool}
	switch b.State {
	case quota.Unknown:
		out.Unknown = b.Why
	case quota.Over:
		out.Over = true
	}
	for _, u := range b.Windows {
		out.Windows = append(out.Windows, worklog.Window{Name: u.Name, Used: u.Used, Elapsed: u.Elapsed, Reset: u.Reset})
	}
	return out
}
