package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// Quota reads a quota's budget; *quota.Meter is one through [quota.Meter.Budget].
type Quota interface {
	Budget(ctx context.Context, a quota.Account) quota.Budget
}

// holdKey identifies a tier within a distinct perimeter, so two projects with different allowed
// accounts are held independently while projects sharing a perimeter announce a tier hold once.
type holdKey struct {
	tier       string
	restricted bool   // true when the project carries a perimeter
	accounts   string // sorted allowed accounts joined by "\x00"
}

// tierHold is whether work of a tier within a perimeter is held for quota, and why; told is
// whether the report has said it.
type tierHold struct {
	why  string
	held bool
	told bool
}

// paceQuota reads the budget of every quota some model's channel draws on (ADR 0024), once per
// quota, for quotaHolds to resolve a tier's channel from. Running agents are untouched. One event
// per quota, `bosun-quota-<account>[-<pool>]`, says it is ahead of pace, cleared once it is back
// on pace. Usage that cannot be read is available, holds nothing and changes no event; the pass
// says so, a line per quota, once per tick. The per-account event of ADR 0020 is cleared when the
// account has no quota of its own without a pool.
func (r *run) paceQuota(ctx context.Context) {
	r.budgets = map[quota.Quota]quota.Budget{}
	r.tierHolds = map[holdKey]*tierHold{}
	if r.Quota == nil {
		return
	}
	var qs []quota.Quota
	kinds := map[quota.Quota]string{}
	for _, m := range r.Rituals.Models {
		for _, ch := range m.Channels {
			kind := r.Rituals.Harnesses[ch.Harness].Kind
			q := quotaOf(ch)
			if _, seen := kinds[q]; !seen && quota.Paced(kind) {
				kinds[q] = kind
				qs = append(qs, q)
			}
		}
	}
	slices.SortFunc(qs, func(a, b quota.Quota) int {
		return strings.Compare(a.String(), b.String())
	})
	unpooled := map[string]bool{} // the accounts with a quota that has no pool
	for _, q := range qs {
		unpooled[q.Account] = unpooled[q.Account] || q.Pool == ""
	}
	for _, q := range qs {
		b := r.Quota.Budget(ctx, quota.Account{Name: q.Account, Kind: kinds[q], Pool: q.Pool})
		r.budgets[q] = b
		switch b.State {
		case quota.Over:
			r.Events.Raise(events.QuotaOver(q.Account, q.Pool, b.Why))
		case quota.OnPace:
			r.Events.Clear(events.QuotaKind(q.Account, q.Pool), "")
		case quota.Unknown:
			if err := r.say(fmt.Sprintf("dispatch: quota of %s unknown, holding nothing: %s", q, b.Why)); err != nil {
				r.report(err)
			}
		}
		if q.Pool != "" && !unpooled[q.Account] {
			r.Events.Clear(events.QuotaKind(q.Account, ""), "") // ADR 0020's event of the account
		}
	}
}

func quotaOf(ch worklog.Channel) quota.Quota {
	return quota.Quota{Account: ch.Quota.Account, Pool: ch.Quota.Pool}
}

// headroom is the slack of q as read this tick: unknown for a quota not read, as one whose
// harness kind is not paced.
func (r *run) headroom(q quota.Quota) quota.Headroom {
	b, ok := r.budgets[q]
	if !ok {
		return quota.Headroom{}
	}
	return b.Headroom()
}

// allowedAccounts is the perimeter of project repo: the set of accounts its work may use
// (ADR 0024), or nil when no perimeter was loaded (unrestricted).
func (r *run) allowedAccounts(repo string) map[string]bool {
	accounts := r.cfg.Projects[repo].Accounts
	if accounts == nil {
		return nil
	}
	set := make(map[string]bool, len(accounts))
	for _, a := range accounts {
		set[a] = true
	}
	return set
}

func (r *run) holdKeyFor(repo, tier string) holdKey {
	accounts := r.cfg.Projects[repo].Accounts
	if accounts == nil {
		return holdKey{tier: tier}
	}
	sorted := slices.Clone(accounts)
	slices.Sort(sorted)
	return holdKey{tier: tier, restricted: true, accounts: strings.Join(slices.Compact(sorted), "\x00")}
}

// quotaHolds reports why work of tier in project repo is held back for quota, if it is: only
// when none of the channels of the models that qualify for the tier inside repo's perimeter has
// headroom (ADR 0024), which the shared resolver decides. The channels of a harness whose ritual
// is due are not counted. The first hold of a tier within a perimeter in a tick is said.
func (r *run) quotaHolds(repo, tier string) (why string, held bool) {
	key := r.holdKeyFor(repo, tier)
	h := r.tierHolds[key]
	if h == nil {
		if r.tierHolds == nil {
			r.tierHolds = map[holdKey]*tierHold{} // a run that paceQuota did not start
		}
		h = &tierHold{}
		r.tierHolds[key] = h
		h.why, h.held = r.resolveHold(repo, tier)
	}
	if h.held && !h.told {
		h.told = true
		if err := r.say(fmt.Sprintf("dispatch: held back for tier %s: %s", tierName(tier), h.why)); err != nil {
			r.report(err)
		}
	}
	return h.why, h.held
}

// tierName is how the report names a tier: "" is the default tier.
func tierName(tier string) string {
	if tier == "" {
		return "default"
	}
	return tier
}

func (r *run) resolveHold(repo, tier string) (string, bool) {
	if len(r.budgets) == 0 {
		return "", false
	}
	allowed := r.allowedAccounts(repo)
	ms := r.Rituals.Qualifying(tier)
	qm := make([]quota.Model, len(ms))
	for i, m := range ms {
		qm[i].Name = m.Name
		for _, ch := range m.Channels {
			if _, due := r.gate.harness[ch.Harness]; !due {
				qm[i].Quotas = append(qm[i].Quotas, quotaOf(ch))
			}
		}
	}
	if len(qm) == 0 {
		return "", false
	}
	c, err := quota.Resolve(qm, qm[0].Name, allowed, r.headroom)
	if err != nil || !c.None {
		return "", false // a minimum no model has, or every channel on a due ritual's harness, is not a quota hold
	}
	var why []string
	for _, m := range ms {
		for _, ch := range m.Channels {
			q := quotaOf(ch)
			if allowed != nil && !allowed[q.Account] {
				continue
			}
			what := q.Account
			if q.Pool != "" {
				what = q.Pool
			}
			reason := "ahead of pace: " + r.budgets[q].Why
			if rit, due := r.gate.harness[ch.Harness]; due {
				reason = describe(rit)
			}
			why = append(why, fmt.Sprintf("%s on %s (%s): %s", m.Name, ch.Harness, what, reason))
		}
	}
	return strings.Join(why, "; "), true
}
