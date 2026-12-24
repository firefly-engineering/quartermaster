package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A follow-up's label is never a state label: ready-for-agent would start the filed issue.
func TestFollowupLabelIsNoStateLabel(t *testing.T) {
	t.Parallel()
	for label, ok := range map[string]bool{"bot": true, "": true, "Ready-For-Agent": false, "needs-triage": false, "a,b": false} {
		err := validatePublish(Config{Publish: Publish{FollowupLabel: label}})
		if (err == nil) != ok {
			t.Errorf("%q: err %v", label, err)
		}
	}
}

// A follow-up may name a repository with its own entry, or one of an owner table that has a
// checkout.
func TestProjectsReaches(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "acme", "here"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := Projects{Root: root, Repos: map[string]Project{"o/named": {}}, Wildcards: map[string]Project{"acme": {}}}
	for repo, want := range map[string]bool{"o/Named": true, "acme/here": true, "acme/gone": false, "o/other": false} {
		if got := p.Reaches(repo); got != want {
			t.Errorf("Reaches(%s) = %v", repo, got)
		}
	}
}
