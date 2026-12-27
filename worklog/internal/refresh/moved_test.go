package refresh

import (
	"fmt"
	"strings"
	"testing"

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
