package dispatch

import (
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

// sink records what a pass reports to the events: the title of what it raised, and what it cleared.
type sink struct {
	raised  map[string]string // "<kind> <repo>" to the title
	cleared map[string]bool
}

func newSink() *sink { return &sink{raised: map[string]string{}, cleared: map[string]bool{}} }

func (s *sink) Raise(e events.Event)             { s.raised[string(e.Kind)+" "+e.Repo] = e.Title }
func (s *sink) Clear(k events.Kind, repo string) { s.cleared[string(k)+" "+repo] = true }

func runWith(t *testing.T, s *sink, n *notes, gh, lin *trackertest.Fake, cfg config.Config) error {
	t.Helper()
	p := Pass{Notes: n, Out: &strings.Builder{}, Events: s}
	if gh != nil {
		p.GitHub = gh
	}
	if lin != nil {
		p.Linear = lin
	}
	return p.Run(t.Context(), cfg)
}

func TestEventHoldPerProjectWithReviews(t *testing.T) {
	t.Parallel()
	limit := 2
	cfg := ghCfg(9, "o/a", "o/b", "o/c")
	cfg.Dispatch.MaxInReview = &limit
	items := []worklog.Item{{Repo: "o/a", ID: "a1", State: "IN_REVIEW"}, {Repo: "o/a", ID: "a2", State: "IN_REVIEW"},
		{Repo: "o/b", ID: "b1", State: "IN_REVIEW"}}
	s := newSink()
	if err := runWith(t, s, &notes{day: worklog.Day{Items: items}}, trackertest.New(t), nil, cfg); err != nil {
		t.Fatal(err)
	}
	if len(s.raised) != 2 || !strings.Contains(s.raised["hold o/a"], "3 IN_REVIEW item(s) wait on you (2 in o/a), max_in_review is 2") ||
		!strings.Contains(s.raised["hold o/b"], "(1 in o/b)") {
		t.Errorf("raised %v", s.raised)
	}
	if !s.cleared["hold o/c"] || s.cleared["hold o/a"] {
		t.Errorf("cleared %v: the project with no review is clear, the others are held", s.cleared)
	}
	if s.cleared["triage o/a"] || !s.cleared["error o/a"] {
		t.Errorf("cleared %v: a held pass did not look at triage", s.cleared)
	}

	// Below the limit, or with none set, every project is clear.
	for _, l := range []*int{nil, new(int)} {
		if l != nil {
			*l = 9
		}
		cfg.Dispatch.MaxInReview = l
		s = newSink()
		if err := runWith(t, s, &notes{day: worklog.Day{Items: items}}, trackertest.New(t), nil, cfg); err != nil {
			t.Fatal(err)
		}
		if len(s.raised) != 0 || !s.cleared["hold o/a"] || !s.cleared["hold o/b"] || !s.cleared["hold o/c"] {
			t.Errorf("limit %v: raised %v cleared %v", l, s.raised, s.cleared)
		}
	}
}

func TestEventErrorPerProject(t *testing.T) {
	t.Parallel()
	// No GitHub tracker is a failure of every project; a project that works is clear.
	cfg := ghCfg(9, "o/a", "o/b")
	s := newSink()
	if err := runWith(t, s, &notes{}, nil, nil, cfg); err == nil {
		t.Fatal("want the pass's error")
	}
	if len(s.raised) != 2 || !strings.Contains(s.raised["error o/a"], "bosun's dispatch pass failed for o/a: dispatch: o/a: gh is not available") {
		t.Errorf("raised %v", s.raised)
	}
	if s.cleared["error o/a"] {
		t.Errorf("cleared %v", s.cleared)
	}

	// A dispatch that fails is its project's failure; the clean one is clear.
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	s = newSink()
	n := &notes{failDisp: map[string]error{"a-1": errors.New("rex not found on PATH")}}
	if err := runWith(t, s, n, f, nil, ghCfg(9, "o/a", "o/b")); err == nil {
		t.Fatal("want the pass's error")
	}
	if !strings.Contains(s.raised["error o/a"], "rex not found on PATH") || !s.cleared["error o/b"] || len(s.raised) != 1 {
		t.Errorf("raised %v cleared %v", s.raised, s.cleared)
	}

	// A clean pass clears them all.
	s = newSink()
	if err := runWith(t, s, &notes{}, trackertest.New(t), nil, ghCfg(9, "o/a", "o/b")); err != nil {
		t.Fatal(err)
	}
	if len(s.raised) != 0 || !s.cleared["error o/a"] || !s.cleared["error o/b"] {
		t.Errorf("raised %v cleared %v", s.raised, s.cleared)
	}
}

func TestEventTriageFailure(t *testing.T) {
	t.Parallel()
	// The triage dispatch fails: a triage event for the project that holds it, and no error event
	// (the failure is the triage's own).
	f := trackertest.New(t)
	f.Add(linReady(1))
	s := newSink()
	n := &notes{failDisp: map[string]error{"which-repo-eng-1": errors.New("rex not found on PATH")}}
	if err := runWith(t, s, n, nil, f, linearCfg(true)); err == nil {
		t.Fatal("want the pass's error")
	}
	if !strings.Contains(s.raised["triage o/api"], "bosun could not dispatch the triage of acme/ENG-1: dispatch: acme/ENG-1: triage ^which-repo-eng-1 stays TODO: rex not found") ||
		len(s.raised) != 1 || s.cleared["triage o/api"] || !s.cleared["triage o/web"] || !s.cleared["error o/api"] {
		t.Errorf("raised %v cleared %v", s.raised, s.cleared)
	}

	// It works the next tick: clear.
	s = newSink()
	if err := runWith(t, s, &notes{}, nil, f, linearCfg(true)); err != nil {
		t.Fatal(err)
	}
	if len(s.raised) != 0 || !s.cleared["triage o/api"] {
		t.Errorf("raised %v cleared %v", s.raised, s.cleared)
	}

	// No triage due: clear. A triage the caps left for the next pass: untouched, so an earlier
	// failure is not closed by a pass that did not try again.
	s = newSink()
	if err := runWith(t, s, &notes{}, trackertest.New(t), nil, ghCfg(9, "o/a")); err != nil || !s.cleared["triage o/a"] {
		t.Errorf("err %v cleared %v", err, s.cleared)
	}
	cfg := linearCfg(true)
	cfg.Dispatch.Max = 0
	s = newSink()
	if err := runWith(t, s, &notes{}, nil, f, cfg); err != nil {
		t.Fatal(err)
	}
	if s.cleared["triage o/api"] || len(s.raised) != 0 {
		t.Errorf("raised %v cleared %v", s.raised, s.cleared)
	}
}
