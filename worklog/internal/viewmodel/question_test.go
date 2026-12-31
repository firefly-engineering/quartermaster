package viewmodel_test

import (
	"strings"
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
		both = " Review opens the whole change: your comments go back to the worker, and with none you are asked once whether to publish it as it is." +
			" Send back starts the worker again with what stopped it as its instruction."
		again = " Review shows the answers to your comments, then what changed since if anything did: new comments go back to the worker," +
			" and with none you are asked once whether to publish it as it is. Send back starts the worker again with what stopped it as its instruction."
	)
	want := map[string]string{
		"gate-deny":      "This run changed 1 file agents may not change without you: .github/workflows/ci.yml (+6 -0)." + both,
		"gate-deny-many": "This run changed 7 files agents may not change without you: ci/a (+1 -2), ci/b (binary), ci/c (+0 -9), ci/d (+1 -1), ci/e (+1 -1) and others." + both,
		"gate-deny-shown": "This run changed 1 file agents may not change without you: \"ci/a?b\" (+6 -0)." +
			" It is also larger than it may be without you. No reviewer has read its changes." + both,
		"gate-size-blocking": "This run changed 45 files, more than the 40 it may change without you." +
			" Blocking recommendations of its reviewer are open too." + both,
		"gate-size":              "This run changed 45 files, more than the 40 it may change without you." + both,
		"gate-size-lines":        "This run changed 900 lines, more than the 800 it may change without you." + both,
		"gate-review":            "1 blocking recommendation of this run's reviewer is open." + both,
		"gate-review-many":       "3 blocking recommendations of this run's reviewer are open." + both,
		"gate-review-none":       "This run's changes were not reviewed: the reviewer stopped." + both,
		"gate-deny-again":        "This run was reviewed before, with 1 comment. Nothing changed since, and the comment is answered. This run changed 1 file agents may not change without you: ci/a (+6 -0)." + again,
		"gate-size-again":        "This run was reviewed before, with 2 comments. Its commits changed since, and every comment is answered. This run changed 45 files, more than the 40 it may change without you." + again,
		"gate-size-again-open":   "This run was reviewed before, with 3 comments. Nothing changed since, and 2 comments are not answered. This run changed 45 files, more than the 40 it may change without you." + again,
		"gate-review-again":      "This run was reviewed before, with 2 comments. Nothing changed since, and 1 comment is not answered. 3 blocking recommendations of this run's reviewer are open." + again,
		"gate-review-none-again": "This run was reviewed before, with 1 comment. Its commits changed since, and the comment is not answered. This run's changes were not reviewed: the reviewer stopped." + again,
		"gate-bookmarks":         "The commits this run reported cannot be published: \"a\" is the trunk. This cannot be published anyway. Send it back?" + back,
		"gate-branch":            "A branch this run reported is not its own to push: it is taken. This cannot be published anyway. Send it back?" + back,
		"gate-project":           "This run's project cannot be published from: it is no checkout. This cannot be published anyway. Send it back?" + back,
		"gate-format":            "The project's formatter failed on this run's changes: a: exit 1. This cannot be published anyway. Send it back?" + back,
		"gate-sign":              "This run's commits cannot be signed: no key. This cannot be published anyway. Send it back?" + back,
		"gate-unknown":           "", // as before the record kept its refusal
	}
	const summary = "publish refused: new-gate: it is new"
	seen := 0
	for _, c := range viewtest.Cases {
		q, ok := want[c.ID]
		if !ok {
			continue
		}
		seen++
		if strings.Contains(q, both) && (strings.Contains(q, "refus") || strings.Contains(q, "anyway")) {
			t.Errorf("%s is told as a refusal: %q", c.ID, q)
		}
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
