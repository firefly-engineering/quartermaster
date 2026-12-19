package dispatch

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// Quota reads an account's pace; *quota.Meter is one through [quota.Meter.Pace].
type Quota interface {
	Pace(ctx context.Context, a quota.Account) quota.Verdict
}

// paceQuota is the quota hold (ADR 0020): it reads the pace of the account of every harness a
// tier routes to, once per account and pool, and keeps the harnesses of an account ahead of
// pace in r.quotaHold, which holds back the picks and unblocks of the tiers that route there.
// Running agents are untouched. One event `bosun-quota-<account>` says it, cleared once every
// pool of the account read is on pace. Usage that cannot be read holds nothing and changes no
// event; the pass says so, a line per account and pool, once per tick.
func (r *run) paceQuota(ctx context.Context) {
	r.quotaHold = map[string]string{}
	r.quotaTold = map[string]bool{}
	if r.Quota == nil {
		return
	}
	type pool struct{ account, pool string }
	type acct struct {
		over    []string
		unknown bool
	}
	routed := map[string]bool{} // the harnesses some tier routes to
	for _, h := range r.Rituals.Tiers {
		routed[h] = true
	}
	verdicts := map[pool]quota.Verdict{}
	accounts := map[string]*acct{}
	for _, name := range slices.Sorted(maps.Keys(r.Rituals.Harnesses)) {
		h := r.Rituals.Harnesses[name]
		if !routed[name] || !quota.Paced(h.Kind) {
			continue
		}
		k := pool{h.Account, h.Pool}
		v, seen := verdicts[k]
		if !seen {
			v = r.Quota.Pace(ctx, quota.Account{Name: h.Account, Kind: h.Kind, Pool: h.Pool})
			verdicts[k] = v
		}
		a := accounts[h.Account]
		if a == nil {
			a = &acct{}
			accounts[h.Account] = a
		}
		what := h.Account
		if h.Pool != "" {
			what += " (" + h.Pool + ")"
		}
		switch v.State {
		case quota.Over:
			r.quotaHold[name] = fmt.Sprintf("the %s account is ahead of pace: %s", what, v.Why)
			if !seen {
				w := v.Why
				if h.Pool != "" {
					w = h.Pool + ": " + w
				}
				a.over = append(a.over, w)
			}
		case quota.Unknown:
			a.unknown = true
			if !seen {
				if err := r.say(fmt.Sprintf("dispatch: quota of %s unknown, holding nothing: %s", what, v.Why)); err != nil {
					r.report(err)
				}
			}
		}
	}
	for _, account := range slices.Sorted(maps.Keys(accounts)) {
		a := accounts[account]
		switch {
		case len(a.over) > 0:
			r.Events.Raise(events.QuotaOver(account, strings.Join(a.over, "; ")))
		case !a.unknown:
			r.Events.Clear(events.QuotaKind(account), "")
		}
	}
}

// quotaHolds reports why work of tier is held back for its account's quota, if it is. The first
// hold of a harness in a tick is said.
func (r *run) quotaHolds(tier string) (why string, held bool) {
	name := r.Rituals.Harness(tier)
	why, held = r.quotaHold[name]
	if held && !r.quotaTold[name] {
		r.quotaTold[name] = true
		if err := r.say(fmt.Sprintf("dispatch: held back for harness %s: %s", name, why)); err != nil {
			r.report(err)
		}
	}
	return why, held
}
