package send

import (
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// HarnessOf is the name of the harness a, an agent of rex's list, was started for, and whether
// that is known from its name (ADR 0020). It is the one place that tells an agent's harness.
//
// An agent send spawns is named `<repo>-<harness>`, with a counter from the second (AgentName),
// so its name carries the harness and survives a refresh, a new tick or a restart: nothing is
// recorded elsewhere. repo is the project's, owner/repo, whose repo part leads the name. An
// agent whose name carries one of cfg's harnesses of its Kind is that harness's, named true. An
// agent with no such name, started by hand or for a harness since removed, belongs to the
// kind's harness when the kind has exactly one, named false; with several, it belongs to none
// and name is "".
func HarnessOf(cfg config.Config, repo string, a rex.Agent) (name string, named bool) {
	_, r, _ := strings.Cut(repo, "/")
	if r == "" {
		r = repo
	}
	kind := cfg.HarnessesOfKind(a.Kind)
	for _, h := range kind {
		if a.Name != "" && IsAgentName(a.Name, r, h) {
			return h, true
		}
	}
	if len(kind) == 1 {
		return kind[0], false
	}
	return "", false
}

// Matches reports whether agent a is one of harness, a name in cfg's [harness], for project
// repo, owner/repo: HarnessOf names harness. An agent started for harness A never matches
// harness B, whatever their kind.
func Matches(cfg config.Config, repo string, a rex.Agent, harness string) bool {
	name, _ := HarnessOf(cfg, repo, a)
	return name != "" && name == harness && slices.Contains(cfg.HarnessesOfKind(a.Kind), harness)
}
