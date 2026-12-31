package dispatch

import (
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// preflightHolds reports whether work of tier in project repo would resolve to a harness that
// fails its preflight in the project's environment, saying so once per harness, environment and
// tick. prevModel and prevHarness are the channel the work's last agent ran on, "" for none. It resolves as the worklog's dispatch does
// (ADR 0024) and looks no further: the failing harness's siblings are not tried in its place.
func (r *run) preflightHolds(repo, tier, prevModel, prevHarness string) bool {
	if len(r.Preflight) == 0 {
		return false
	}
	harness := r.resolvedHarness(repo, tier, prevModel, prevHarness)
	environment := r.cfg.Projects[repo].Environment
	key := worklog.PreflightKey(environment, harness)
	lacks := r.Preflight[key]
	if len(lacks) == 0 {
		return false
	}
	if !r.saidPreflight[key] {
		if r.saidPreflight == nil {
			r.saidPreflight = map[string]bool{}
		}
		r.saidPreflight[key] = true
		if environment != "" {
			harness += " in environment " + environment
		}
		if err := r.say(fmt.Sprintf("dispatch: held back work for harness %s, its preflight fails: %s", harness, strings.Join(lacks, "; "))); err != nil {
			r.report(err)
		}
	}
	return true
}

// runPreflightHolds is preflightHolds for a run, whose record's marker is m, the zero one for none, but holds
// nothing that the worklog places itself on one of several machines, or in one of several environments: its dispatch
// checks each machine and the environment the run gets there, passes over one that fails, and answers with a wait when none is left. A checkout on this machine with no name is not placed.
func (r *run) runPreflightHolds(repo, tier string, m vocab.Marker) bool {
	if p := r.cfg.Projects[repo]; (p.Elsewhere || p.EnvironmentPerRun) && (m.Ws == "" || m.Machine != "") {
		return false
	}
	return r.preflightHolds(repo, tier, m.Model, m.Harness)
}

// resolvedHarness is the harness a dispatch of tier in repo would start its agent on, "" when the
// tier resolves to no channel, which the dispatch then reports.
func (r *run) resolvedHarness(repo, tier, prevModel, prevHarness string) string {
	minimum := r.Rituals.TierMinimum[tier]
	if minimum == "" {
		minimum = r.Rituals.TierMinimum["default"]
	}
	ms := r.Rituals.Models
	models := make([]quota.Model, len(ms))
	for i, m := range ms {
		models[i].Name = m.Name
		for _, ch := range m.Channels {
			models[i].Quotas = append(models[i].Quotas, quotaOf(ch))
		}
	}
	if !slices.ContainsFunc(models, func(m quota.Model) bool { return m.Name == minimum }) {
		return ""
	}
	allowed := r.allowedAccounts(repo)
	if prevModel != "" {
		_, ok := quota.Reuse(models, minimum, prevModel, func(model, channel int) bool {
			return ms[model].Channels[channel].Harness == prevHarness
		}, allowed, r.headroom)
		if ok {
			return prevHarness
		}
	}
	c, err := quota.Resolve(models, minimum, allowed, r.headroom)
	if err != nil {
		return ""
	}
	return ms[c.Model].Channels[c.Channel].Harness
}
