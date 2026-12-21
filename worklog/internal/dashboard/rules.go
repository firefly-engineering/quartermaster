package dashboard

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The words of the dashboard's rules. The views' formulas are generated from them and the Go
// functions below read them, so the base and a caller (bosun's pulse) cannot drift apart.
var (
	// AskedPrefixes are the summary prefixes of a record that asks something of the developer.
	AskedPrefixes = []string{"question:", "stuck:", "stalled:"}
	// DeepTiers are the tiers of work that needs a design session with the developer.
	DeepTiers = []string{"design", "architecture"}
	// DeepPrefix is the summary prefix that makes a record deep whatever its tier.
	DeepPrefix = "stuck:"
	// DecisionKinds are the kinds that rank as decisions in *Next*.
	DecisionKinds = []record.Kind{record.KindDecision, record.KindTriage}
)

// AboveMark prefixes a record's model in the dashboard's `model` column when the model ranks
// strictly above the record's tier's minimum (ADR 0024).
const AboveMark = "↑ "

// The ranks of *Next*, best first. NotRanked is a record *Next* leaves out.
const (
	NotRanked    = 0
	RankReview   = 1 // the PR waits on review
	RankAsked    = 2 // the summary asks something
	RankDecision = 3 // a decision or a triage
	RankPinned   = 4 // the developer pinned it with `next`
)

// Deep reports whether a record that waits on the developer needs a design session (the
// *Design session* view) rather than quick feedback: its tier is one of DeepTiers, or its
// summary starts with DeepPrefix. It is the one rule the view, the page and bosun's pulse share.
func Deep(tier, summary string) bool {
	for _, t := range DeepTiers {
		if tier == t {
			return true
		}
	}
	return strings.HasPrefix(summary, DeepPrefix)
}

// Rank is the rank of a record in *Next*, the Go twin of the base's `rank` formula: IN_REVIEW,
// then a summary that asks, then a decision or triage, then a pinned `next`; anything else is
// NotRanked. A finished record is NotRanked too: *Next* lists open work.
func Rank(r record.Record) int {
	switch {
	case r.State == note.Done || r.State == note.Dropped:
		return NotRanked
	case r.State == note.InReview:
		return RankReview
	case asked(r.Summary):
		return RankAsked
	case isDecision(r.Kind):
		return RankDecision
	case r.Next > 0:
		return RankPinned
	}
	return NotRanked
}

func asked(summary string) bool {
	for _, p := range AskedPrefixes {
		if strings.HasPrefix(summary, p) {
			return true
		}
	}
	return false
}

func isDecision(k record.Kind) bool {
	for _, d := range DecisionKinds {
		if k == d {
			return true
		}
	}
	return false
}

// AboveMinimum reports whether model ranks strictly above tier's minimum model in cfg (ADR 0024),
// the Go twin of the base's `model` formula mark. An empty model, a model not in cfg.Models, or
// a tier whose minimum is absent or unknown is false. An empty or unlisted tier uses default.
func AboveMinimum(cfg config.Config, tier, model string) bool {
	if model == "" {
		return false
	}
	_, rank := modelRanks(cfg.Models)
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

// modelRanks returns the ordered model names (weakest first, non-empty, first occurrence kept)
// and each name's rank index.
func modelRanks(models []config.Model) (names []string, rank map[string]int) {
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
