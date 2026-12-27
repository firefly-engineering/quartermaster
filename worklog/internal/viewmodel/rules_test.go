package viewmodel

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func TestRank(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		r    record.Record
		want int
	}{
		"in review, no next":        {record.Record{State: note.InReview}, RankReview},
		"in review, pinned":         {record.Record{State: note.InReview, Next: 1, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, RankReview},
		"question":                  {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, RankAsked},
		"stuck":                     {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseStuck}}, RankAsked},
		"stalled":                   {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseStalled}}, RankAsked},
		"exited":                    {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseExited}}, RankAsked},
		"decision":                  {record.Record{State: note.Waiting, Kind: record.KindDecision}, RankDecision},
		"triage":                    {record.Record{State: note.Todo, Kind: record.KindTriage}, RankDecision},
		"pinned":                    {record.Record{State: note.Todo, Next: 3}, RankPinned},
		"plain":                     {record.Record{State: note.Todo, Kind: record.KindIssue, Summary: "queued"}, NotRanked},
		"action kind is not ranked": {record.Record{State: note.Waiting, Kind: record.KindAction}, NotRanked},
		"done and pinned":           {record.Record{State: note.Done, Next: 1}, NotRanked},
		"dropped in review":         {record.Record{State: note.Dropped, AgentRun: record.AgentRun{Phase: record.PhaseStuck}}, NotRanked},
	} {
		if got := Rank(tc.r); got != tc.want {
			t.Errorf("%s: rank %d, want %d", name, got, tc.want)
		}
	}
}

// An IN_REVIEW record with no `next` sorts before every other ranked record: it ranks first.
func TestInReviewWithNoNextComesFirst(t *testing.T) {
	t.Parallel()
	review := Rank(record.Record{State: note.InReview})
	for _, r := range []record.Record{
		{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, {State: note.Waiting, Kind: record.KindDecision}, {State: note.Todo, Next: 1},
	} {
		if got := Rank(r); got <= review {
			t.Errorf("%+v ranks %d, not after IN_REVIEW's %d", r, got, review)
		}
	}
	if review != 1 {
		t.Errorf("IN_REVIEW ranks %d, want 1", review)
	}
}

func TestDeep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tier  string
		phase record.Phase
		want  bool
	}{
		"design":       {"design", "", true},
		"architecture": {"architecture", record.PhaseQuestion, true},
		"stuck":        {"", record.PhaseStuck, true},
		"stuck, tier":  {"quick-fix", record.PhaseStuck, true},
		"question":     {"", record.PhaseQuestion, false},
		"no tier":      {"", "", false},
		"other tier":   {"complex-implementation", record.PhaseStalled, false},
	} {
		if got := Deep(tc.tier, tc.phase); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestAboveMinimum(t *testing.T) {
	t.Parallel()
	ladder := config.Config{
		Models: []config.Model{{Name: "haiku"}, {Name: "sonnet"}, {Name: "opus"}},
		TierMinimum: map[string]string{
			config.DefaultTier:     "sonnet",
			"basic-implementation": "haiku",
			"architecture":         "opus",
		},
	}
	for name, tc := range map[string]struct {
		cfg         config.Config
		tier, model string
		want        bool
	}{
		"at minimum":           {ladder, "basic-implementation", "haiku", false},
		"above minimum":        {ladder, "basic-implementation", "sonnet", true},
		"well above minimum":   {ladder, "basic-implementation", "opus", true},
		"below minimum":        {ladder, "architecture", "sonnet", false},
		"at top minimum":       {ladder, "architecture", "opus", false},
		"no model":             {ladder, "basic-implementation", "", false},
		"unknown model":        {ladder, "basic-implementation", "retired-model", false},
		"empty tier at min":    {ladder, "", "sonnet", false},
		"empty tier above min": {ladder, "", "opus", true},
		"empty tier below min": {ladder, "", "haiku", false},
		"unlisted tier at min": {ladder, "quick-fix", "sonnet", false},
		"unlisted tier above":  {ladder, "quick-fix", "opus", true},
		"default config":       {config.Defaults(), "basic-implementation", config.DefaultModel, false},
		"empty config":         {config.Config{}, "basic-implementation", "opus", false},
		"unknown tier minimum": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{config.DefaultTier: "gone"},
			},
			"basic-implementation", "opus", false,
		},
		"missing default key, explicit tier": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{"basic-implementation": "haiku"},
			},
			"basic-implementation", "opus", true,
		},
		"missing default key, unlisted tier": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{"basic-implementation": "haiku"},
			},
			"quick-fix", "opus", false,
		},
	} {
		if got := AboveMinimum(tc.cfg, tc.tier, tc.model); got != tc.want {
			t.Errorf("%s: AboveMinimum(%q, %q) = %v, want %v", name, tc.tier, tc.model, got, tc.want)
		}
	}
}
