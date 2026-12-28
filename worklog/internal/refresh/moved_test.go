package refresh

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
)

// A run recorded in an environment the configuration no longer has is warned of by its record and the
// name, open or finished, once each; one that is there, or a record that names none, is not.
func TestGoneEnvironmentIsWarnedOf(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("done", "state: DONE\nkind: issue\ntitle: t\nclosed: 2026-10-01\nenvironment: gone\nws: /ws/o/r/issue-1\n")
	v.add("fine", "state: IN_PROGRESS\nkind: issue\ntitle: t\nenvironment: box\nws: /ws/o/r/issue-2\n")
	v.add("old", "state: IN_PROGRESS\nkind: issue\ntitle: t\nws: /ws/o/r/issue-3\n")
	v.add("open", "state: IN_PROGRESS\nkind: issue\ntitle: t\nenvironment: gone\nws: /ws/o/r/issue-4\n")
	box := environmenttest.New(t)
	plan := v.gather(Reconciler{Rex: rextest.New(t).Client(), Git: noGit, Projects: config.Projects{Root: "/src"},
		Environment: environment.Set{Default: box, ByName: map[string]environment.Environment{"box": box}, Name: func(_, claimed string) string { return claimed }}})
	w := plan.Warnings()
	if len(w) != 2 || !strings.HasPrefix(w[0], "done: ") || !strings.HasPrefix(w[1], "open: ") ||
		!strings.Contains(w[0], `environment "gone"`) || !strings.Contains(w[1], `environment "gone"`) {
		t.Errorf("warnings %q", w)
	}
	if !strings.Contains(w[0], "its checkout cannot be removed") || strings.Contains(w[0], "report") || !strings.Contains(w[1], "its report is not read") {
		t.Errorf("not worded by what is pending: %q", w)
	}
	if _, skipped, err := v.apply(plan); err != nil || strings.Contains(fmt.Sprint(skipped), "gone") {
		t.Errorf("told again as skipped: %+v, %v", skipped, err)
	}
	if len(box.Removed()) != 0 {
		t.Errorf("removed %+v from another environment", box.Removed())
	}
}

// The environment of a run in review, or that waits, with no agent gives back what it holds of the host, in the refresh
// that closes its tab and in any later one, and says when it cannot. One with an agent, or in progress,
// or in no named environment, is left alone.
func TestRunWithNoAgentRests(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	fm := func(state, more string) string {
		return "state: " + state + "\nkind: issue\ntitle: t\nenvironment: box\n" + more
	}
	v.add("closing", fm("IN_REVIEW", "ws: /ws/o/r/issue-1\npane: w1/p1\n"))
	v.add("open", fm("IN_REVIEW", "ws: /ws/o/r/issue-2\n"))
	v.add("respond", fm("IN_REVIEW", "ws: /ws/o/r/issue-3\npane: w3/p1\n"))
	v.add("work", fm("IN_PROGRESS", "ws: /ws/o/r/issue-4\n"))
	v.add("waits", fm("WAITING", "ws: /ws/o/r/issue-6\nphase: refused\n"))
	v.add("plain", "state: IN_REVIEW\nkind: issue\ntitle: t\nws: /ws/o/r/issue-5\n")
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-3", Workspace: "w3", Tab: "w3/t1", Pane: "w3/p1", Status: rex.Working})
	})
	box := environmenttest.New(t)
	rec := Reconciler{Rex: rx.Client(), Git: noGit, Projects: config.Projects{Root: "/src"},
		Environment: environment.Set{Default: box, ByName: map[string]environment.Environment{"box": box}, Name: func(_, claimed string) string { return claimed }}}
	rested := func(want ...string) {
		t.Helper()
		var got []string
		for _, c := range box.Rested() {
			got = append(got, c.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("rested %q, want %q", got, want)
		}
	}
	v.run(rec)
	rested("issue-1", "issue-2", "issue-6")
	box.Restless(errors.New("no answer"))
	plan := v.gather(rec)
	rested("issue-1", "issue-2", "issue-6", "issue-1", "issue-2", "issue-6")
	if w := plan.Warnings(); len(w) != 3 || !strings.HasPrefix(w[0], `closing: environment "box" still holds memory for its run`) || !strings.Contains(w[0], "no answer") {
		t.Errorf("warnings %q", w)
	}
}
