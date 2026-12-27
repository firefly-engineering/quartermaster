package viewmodel_test

import (
	"testing"

	vm "github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

// Each gate asks in its own words, with what the run changed and what each choice does. A gate with
// none falls back to the reason. The records are the table's, which Obsidian's formula is checked on.
func TestQuestions(t *testing.T) {
	t.Parallel()
	const (
		back = " Send back starts the worker again with the refusal as its instruction."
		both = " Publish anyway opens the PR as the worker left it." + back
	)
	want := map[string]string{
		"gate-deny": "This run changed 1 file agents may not change without you: .github/workflows/ci.yml (+6 -0). " +
			"Publish it as it is, or send it back to be redone without it?" + both,
		"gate-deny-many": "This run changed 7 files agents may not change without you: ci/a (+1 -2), ci/b (binary), ci/c (+0 -9), ci/d (+1 -1), ci/e (+1 -1) and others. " +
			"Publish it as it is, or send it back to be redone without them?" + both,
		"gate-deny-shown": "This run changed 1 file agents may not change without you: \"ci/a?b\" (+6 -0). Publish it as it is, or send it back to be redone without it?" +
			" It is also larger than it may be without you, which publishing ignores. Its changes have not been reviewed, and publishing skips the review." + both,
		"gate-size-blocking": "This run changed 45 files, more than the 40 it may change without you. Publish it as it is, or send it back to be made smaller?" +
			" Blocking recommendations of its reviewer are open too, and publishing ignores them." + both,
		"gate-size":        "This run changed 45 files, more than the 40 it may change without you. Publish it as it is, or send it back to be made smaller?" + both,
		"gate-size-lines":  "This run changed 900 lines, more than the 800 it may change without you. Publish it as it is, or send it back to be made smaller?" + both,
		"gate-review":      "1 blocking recommendation of this run's reviewer is open. Publish it and ignore that one, or send it back to have it fixed?" + both,
		"gate-review-many": "3 blocking recommendations of this run's reviewer are open. Publish it and ignore them, or send it back to have them fixed?" + both,
		"gate-review-none": "This run's changes were not reviewed: the reviewer stopped. Publish them unreviewed, or send them back?" + both,
		"gate-bookmarks":   "The commits this run reported cannot be published: \"a\" is the trunk. This cannot be published anyway. Send it back?" + back,
		"gate-branch":      "A branch this run reported is not its own to push: it is taken. This cannot be published anyway. Send it back?" + back,
		"gate-project":     "This run's project cannot be published from: it is no checkout. This cannot be published anyway. Send it back?" + back,
		"gate-format":      "The project's formatter failed on this run's changes: a: exit 1. This cannot be published anyway. Send it back?" + back,
		"gate-sign":        "This run's commits cannot be signed: no key. This cannot be published anyway. Send it back?" + back,
		"gate-unknown":     "", // as before the record kept its refusal
	}
	const summary = "publish refused: new-gate: it is new"
	seen := 0
	for _, c := range viewtest.Cases {
		q, ok := want[c.ID]
		if !ok {
			continue
		}
		seen++
		rows := vm.Of(vm.In{Records: records(t, map[string]string{c.ID: c.Front + "summary: '" + summary + "'\n"}, c.ID)}).Section(vm.SectionWaiting).Rows
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows", c.ID, len(rows))
		}
		ask := q
		if q == "" {
			ask = "Send it back. " + summary
		}
		if rows[0].Question != q || rows[0].Ask != ask || rows[0].Summary != summary {
			t.Errorf("%s asks\n%q\nwant\n%q", c.ID, rows[0].Ask, ask)
		}
	}
	if seen != len(want) {
		t.Errorf("%d of %d gates are in the table", seen, len(want))
	}
}
