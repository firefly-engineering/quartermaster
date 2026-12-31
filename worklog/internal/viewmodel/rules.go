package viewmodel

import (
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The words of the dashboard's rules. The functions below read them and the formulas of Obsidian's
// views are generated from them, so the two cannot name different ones.
var (
	// DeepTiers are the tiers of work that needs a design session with the developer.
	DeepTiers = []string{"design", "architecture"}
	// DeepPhase is the phase that makes a record deep whatever its tier.
	DeepPhase = record.PhaseStuck
	// DecisionKinds are the kinds that rank as decisions in *Next*.
	DecisionKinds = []record.Kind{record.KindDecision, record.KindTriage}
	// WaitingKinds are the kinds that wait on the developer whatever their summary.
	WaitingKinds = []record.Kind{
		record.KindDecision, record.KindTriage, record.KindAction, record.KindRitual, record.KindEvent,
	}
)

// NextLimit caps *Next*: the page answers "what first", not "everything".
const NextLimit = 20

// The ranks of *Next*, best first. NotRanked is a record *Next* leaves out.
const (
	NotRanked    = 0
	RankReview   = 1 // the PR waits on review
	RankAsked    = 2 // it asks something
	RankDecision = 3 // a decision or a triage
	RankPinned   = 4 // the developer pinned it with `next`
)

// Deep reports whether a record that waits on the developer needs a design session (the
// *Design session* view) rather than quick feedback: its tier is one of DeepTiers, or its
// phase is DeepPhase. It is the one rule the view, the page and bosun's pulse share.
func Deep(tier string, phase record.Phase) bool {
	return slices.Contains(DeepTiers, tier) || phase == DeepPhase
}

// Rank is the rank of a record in *Next*, the Go twin of the base's `rank` formula: IN_REVIEW,
// then a record that asks, then a decision or triage, then a pinned `next`; anything else is
// NotRanked. A finished record is NotRanked too: *Next* lists open work.
func Rank(r record.Record) int {
	switch {
	case r.State == note.Done || r.State == note.Dropped:
		return NotRanked
	case r.State == note.InReview:
		return RankReview
	case r.Asks():
		return RankAsked
	case isDecision(r.Kind):
		return RankDecision
	case r.Next > 0:
		return RankPinned
	}
	return NotRanked
}

// Waiting reports whether r is in *Quick feedback* or *Design session*, which Deep splits: an open
// record that asks something of the developer, by its phase while WAITING or by its kind.
func Waiting(r *record.Record) bool {
	return r.Open() && (r.State == note.Waiting && r.Asks() || slices.Contains(WaitingKinds, r.Kind))
}

// Queued reports whether r is in the agent queue: a TODO issue, or batch, with a route.
func Queued(r *record.Record) bool {
	return (r.Kind == record.KindIssue || r.Kind == record.KindBatch) && r.State == note.Todo && r.Route != ""
}

// ShowsHeld reports whether section, one with the shared columns, says why a publish is held: only an
// IN_PROGRESS run's is, so in the others it would always be empty.
func ShowsHeld(section string) bool {
	return section == SectionNext || section == SectionInProgress || section == SectionBacklog
}

func isDecision(k record.Kind) bool { return slices.Contains(DecisionKinds, k) }

// AboveMinimum reports whether model ranks strictly above tier's minimum model in cfg (ADR 0024),
// the Go twin of the base's `model` formula mark. An empty model, a model not in cfg.Models, or
// a tier whose minimum is absent or unknown is false. An empty or unlisted tier uses default.
func AboveMinimum(cfg config.Config, tier, model string) bool {
	if model == "" {
		return false
	}
	_, rank := ModelRanks(cfg.Models)
	mRank, ok := rank[model]
	if !ok {
		return false
	}
	minRank, ok := rank[cfg.MinimumFor(tier)]
	if !ok {
		return false
	}
	return mRank > minRank
}

// ModelRanks returns the ordered model names (weakest first, non-empty, first occurrence kept)
// and each name's rank index.
func ModelRanks(models []config.Model) (names []string, rank map[string]int) {
	rank = make(map[string]int, len(models))
	for _, m := range models {
		if m.Name == "" {
			continue
		}
		if _, dup := rank[m.Name]; dup {
			continue
		}
		rank[m.Name] = len(names)
		names = append(names, m.Name)
	}
	return names, rank
}
