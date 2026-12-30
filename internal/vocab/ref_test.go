package vocab

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func TestRecordIDAndBranchOfARef(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name              string
		ref               tracker.Ref
		id, qualified, br string
	}{
		{"github", tracker.Ref{Repo: "acme/My_Repo.js", N: 3}, "my-repo-js-3", "acme-my-repo-js-3", "issue-3"},
		{"linear", tracker.Ref{Workspace: "acme", Team: "ENG", N: 412}, "acme-eng-412", "acme-eng-412", "eng-412"},
		{"jira", tracker.Ref{Site: "acme", Team: "ENG", N: 412}, "jira-acme-eng-412", "jira-acme-eng-412", "eng-412"},
		{"beadwork", tracker.Ref{Repo: "o/r", Task: "BW-a1b2.3"}, "beadwork-bw-a1b2-3", "beadwork-o-r-bw-a1b2-3", "bw-a1b2-3"},
		{"invalid", tracker.Ref{}, "", "", ""},
	} {
		if got := RecordID(c.ref); got != c.id {
			t.Errorf("%s: RecordID = %q, want %q", c.name, got, c.id)
		}
		if got := QualifiedRecordID(c.ref); got != c.qualified {
			t.Errorf("%s: QualifiedRecordID = %q, want %q", c.name, got, c.qualified)
		}
		if got := Branch(c.ref); got != c.br {
			t.Errorf("%s: Branch = %q, want %q", c.name, got, c.br)
		}
	}
}

func TestPRNumber(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{
		"https://github.com/o/r/pull/12":  12,
		"https://github.com/O/R/pull/12/": 12,
		"o/r#13":                          13,
		" o/r#14 ":                        14,
		"o/x#1":                           0,
		"o/r#x":                           0,
		"https://github.com/o/r/issues/3": 0,
		"":                                0,
		"#5":                              0,
	} {
		if got, ok := PRNumber(in, "o/r"); got != want || ok != (want != 0) {
			t.Errorf("PRNumber(%q) = %d, %v, want %d", in, got, ok, want)
		}
	}
}

func TestNeeds(t *testing.T) {
	t.Parallel()
	labels := []string{"needs-info", "needs:nix", "Needs: macOS", "needs:nix", "bug"}
	if got := Needs(labels, "needs:"); !slices.Equal(got, []string{"macos", "nix"}) {
		t.Errorf("needs %q", got)
	}
	if got := Needs(labels, ""); got != nil {
		t.Errorf("needs %q with no prefix", got)
	}
}
