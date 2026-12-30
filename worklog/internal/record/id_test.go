package record

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

func ref(t *testing.T, s string) tracker.Ref {
	t.Helper()
	r, err := tracker.ParseRef(s, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCheckIDOfARefsID(t *testing.T) {
	t.Parallel()
	tests := []struct{ ref, id, qualified string }{
		{"firefly-engineering/quartermaster#268", "quartermaster-268", "firefly-engineering-quartermaster-268"},
		{"a/Web#12", "web-12", "a-web-12"},
		{"b/web#12", "web-12", "b-web-12"}, // the collision with a/web#12: the store gives b's the qualified id
		{"o/my.repo_x#7", "my-repo-x-7", "o-my-repo-x-7"},
		{"acme/ENG-412", "acme-eng-412", "acme-eng-412"},
		{"jira:acme/ENG-412", "jira-acme-eng-412", "jira-acme-eng-412"},
		{"my-space/ENG-1", "my-space-eng-1", "my-space-eng-1"},
		{"beadwork:acme/web/bw-a1b2", "beadwork-bw-a1b2", "beadwork-acme-web-bw-a1b2"},
		{"beadwork:acme/web/bw-a1b2.3", "beadwork-bw-a1b2-3", "beadwork-acme-web-bw-a1b2-3"},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()
			r := ref(t, tt.ref)
			if got := vocab.RecordID(r); got != tt.id {
				t.Errorf("ID = %q, want %q", got, tt.id)
			}
			if got := vocab.QualifiedRecordID(r); got != tt.qualified {
				t.Errorf("QualifiedID = %q, want %q", got, tt.qualified)
			}
			if err := CheckID(vocab.RecordID(r)); err != nil {
				t.Error(err)
			}
			if err := CheckID(vocab.QualifiedRecordID(r)); err != nil {
				t.Error(err)
			}
		})
	}
	if vocab.RecordID(tracker.Ref{}) != "" || vocab.QualifiedRecordID(tracker.Ref{}) != "" {
		t.Error("the zero ref has an id")
	}
}

func TestCheckID(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"a", "triage-web-12", "x1-y2", strings.Repeat("a", maxID)} {
		if err := CheckID(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-a", "a-", "a--b", "A", "a b", "a/b", "../x", "a.md", "é", strings.Repeat("a", maxID+1)} {
		if err := CheckID(bad); !errors.Is(err, ErrBadID) {
			t.Errorf("%q: got %v, want ErrBadID", bad, err)
		}
	}
}
