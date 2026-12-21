// Package channel resolves a work item's tier to the channel a send runs it on (ADR 0024): the
// weakest model the tier's minimum allows that has a quota with headroom, through the harness
// and arguments of its best channel. The ranking is quota.Resolve; this package supplies its
// inputs, from the config and a quota.Meter, and keeps what a send records and says.
//
// The package reads neither the environment nor the cwd: the Meter carries what reads a quota.
package channel

import (
	"context"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// Resolver resolves tiers against a config's models, reading each quota through Meter. The zero
// Meter reads nothing: every quota is unknown, so the first channel of the minimum model wins.
type Resolver struct {
	Config config.Config
	Meter  quota.Meter
}

// Resolved is the channel a tier resolved to.
type Resolved struct {
	Model       string         // the model's name
	HarnessName string         // the harness's name, a key of [harness]
	Harness     config.Harness // the harness, whose program starts the agent
	Channel     config.Channel
	Quota       quota.Quota
	Headroom    quota.Headroom
	// None is true when no qualifying channel had headroom: the resolution is the best of the
	// weakest qualifying model, which a send the developer starts takes anyway. Why says why the
	// quota is ahead of pace.
	None bool
	Why  string
}

// Argv is the arguments the agent starts with: the harness's, then the channel's.
func (r Resolved) Argv() []string { return r.Channel.Argv(r.Harness) }

// Suffix is the suffix of the name of an agent started on r (config.AgentSuffix).
func (r Resolved) Suffix() string { return config.AgentSuffix(r.HarnessName, r.Model) }

// Warning is the line a send adds when nothing qualifying had headroom, naming the quota and why
// it is ahead of pace; "" otherwise.
func (r Resolved) Warning() string {
	if !r.None {
		return ""
	}
	why := r.Why
	if why == "" {
		why = fmt.Sprintf("%.0f%% behind pace", -r.Headroom.Slack*100)
	}
	return fmt.Sprintf("quota %s is ahead of pace: %s; sent anyway on model %s through harness %s", r.Quota, why, r.Model, r.HarnessName)
}

// Previous is the channel a record's last worker ran on, as its model and harness keys say; the
// zero Previous has none.
type Previous struct{ Model, Harness string }

// Tier resolves tier, "" for an item with none. A record that ran before names its channel in
// prev: an unblock or a re-dispatch reuses it while its model is still ranked at the tier's
// minimum or above, the harness still offers it, and its quota has headroom; otherwise the tier
// resolves again.
func (r Resolver) Tier(ctx context.Context, tier string, prev Previous) (Resolved, error) {
	minimum := r.Config.MinimumFor(tier)
	if minimum == "" {
		return Resolved{}, fmt.Errorf("[tier_minimum] names no model for tier %q", tier)
	}
	models := make([]quota.Model, len(r.Config.Models))
	for i, m := range r.Config.Models {
		models[i] = quota.Model{Name: m.Name, Quotas: make([]quota.Quota, len(m.Channels))}
		for j, ch := range m.Channels {
			models[i].Quotas[j] = ch.Quota(r.Config.Harness[ch.Harness])
		}
	}
	// Each quota is read once: a pool is one `agy usage` run.
	budgets := map[quota.Quota]quota.Budget{}
	account := map[quota.Quota]quota.Account{}
	for _, m := range r.Config.Models {
		for _, ch := range m.Channels {
			h := r.Config.Harness[ch.Harness]
			account[ch.Quota(h)] = ch.Account(h)
		}
	}
	read := func(q quota.Quota) quota.Headroom {
		b, ok := budgets[q]
		if !ok {
			b = r.Meter.Budget(ctx, account[q])
			budgets[q] = b
		}
		return b.Headroom()
	}
	build := func(model, channel int, h quota.Headroom, none bool) (Resolved, error) {
		m := r.Config.Models[model]
		ch := m.Channels[channel]
		hn, ok := r.Config.Harness[ch.Harness]
		if !ok || hn.Kind == "" {
			return Resolved{}, fmt.Errorf("model %q: channel harness %q is not defined: nothing to start", m.Name, ch.Harness)
		}
		q := ch.Quota(hn)
		res := Resolved{Model: m.Name, HarnessName: ch.Harness, Harness: hn, Channel: ch, Quota: q, Headroom: h, None: none}
		if none {
			res.Why = budgets[q].Why
		}
		return res, nil
	}

	if prev.Model != "" {
		if got, ok := r.reuse(models, minimum, prev, read); ok {
			return build(got.Model, got.Channel, got.Headroom, false)
		}
	}
	got, err := quota.Resolve(models, minimum, read)
	if err != nil {
		return Resolved{}, fmt.Errorf("tier %q: %w", tier, err)
	}
	return build(got.Model, got.Channel, got.Headroom, got.None)
}

// reuse is prev's channel when it is still one the tier may use and its quota has headroom.
func (r Resolver) reuse(models []quota.Model, minimum string, prev Previous, read func(quota.Quota) quota.Headroom) (quota.Choice, bool) {
	from := slices.IndexFunc(models, func(m quota.Model) bool { return m.Name == minimum })
	i := slices.IndexFunc(models, func(m quota.Model) bool { return m.Name == prev.Model })
	if from < 0 || i < from {
		return quota.Choice{}, false
	}
	var best quota.Choice
	found := false
	for j, ch := range r.Config.Models[i].Channels {
		if ch.Harness != prev.Harness {
			continue
		}
		// The first channel of the harness with headroom, as listed.
		if h := read(models[i].Quotas[j]); h.Available() {
			best, found = quota.Choice{Model: i, Channel: j, Headroom: h}, true
			break
		}
	}
	return best, found
}

// Nominal is the channel tier names before any quota is read: the first channel of its minimum
// model. It is what a caller with no use for headroom, such as a listing, shows for a tier; ok is
// false when the config names no model for it.
func (r Resolver) Nominal(tier string) (Resolved, bool) {
	m, ok := r.Config.Model(r.Config.MinimumFor(tier))
	if !ok || len(m.Channels) == 0 {
		return Resolved{}, false
	}
	ch := m.Channels[0]
	h := r.Config.Harness[ch.Harness]
	return Resolved{Model: m.Name, HarnessName: ch.Harness, Harness: h, Channel: ch, Quota: ch.Quota(h)}, true
}

func (r Resolved) String() string { return r.Model + " on " + r.HarnessName }
