package tracker_test

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func TestRouterSendsEachRefToItsTracker(t *testing.T) {
	t.Parallel()
	gh, lin := trackertest.New(t), trackertest.New(t)
	gref := tracker.Ref{Repo: "o/r", N: 1}
	lref := tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}
	gh.Add(tracker.Issue{Ref: gref})
	lin.Add(tracker.Issue{Ref: lref})
	r := tracker.Router{GitHub: gh, Linear: lin}
	for _, ref := range []tracker.Ref{gref, lref} {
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
	if len(gh.Log()) != 1 || len(lin.Log()) != 1 {
		t.Errorf("logs %v %v", gh.Log(), lin.Log())
	}
}

func TestRouterMissingSide(t *testing.T) {
	t.Parallel()
	r := tracker.Router{GitHub: trackertest.New(t)}
	if _, err := r.Issue(t.Context(), tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}); err == nil {
		t.Error("a Linear ref with no Linear tracker read")
	}
	if _, err := (tracker.Router{}).Issue(t.Context(), tracker.Ref{Repo: "o/r", N: 1}); err == nil {
		t.Error("a GitHub ref with no GitHub tracker read")
	}
	if _, err := r.Ready(t.Context(), "o/r", tracker.Filter{}); err == nil {
		t.Error("Ready routed")
	}
}
