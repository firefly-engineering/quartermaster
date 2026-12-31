package dispatch

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// notReady is the worklog's refusal of a dispatch of id in repo, whose template is missing.
func notReady(id, repo string) error {
	return fmt.Errorf("%s: %w: run `worklog environment prepare box %s`", id, worklog.ErrNotReady, repo)
}

// TestTemplateWaitIsPerProject: a missing template holds its project alone, takes no slot, and is one
// line and one event, naming the command, whatever the issues that wait.
func TestTemplateWaitIsPerProject(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	for _, n := range []int{1, 2, 3} {
		f.Add(ready("o/a", n))
	}
	f.Add(ready("o/b", 4))
	n := &notes{failDisp: map[string]error{}}
	for _, id := range []string{"a-1", "a-2", "a-3"} {
		n.failDisp[id] = notReady(id, "o/a")
	}
	s, out := newSink(), &strings.Builder{}
	// One slot: the refused project must give it back.
	err := Pass{Notes: n, GitHub: f, Out: out, Events: s}.Run(t.Context(), boxed(ghCfg(1, "o/a", "o/b"), "o/a", "o/b"))
	if err != nil {
		t.Fatalf("a missing template is a failure: %v", err)
	}
	if strings.Count(out.String(), "waits on its template") != 1 || !strings.Contains(out.String(), "o/a waits on its template: ") ||
		!strings.Contains(out.String(), "`worklog environment prepare box o/a`") || !strings.Contains(out.String(), "dispatched ^b-4 in o/b") {
		t.Errorf("out:\n%s", out)
	}
	if len(s.raised) != 1 || !strings.HasPrefix(s.raised["template o/a"], "work in o/a waits (o/a#1, o/a#2, o/a#3): ") || !strings.Contains(s.raised["template o/a"], "`worklog environment prepare box o/a`") ||
		!s.cleared["error o/a"] || !s.cleared["template o/b"] {
		t.Errorf("raised %q, cleared %v", s.raised, s.cleared)
	}
}

// TestTemplateWaitUnfetched: the line says too that the refusal may rest on an old trunk.
func TestTemplateWaitUnfetched(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	n := &notes{failDisp: map[string]error{"a-1": fmt.Errorf("%w%so/a: its trunk is as last fetched: x", notReady("a-1", "o/a"), vocab.RefusalWarning)}}
	out := &strings.Builder{}
	if err := (Pass{Notes: n, GitHub: f, Out: out, Events: newSink()}).Run(t.Context(), boxed(ghCfg(1, "o/a"), "o/a")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "prepare box o/a`; warning: o/a: its trunk is as last fetched: x\n") {
		t.Errorf("out:\n%s", out)
	}
}

// TestTemplateWaitNamesTheFirst: an event names the first of many issues, and counts the others.
func TestTemplateWaitNamesTheFirst(t *testing.T) {
	t.Parallel()
	f, n := trackertest.New(t), &notes{failDisp: map[string]error{}}
	for i := range 7 {
		f.Add(ready("o/a", i+1))
		id := fmt.Sprintf("a-%d", i+1)
		n.failDisp[id] = notReady(id, "o/a")
	}
	s := newSink()
	if err := (Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Events: s}).Run(t.Context(), boxed(ghCfg(1, "o/a"), "o/a")); err != nil {
		t.Fatal(err)
	}
	if got := s.raised["template o/a"]; !strings.HasPrefix(got, "work in o/a waits (o/a#1, o/a#2, o/a#3, o/a#4, o/a#5 and 2 more): ") {
		t.Errorf("raised %q", got)
	}
}

// TestTemplateWaitOnAMachine: the event names what the refusal does, a machine, and not the environment of
// the project.
func TestTemplateWaitOnAMachine(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	u := vocab.Unprepared{Machine: "shirka", Repo: "o/a"}
	n := &notes{failDisp: map[string]error{"a-1": fmt.Errorf("a-1: %w: run `%s`", worklog.ErrNotReady, u.Command())}}
	s := newSink()
	if err := (Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Events: s}).Run(t.Context(), boxed(ghCfg(1, "o/a"), "o/a")); err != nil {
		t.Fatal(err)
	}
	if got := s.raised["template o/a"]; got != events.TemplateMissing(u, "o/a#1").Title || !strings.Contains(got, "machine shirka is not prepared for it; run `worklog environment prepare --machine shirka o/a`") {
		t.Errorf("raised %q", s.raised)
	}
}

// TestTemplateWaitOfAnUnblock: an unblock waits likewise, with no record of it written and no backoff,
// and the project's picks with it.
func TestTemplateWaitOfAnUnblock(t *testing.T) {
	t.Parallel()
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5), inReview("o/r", "r-6", 6)}},
		failDisp: map[string]error{"r-5": notReady("r-5", "o/r"), "r-6": notReady("r-6", "o/r")}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1"), pr(6, "sha2")}},
		checks: map[string][]automerge.Check{"sha1": {red("lint")}, "sha2": {red("lint")}}}
	f := trackertest.New(t)
	f.Add(ready("o/r", 7))
	bo, err := backoff.Open(filepath.Join(t.TempDir(), backoff.File), 5*time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s := newSink()
	for range 2 { // the second is a tick later, with nothing changed
		out := &strings.Builder{}
		err = Pass{Notes: n, Reviews: rv, GitHub: f, Backoff: bo, Out: out, Events: s}.Run(t.Context(), boxed(ghCfg(1, "o/r"), "o/r"))
		if err != nil || strings.Count(out.String(), "waits on its template") != 1 || len(n.parts) != 0 || len(n.log) != 0 {
			t.Errorf("err %v, parts %v, log %q, out:\n%s", err, n.parts, n.log, out)
		}
	}
	if len(s.raised) != 1 || !strings.HasPrefix(s.raised["template o/r"], "work in o/r waits (^r-5, ^r-6, o/r#7): ") {
		t.Errorf("raised %q", s.raised)
	}
	n.failDisp = nil
	s = newSink()
	if err := (Pass{Notes: n, Reviews: rv, GitHub: f, Backoff: bo, Events: s}).Run(t.Context(), boxed(ghCfg(1, "o/r"), "o/r")); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(n.log, "dispatch r-5 fresh instruction") || !s.cleared["template o/r"] {
		t.Errorf("log %q, cleared %v", n.log, s.cleared)
	}
}

// TestTemplateWaitOfAnUnblockOnItsMachine: an unblock that waits for the machine with its checkout holds no pick back, whose
// own wait for the project's environment is raised beside it.
func TestTemplateWaitOfAnUnblockOnItsMachine(t *testing.T) {
	t.Parallel()
	there := vocab.Unprepared{Machine: "shirka", Repo: "o/r"}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}},
		failDisp: map[string]error{"r-5": fmt.Errorf("r-5: %w: %s", worklog.ErrNotReady, there.Run("")), "r-7": notReady("r-7", "o/r")}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	f := trackertest.New(t)
	f.Add(ready("o/r", 7))
	rec := events.New(nil)
	if err := (Pass{Notes: n, Reviews: rv, GitHub: f, Events: rec}).Run(t.Context(), boxed(ghCfg(1, "o/r"), "o/r")); err != nil {
		t.Fatal(err)
	}
	want := []events.Wait{{For: there, Items: "^r-5"}, {For: vocab.Unprepared{Environment: "box", Repo: "o/r"}, Items: "o/r#7"}}
	if got := rec.Waits(); !slices.Equal(got, want) {
		t.Errorf("waits %+v, want %+v", got, want)
	}
}

// TestTemplateWaitOfOneOfSeveral: of a project whose runs each get one of several environments, what one of them lacks holds
// back the work that would get it alone, each that is missing is asked for, and a dispatch into one closes no event of another.
func TestTemplateWaitOfOneOfSeveral(t *testing.T) {
	t.Parallel()
	there := vocab.Unprepared{Machine: "shirka", Repo: "o/a"}
	away := func(id string) error { return fmt.Errorf("%s: %w: %s", id, worklog.ErrNotReady, there.Run("")) }
	cfg := boxed(ghCfg(3, "o/a"), "o/a")
	cfg.NeedsLabelPrefix = "needs:"
	p := cfg.Projects["o/a"]
	p.EnvironmentPerRun = true
	cfg.Projects["o/a"] = p
	f := trackertest.New(t)
	f.Add(ready("o/a", 1, "needs:macos"))
	f.Add(ready("o/a", 2, "needs:macos"))
	f.Add(ready("o/a", 3, "needs:linux"))
	n := &notes{failDisp: map[string]error{"a-1": notReady("a-1", "o/a"), "a-3": away("a-3")}}
	rec, out := events.New(nil), &strings.Builder{}
	if err := (Pass{Notes: n, GitHub: f, Out: out, Events: rec}).Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	want := []events.Wait{{For: vocab.Unprepared{Environment: "box", Repo: "o/a"}, Items: "o/a#1, o/a#2"}, {For: there, Items: "o/a#3"}}
	if got := rec.Waits(); !slices.Equal(got, want) || strings.Contains(out.String(), "dispatched") {
		t.Errorf("waits %+v, want %+v, out:\n%s", got, want, out)
	}

	delete(n.failDisp, "a-3")
	s, out := newSink(), &strings.Builder{}
	if err := (Pass{Notes: n, GitHub: f, Out: out, Events: s}).Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "dispatched ^a-3 in o/a") || !strings.HasPrefix(s.raised["template o/a"], "work in o/a waits (o/a#1, o/a#2): ") {
		t.Errorf("raised %q, out:\n%s", s.raised, out)
	}
	f, s = trackertest.New(t), newSink()
	f.Add(ready("o/a", 4, "needs:linux"))
	if err := (Pass{Notes: &notes{}, GitHub: f, Out: &strings.Builder{}, Events: s}).Run(t.Context(), cfg); err != nil || s.cleared["template o/a"] {
		t.Errorf("err %v, cleared %v, want the event of the other environment kept", err, s.cleared)
	}
}

// TestTemplateWaitIsNoStaleSkip: however long it lasts, no stale event is raised for the issue.
func TestTemplateWaitIsNoStaleSkip(t *testing.T) {
	t.Parallel()
	s := newStaleTicks(t)
	s.cfg = boxed(s.cfg, "o/r")
	s.n.failDisp = map[string]error{"r-1": notReady("r-1", "o/r")}
	s.tick(0)
	s.tick(24 * time.Hour)
	s.want()
	if len(s.n.written) != 1 || !strings.HasPrefix(s.n.written[0], "bosun-template-o-r: ") {
		t.Errorf("events written: %q, want the template's once", s.n.written)
	}
}

// TestTemplateEventCloses: the event closes once a dispatch gets past the template, or a pass that
// looked at all of the project's work finds none waiting; a pass that could not tell leaves it.
func TestTemplateEventCloses(t *testing.T) {
	t.Parallel()
	running := worklog.Item{Repo: "o/z", ID: "z", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/z"}}
	awaiting := worklog.Item{Repo: "o/r", ID: "r-9", State: "IN_PROGRESS", Phase: vocab.PhaseAwaiting, Dispatch: &vocab.Marker{Ws: "/w/r-9"}}
	unready := func(p *Pass) { p.Reviews = nil }
	for _, tt := range []struct {
		name  string
		set   func(s *staleTicks)
		pass  func(p *Pass)
		close bool
	}{
		{"dispatched", func(*staleTicks) {}, nil, true},
		{"refused at the cap, which comes after", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": fullEnv("r-1")} }, nil, true},
		{"no machine free, which may be asked first", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": busyMachines("r-1")} }, nil, false},
		{"nothing ready", func(s *staleTicks) { s.gh = trackertest.New(s.t) }, nil, true},
		{"switched off, which is the tick's to close", func(s *staleTicks) { s.cfg, s.off = ghCfg(3), []string{"o/r"} }, nil, false},
		{"still missing", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": notReady("r-1", "o/r")} }, nil, false},
		{"cap full", func(s *staleTicks) {
			s.cfg.Dispatch.Max = 1
			s.n.day.Items = append(s.n.day.Items, running)
		}, nil, false},
		{"picks held", func(s *staleTicks) {
			s.cfg.Dispatch.MaxInReview = new(int)
		}, nil, false},
		{"listing failed", func(s *staleTicks) { s.gh.FailReady("o/r", errors.New("boom")) }, nil, false},
		{"another failure", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": errors.New("no rex")} }, nil, false},
		{"claimed meanwhile", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": worklog.ErrClaimed} }, nil, false},
		{"preflight fails", func(*staleTicks) {}, func(p *Pass) {
			p.Rituals = quotaRituals
			p.Preflight = map[string][]string{worklog.PreflightKey("box", "agy"): {"harness agy: x"}}
		}, false},
		{"a run between two stages", func(s *staleTicks) {
			s.gh = trackertest.New(s.t)
			s.n.day.Items = append(s.n.day.Items, awaiting)
		}, nil, false},
		{"dispatched, with a run between two stages", func(s *staleTicks) {
			s.n.day.Items = append(s.n.day.Items, awaiting)
		}, nil, false},
		{"an unblock not looked at", func(s *staleTicks) {
			s.gh = trackertest.New(s.t)
			s.n.day.Items = append(s.n.day.Items, inReview("o/r", "r-5", 5))
		}, unready, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newStaleTicks(t)
			s.cfg = boxed(s.cfg, "o/r")
			s.n.day.Items = []worklog.Item{{Repo: "o/r", Kind: vocab.KindEvent, ID: "bosun-template-o-r", State: "TODO",
				Title: events.TemplateMissing(vocab.Unprepared{Environment: "box", Repo: "o/r"}).Title}}
			tt.set(s)
			rec := events.New(nil)
			p := Pass{Notes: s.n, GitHub: s.gh, Out: &strings.Builder{}, Events: rec, Off: s.off}
			if tt.pass != nil {
				tt.pass(&p)
			}
			_ = p.Run(t.Context(), s.cfg) // some of these are failures of the pass
			if err := rec.Flush(t.Context(), s.n); err != nil {
				t.Fatal(err)
			}
			if _, closed := s.n.closed["bosun-template-o-r"]; closed != tt.close {
				t.Errorf("closed %v, want %v", closed, tt.close)
			}
		})
	}
}
