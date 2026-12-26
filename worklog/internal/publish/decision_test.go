package publish

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/decision"
)

// Only a decision that changed the run's path is named in the PR.
func TestWithDecisions(t *testing.T) {
	t.Parallel()
	unchanged := []Decision{
		{Name: NothingNew, Round: 1, Answer: DecidedYes, Probability: 0.9, Backend: "claude"}, // overtaken
		{Name: WorthReworking, Answer: DecidedYes, Probability: 0.9, Backend: "claude"},
		{Name: WorthReworking, Cause: decision.Capped, Backend: "claude"},
		{Name: NothingNew, Round: 2, Answer: DecidedNo, Probability: 0.9, Backend: "claude"},
	}
	if got := WithDecisions("body\n", unchanged, 2); got != "body\n" {
		t.Errorf("%q", got)
	}
	got := WithDecisions("body\n", append(unchanged,
		Decision{Name: WorthReworking, Answer: DecidedNo, Probability: 0.913, Backend: "claude"},
		Decision{Name: NothingNew, Round: 3, Answer: DecidedYes, Probability: 0.8, Backend: "gemini"}), 3)
	for _, want := range []string{
		"body\n\n<!-- quartermaster-decisions -->\nNo second agent reworked this change",
		"(decision `worth_reworking`: no, probability 0.91, by `claude`).",
		"The review ended at round 3",
		"(decision `nothing_new`: yes, probability 0.80, by `gemini`).",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "(decision ") != 2 {
		t.Errorf("names more:\n%s", got)
	}
}
