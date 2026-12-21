package dispatch

import (
	"fmt"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
)

// gate is what the due rituals hold back (ADR 0019): a global one holds everything, a harness one
// the work whose tier has no channel off that harness, a project one that project. The merge pass is not
// gated: it starts no agent on any login. The unblock step is, as it re-prompts an agent.
type gate struct {
	global  *worklog.Ritual
	harness map[string]worklog.Ritual // by harness's name
	project map[string]worklog.Ritual // by owner/repo
	rituals worklog.Rituals
	allowed func(repo string) map[string]bool // project's perimeter; nil means unrestricted
	told    map[string]bool                   // the projects whose hold the report has named
}

func newGate(rs worklog.Rituals, allowed func(repo string) map[string]bool) gate {
	g := gate{harness: map[string]worklog.Ritual{}, project: map[string]worklog.Ritual{}, rituals: rs, allowed: allowed, told: map[string]bool{}}
	for _, r := range rs.States {
		if !r.Due {
			continue
		}
		switch {
		case r.Global():
			if g.global == nil {
				g.global = &r
			}
		case r.Harness() != "":
			if _, ok := g.harness[r.Harness()]; !ok {
				g.harness[r.Harness()] = r
			}
		case r.Project() != "":
			if _, ok := g.project[r.Project()]; !ok {
				g.project[r.Project()] = r
			}
		}
	}
	return g
}

// holds reports the due ritual that holds back work of tier in project repo, if one does.
func (g gate) holds(repo, tier string) (worklog.Ritual, bool) {
	if g.global != nil {
		return *g.global, true
	}
	if r, ok := g.project[repo]; ok {
		return r, true
	}
	return g.harnessHolds(repo, tier)
}

// harnessHolds reports the due harness ritual that holds back work of tier in repo: one holds
// every channel on its harness, so a tier is held when each channel of each model that qualifies
// for it inside repo's perimeter is on a harness with a due ritual. With one channel inside the
// perimeter off such a harness, the quota resolution passes over the others (quotaHolds).
func (g gate) harnessHolds(repo, tier string) (worklog.Ritual, bool) {
	var allowed map[string]bool
	if g.allowed != nil {
		allowed = g.allowed(repo)
	}
	var first worklog.Ritual
	n := 0
	for _, m := range g.rituals.Qualifying(tier) {
		for _, ch := range m.Channels {
			if allowed != nil && !allowed[ch.Quota.Account] {
				continue
			}
			r, due := g.harness[ch.Harness]
			if !due {
				return worklog.Ritual{}, false
			}
			if n == 0 {
				first = r
			}
			n++
		}
	}
	return first, n > 0
}

func describe(r worklog.Ritual) string {
	s := fmt.Sprintf("ritual %s (%s) is due", r.Name, r.Scope)
	if r.Why != "" {
		s += ": " + r.Why
	}
	return s
}

func (g gate) sayGlobal() string {
	return "dispatch: held back everything: " + describe(*g.global)
}

// announceHeld says, once per project, that a due ritual holds back its new picks.
func (r *run) announceHeld(repos []string) {
	for _, repo := range repos {
		rit, held := r.gate.holds(repo, r.cfg.Projects[repo].Dispatch.Tier)
		if !held {
			continue
		}
		r.gate.told[repo] = true
		if err := r.say(fmt.Sprintf("dispatch: %s: held back: %s", repo, describe(rit))); err != nil {
			r.report(err)
		}
	}
}

// unheld is repos without those a due ritual holds back from new picks.
func (r *run) unheld(repos []string) []string {
	var out []string
	for _, repo := range repos {
		if _, held := r.gate.holds(repo, r.cfg.Projects[repo].Dispatch.Tier); !held {
			out = append(out, repo)
		}
	}
	return out
}

// sayHeldItem says that a due ritual keeps item it from being unblocked, unless the report has
// already named its project's hold.
func (r *run) sayHeldItem(repo string, it worklog.Item, rit worklog.Ritual) {
	if r.gate.told[repo] {
		return
	}
	if err := r.say(fmt.Sprintf("dispatch: %s: ^%s not unblocked: %s", repo, it.ID, describe(rit))); err != nil {
		r.report(err)
	}
}

// sayQuotaItem says that the quota of an account keeps item it from being unblocked, once per
// harness: quotaHolds has said the harness's hold already, so this only names the item.
func (r *run) sayQuotaItem(repo string, it worklog.Item, why string) {
	if err := r.say(fmt.Sprintf("dispatch: %s: ^%s not unblocked: %s", repo, it.ID, why)); err != nil {
		r.report(err)
	}
}
