package resolve

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func src(team, project string) *config.LinearSource {
	l := &config.LinearSource{Team: team}
	if project != "" {
		l.Project = &project
	}
	return l
}

func TestResolve(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Projects: map[string]config.Project{
		"o/alpha":  {Linear: src("acme/ENG", "")},
		"o/beta":   {Linear: src("acme/ENG", "")},
		"p/beta":   {Linear: src("acme/ENG", "")},
		"o/solo":   {Linear: src("acme/OPS", "")},
		"o/q4":     {Linear: src("acme/WEB", "Q4")},
		"o/q5":     {Linear: src("acme/WEB", "Q5")},
		"o/anyweb": {Linear: src("acme/WEB", "")},
		"o/nolin":  {},
	}}
	issue := func(team string, project string, labels ...string) Issue {
		return Issue{
			Issue:         tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: team, N: 1}, Labels: labels},
			LinearProject: project,
		}
	}
	tests := []struct {
		name    string
		issue   Issue
		section string
		want    string
		cands   []string
	}{
		{"section wins over label", issue("ENG", "", "repo:alpha"), "o/other", "o/other", []string{"o/alpha", "o/beta", "p/beta"}},
		{"section wins with no candidates", issue("NONE", ""), "o/x", "o/x", nil},
		{"bare label", issue("ENG", "", "repo:alpha"), "", "o/alpha", []string{"o/alpha", "o/beta", "p/beta"}},
		{"full label", issue("ENG", "", "repo:p/beta"), "", "p/beta", []string{"o/alpha", "o/beta", "p/beta"}},
		{"ambiguous bare label", issue("ENG", "", "repo:beta"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"label naming a non-candidate", issue("ENG", "", "repo:nolin"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"full label naming a non-candidate", issue("ENG", "", "repo:o/solo"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"labels naming two repos", issue("ENG", "", "repo:alpha", "repo:o/beta"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"labels naming one repo twice", issue("ENG", "", "repo:alpha", "repo:o/alpha"), "", "o/alpha", []string{"o/alpha", "o/beta", "p/beta"}},
		{"bad label beside a good one", issue("ENG", "", "repo:nolin", "repo:alpha"), "", "o/alpha", []string{"o/alpha", "o/beta", "p/beta"}},
		{"empty and foreign labels", issue("ENG", "", "repo:", "bug"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"suffix is not a repo name", issue("ENG", "", "repo:lpha"), "", "", []string{"o/alpha", "o/beta", "p/beta"}},
		{"single candidate", issue("OPS", ""), "", "o/solo", []string{"o/solo"}},
		{"single candidate, label names a non-candidate", issue("OPS", "", "repo:alpha"), "", "o/solo", []string{"o/solo"}},
		{"no candidates", issue("NONE", ""), "", "", nil},
		{"project unknown: team only", issue("WEB", ""), "", "", []string{"o/anyweb", "o/q4", "o/q5"}},
		{"project known filters", issue("WEB", "Q4"), "", "", []string{"o/anyweb", "o/q4"}},
		{"project known, label settles", issue("WEB", "Q5", "repo:q5"), "", "o/q5", []string{"o/anyweb", "o/q5"}},
		{"project known, label names a filtered-out repo", issue("WEB", "Q5", "repo:q4"), "", "", []string{"o/anyweb", "o/q5"}},
		{"project matches nothing but the open entry", issue("WEB", "Q9"), "", "o/anyweb", []string{"o/anyweb"}},
		{"other workspace", Issue{Issue: tracker.Issue{Ref: tracker.Ref{Workspace: "other", Team: "ENG", N: 1}}}, "", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Resolve(tt.issue, tt.section, cfg)
			if got.Repo != tt.want || got.Resolved() != (tt.want != "") {
				t.Errorf("Repo = %q, want %q", got.Repo, tt.want)
			}
			if !slices.Equal(got.Candidates, tt.cands) {
				t.Errorf("Candidates = %v, want %v", got.Candidates, tt.cands)
			}
		})
	}
}
