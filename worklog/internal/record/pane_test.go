package record

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Only a triage agent's pane is kept when it is replaced or cleared, and one that is current
// again leaves the old ones.
func TestSetPane(t *testing.T) {
	t.Parallel()
	r := &Record{Kind: KindTriage, State: note.Done}
	r.SetPane("p1")
	r.SetPane("p1")
	r.SetPane("p2")
	if want := []string{"p1"}; r.Pane != "p2" || !slices.Equal(r.OldPanes, want) {
		t.Fatalf("pane %q, old %q", r.Pane, r.OldPanes)
	}
	r.SetPane("p1")
	if want := []string{"p2"}; r.Pane != "p1" || !slices.Equal(r.OldPanes, want) {
		t.Fatalf("pane %q, old %q", r.Pane, r.OldPanes)
	}
	if err := r.Reopen(ByDeveloper, false); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p2", "p1"}; r.Pane != "" || !slices.Equal(r.OldPanes, want) {
		t.Fatalf("reopened: pane %q, old %q", r.Pane, r.OldPanes)
	}
	for _, other := range []*Record{{Kind: KindIssue, AgentRun: AgentRun{Pane: "p1"}}, {Kind: KindTriage, AgentRun: AgentRun{Pane: "p1", WS: "/ws"}}} {
		other.SetPane("p2")
		if other.OldPanes != nil {
			t.Errorf("%s kept %q", other.Kind, other.OldPanes)
		}
	}
}
