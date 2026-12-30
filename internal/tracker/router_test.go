package tracker_test

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func TestRouterSendsEachRefToItsTracker(t *testing.T) {
	t.Parallel()
	gh, lin, jira := trackertest.New(t), trackertest.New(t), trackertest.New(t)
	jref := tracker.Ref{Site: "acme", Team: "ENG", N: 2}
	jira.Add(tracker.Issue{Ref: jref})
	gref := tracker.Ref{Repo: "o/r", N: 1}
	lref := tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}
	bref := tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}
	bw := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: gref})
	lin.Add(tracker.Issue{Ref: lref})
	bw.Add(tracker.Issue{Ref: bref})
	r := tracker.Router{GitHub: gh, Linear: lin, Jira: jira, Beadwork: bw}
	for _, ref := range []tracker.Ref{gref, lref, jref, bref} {
		if _, err := r.Issue(t.Context(), ref); err != nil {
			t.Fatal(err)
		}
		if err := r.Comment(t.Context(), ref, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	if got := gh.Reads(); len(got) != 1 || got[0] != gref {
		t.Errorf("github read %v", got)
	}
	if got := lin.Reads(); len(got) != 1 || got[0] != lref {
		t.Errorf("linear read %v", got)
	}
	if got := jira.Reads(); len(got) != 1 || got[0] != jref {
		t.Errorf("jira read %v", got)
	}
	if got := bw.Reads(); len(got) != 1 || got[0] != bref {
		t.Errorf("beadwork read %v", got)
	}
	if len(gh.Log()) != 1 || len(lin.Log()) != 1 || len(bw.Log()) != 1 {
		t.Errorf("logs %v %v %v", gh.Log(), lin.Log(), bw.Log())
	}
}

func TestRouterMissingSide(t *testing.T) {
	t.Parallel()
	r := tracker.Router{GitHub: trackertest.New(t)}
	if _, err := r.Issue(t.Context(), tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}); err == nil {
		t.Error("a Linear ref with no Linear tracker read")
	}
	if _, err := r.Issue(t.Context(), tracker.Ref{Site: "acme", Team: "ENG", N: 2}); err == nil || !strings.Contains(err.Error(), "jira") {
		t.Errorf("a Jira ref with no Jira tracker: %v", err)
	}
	if _, err := r.Issue(t.Context(), tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}); err == nil || !strings.Contains(err.Error(), "bw") {
		t.Errorf("a beadwork ref with no beadwork tracker: %v", err)
	}
	if _, err := (tracker.Router{}).Issue(t.Context(), tracker.Ref{Repo: "o/r", N: 1}); err == nil {
		t.Error("a GitHub ref with no GitHub tracker read")
	}
	if _, err := r.Ready(t.Context(), "o/r", tracker.Filter{}); err == nil {
		t.Error("Ready routed")
	}
}
