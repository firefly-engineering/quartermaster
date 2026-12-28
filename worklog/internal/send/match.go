package send

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// ChannelOf is the harness and model of the channel a, an agent of rex's list, was started on,
// and whether that is known from its name (ADR 0020, ADR 0024). It is the one place that tells
// an agent's harness.
//
// An agent send spawns is named `<repo>-<harness>-<model>`, with a counter from the second
// (AgentName), so its name carries both and survives a refresh, a new tick or a restart: nothing
// is recorded elsewhere. repo is the project's, owner/repo, whose repo part leads the name. An
// agent whose name carries a harness of cfg of its Kind with one of the models that harness
// serves is that channel's, named true. An agent with no such name, started by hand or for a
// channel since removed, belongs to the kind's harness when the kind has exactly one, with no
// known model (model is ""), named false; with several, it belongs to none and harness is "".
func ChannelOf(cfg config.Config, repo string, a rex.Agent) (harness, model string, named bool) {
	_, r, _ := strings.Cut(repo, "/")
	if r == "" {
		r = repo
	}
	kind := cfg.HarnessesOfKind(a.Kind)
	if a.Name != "" {
		for _, h := range kind {
			for _, m := range cfg.Models {
				for _, ch := range m.Channels {
					if ch.Harness == h && (IsAgentName(a.Name, r, config.AgentSuffix(h, m.Name)) || IsAgentName(a.Name, r, triageSuffix(config.AgentSuffix(h, m.Name)))) {
						return h, m.Name, true
					}
				}
			}
		}
	}
	if len(kind) == 1 {
		return kind[0], "", false
	}
	return "", "", false
}

// triageSuffix is the name suffix of a triage's own agent on a channel of suffix: the agent an
// unattended send of a triage record starts (Sender.agent).
func triageSuffix(suffix string) string { return "triage-" + suffix }

// IsTriageAgent reports whether a bears the name of a triage's own agent in project repo: one
// no send but its own record's takes, and whose tab refresh closes once the triage is over.
func IsTriageAgent(cfg config.Config, repo string, a rex.Agent) bool {
	_, r, _ := strings.Cut(repo, "/")
	h, m, named := ChannelOf(cfg, repo, a)
	return named && IsAgentName(a.Name, r, triageSuffix(config.AgentSuffix(h, m)))
}

// Matches reports whether agent a runs on channel res, for project repo, owner/repo: ChannelOf
// names res's harness and model. An agent started for one harness or model never matches
// another, whatever their kind. An agent whose name says neither (started by hand) matches the
// sole harness of its kind, when the channel's arguments select no model: it may be on any, so
// only a channel that asks for none can use it. One behind an ssh matches none: it is a run's in its guest,
// or works on a machine and in a checkout nobody here knows.
func Matches(cfg config.Config, repo string, a rex.Agent, res channel.Resolved) bool {
	h, m, named := ChannelOf(cfg, repo, a)
	switch {
	case a.Remote:
		return false
	case h == "" || h != res.HarnessName || a.Kind != res.Harness.Kind:
		return false
	case named:
		return m == res.Model
	}
	return len(res.Channel.Args) == 0
}
