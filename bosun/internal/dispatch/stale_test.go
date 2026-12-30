package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// eventNotes is notes whose event records stay: written ones are open, closed ones are read by
// id.
type eventNotes struct {
	*notes
	written []string // the title of every event record written
}

func (n *eventNotes) UpsertItem(ctx context.Context, it worklog.NewItem) (worklog.Item, error) {
	if it.Kind != vocab.KindEvent {
		return n.notes.UpsertItem(ctx, it)
	}
	n.written = append(n.written, it.ID+": "+it.Title)
	if i := slices.IndexFunc(n.day.Items, func(x worklog.Item) bool { return x.ID == it.ID }); i >= 0 {
		n.day.Items[i].Title = it.Title
		return n.day.Items[i], nil
	}
	rec := worklog.Item{Repo: it.Repo, Kind: it.Kind, ID: it.ID, Title: it.Title, State: "TODO"}
	n.day.Items = append(n.day.Items, rec)
	return rec, nil
}

func (n *eventNotes) Transition(ctx context.Context, id, to, summary string) (worklog.Item, error) {
	i := slices.IndexFunc(n.day.Items, func(it worklog.Item) bool { return it.ID == id })
	if i >= 0 && to == "DONE" {
		it := n.day.Items[i]
		it.State = to
		n.closed[id] = it
		n.day.Items = slices.Delete(n.day.Items, i, i+1)
	}
	return n.notes.Transition(ctx, id, to, summary)
}

// staleTicks runs passes with a stale_after of 30 minutes, one per call to tick.
type staleTicks struct {
	t    *testing.T
	n    *eventNotes
	gh   *trackertest.Fake
	cfg  config.Config
	path string
	now  time.Time
	off  []string
}

func newStaleTicks(t *testing.T, items ...worklog.Item) *staleTicks {
	t.Helper()
	gh := trackertest.New(t)
	gh.Add(ready("o/r", 1))
	return &staleTicks{t: t, gh: gh, cfg: ghCfg(3, "o/r"), path: filepath.Join(t.TempDir(), stale.File),
		now: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC),
		n:   &eventNotes{notes: &notes{day: worklog.Day{Items: items}, closed: map[string]worklog.Item{}}}}
}

// tick runs a pass d after the last one, and writes its events.
func (s *staleTicks) tick(d time.Duration) {
	s.t.Helper()
	s.now = s.now.Add(d)
	st, err := stale.Open(s.path, 30*time.Minute)
	if err != nil {
		s.t.Fatal(err)
	}
	st.Now = func() time.Time { return s.now }
	rec := events.New(nil)
	// A failed dispatch is the pass's error, which some tests want.
	_ = Pass{Notes: s.n, GitHub: s.gh, Out: &strings.Builder{}, Events: rec, Stale: st, Off: s.off}.Run(s.t.Context(), s.cfg)
	if err := rec.Flush(s.t.Context(), s.n); err != nil {
		s.t.Fatal(err)
	}
	if err := st.Save(); err != nil {
		s.t.Fatal(err)
	}
}

// open are the ids of the open stale events.
func (s *staleTicks) open() []string {
	var ids []string
	for _, it := range s.n.day.Items {
		if strings.HasPrefix(it.ID, "bosun-stale-") {
			ids = append(ids, it.ID)
		}
	}
	return ids
}

func (s *staleTicks) want(ids ...string) {
	s.t.Helper()
	if got := s.open(); !slices.Equal(got, ids) {
		s.t.Errorf("at %s: open events %q, want %q", s.now.Format("15:04"), got, ids)
	}
}

var todoTriage = worklog.Item{Repo: "o/r", Kind: "triage", ID: "r-1", State: "TODO", Ref: "o/r#1"}

const staleID = "bosun-stale-r-1-o-r"

func TestStaleSkipRaisesOnceAndClosesOnDispatch(t *testing.T) {
	t.Parallel()
	s := newStaleTicks(t, todoTriage)
	s.tick(0)
	s.tick(30 * time.Minute) // not longer than the threshold
	s.want()
	s.tick(time.Minute)
	s.want(staleID)
	s.tick(5 * time.Minute)
	s.tick(5 * time.Minute)
	wantTitle := staleID + ": bosun has skipped o/r#1 since 2026-12-24 09:00 UTC: ^r-1 is a TODO triage record, not an issue; fix the cause, or start the issue yourself"
	if !slices.Equal(s.n.written, []string{wantTitle}) {
		t.Errorf("written %q, want once %q", s.n.written, wantTitle)
	}

	s.n.day.Items[0].Kind = vocab.KindIssue // the developer fixes the record
	s.tick(5 * time.Minute)
	if !slices.Contains(s.n.log, "dispatch r-1 fresh") {
		t.Fatalf("log %q, want a dispatch", s.n.log)
	}
	s.want()
}

func TestStaleSkipRecurrenceAndChangedReason(t *testing.T) {
	t.Parallel()
	s := newStaleTicks(t, todoTriage)
	s.tick(0)
	s.tick(20 * time.Minute)
	s.n.day.Items[0].Kind = "decision" // another reason: the clock starts over
	s.tick(20 * time.Minute)
	s.want()
	s.tick(31 * time.Minute)
	s.want(staleID)
	s.n.day.Items[0].Kind = "action"
	s.tick(time.Minute) // the reason went: closed, and the next one is a new record
	s.want()
	s.tick(31 * time.Minute)
	s.want(staleID + "-again-2")
}

func TestStaleSkipClosesWhenNoLongerReady(t *testing.T) {
	t.Parallel()
	s := newStaleTicks(t, todoTriage)
	s.tick(0)
	s.tick(31 * time.Minute)
	s.want(staleID)

	// A listing that fails says nothing: the event stays.
	s.gh.FailReady("o/r", errors.New("boom"))
	s.tick(time.Minute)
	s.want(staleID)

	s.gh = trackertest.New(t) // the issue is no longer ready
	s.tick(time.Minute)
	s.want()
}

func TestStaleSkipClosesWhenTheProjectIsSwitchedOff(t *testing.T) {
	t.Parallel()
	s := newStaleTicks(t, todoTriage)
	s.tick(0)
	s.tick(31 * time.Minute)
	s.want(staleID)
	s.cfg = ghCfg(3)
	s.off = []string{"o/r"}
	s.tick(time.Minute)
	s.want()
}

func TestStaleSkipReasons(t *testing.T) {
	t.Parallel()
	rec := func(state, pane string) worklog.Item {
		return worklog.Item{Repo: "o/r", Kind: "issue", ID: "r-1", State: state, Ref: "o/r#1", Dispatch: &vocab.Marker{Pane: pane}}
	}
	for _, tt := range []struct {
		name  string
		set   func(s *staleTicks)
		event bool
	}{
		{"full cap", func(s *staleTicks) {
			s.cfg.Dispatch.Max = 1
			s.n.day.Items = []worklog.Item{{Repo: "o/z", ID: "z", State: "IN_PROGRESS", Dispatch: &vocab.Marker{Ws: "/w/z"}}}
		}, false},
		{"open blocker", func(s *staleTicks) {
			s.gh = trackertest.New(t)
			s.gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 2}, State: tracker.Open})
			s.gh.Add(blockedBy(ready("o/r", 1), blocker("o/r", 2, tracker.Open)))
		}, false},
		{"in progress", func(s *staleTicks) { s.n.day.Items = []worklog.Item{rec("IN_PROGRESS", "")} }, false},
		{"in review", func(s *staleTicks) { s.n.day.Items = []worklog.Item{rec("IN_REVIEW", "")} }, false},
		{"waiting", func(s *staleTicks) { s.n.day.Items = []worklog.Item{rec("WAITING", "")} }, false},
		{"done", func(s *staleTicks) { s.n.closed["r-1"] = rec("DONE", "") }, true},
		{"dropped", func(s *staleTicks) { s.n.closed["r-1"] = rec("DROPPED", "") }, true},
		{"TODO with a pane", func(s *staleTicks) { s.n.day.Items = []worklog.Item{rec("TODO", "w1/p2")} }, true},
		{"failing dispatch", func(s *staleTicks) { s.n.failDisp = map[string]error{"r-1": errors.New("no rex")} }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newStaleTicks(t)
			tt.set(s)
			s.tick(0)
			s.tick(24 * time.Hour)
			if got := s.open(); (len(got) > 0) != tt.event {
				t.Errorf("open events %q, want one = %v", got, tt.event)
			}
		})
	}
}
