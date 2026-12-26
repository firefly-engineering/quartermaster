package dispatch

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/breaker"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// breakerPass runs the pass over o/r and o/s, both opted into triage, with the breaker's state
// at path, reread as a tick does.
func breakerPass(t *testing.T, path string, n *notes, gh tracker.Tracker, status map[string]string) (*sink, string) {
	t.Helper()
	st, err := breaker.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := triageCfg(10, "o/r", "o/s")
	p := cfg.Projects["o/s"]
	p.Triage = true
	cfg.Projects["o/s"] = p
	s := &sink{raised: map[string]string{}, cleared: map[string]bool{}}
	var out bytes.Buffer
	n.log = nil
	pass := Pass{Notes: n, GitHub: gh, Breaker: st, Events: s, Agents: &agents{status: status}, Out: &out}
	if err := pass.Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	return s, out.String()
}

func stallIssue(repo string, num int) tracker.Issue {
	is := newIssue(num, "ann")
	is.Ref.Repo = repo
	return is
}

// running is the record of a triage bosun dispatched, in pane "p"+id.
func running(n *notes, ids ...string) map[string]string {
	status := map[string]string{}
	n.day.Items = slices.DeleteFunc(n.day.Items, func(it worklog.Item) bool { return slices.Contains(ids, it.ID) })
	for _, id := range ids {
		num := strings.TrimPrefix(id, "r-")
		n.day.Items = append(n.day.Items, worklog.Item{Repo: "o/r", Kind: vocab.KindTriage, ID: id, Ref: "o/r#" + num, State: "IN_PROGRESS", Dispatch: &vocab.Marker{Pane: "p" + id}})
		status["p"+id] = "idle"
	}
	return status
}

func TestBreakerStopsAProjectAfterTwoStalls(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), breaker.File)
	gh := triageGH(t, stallIssue("o/r", 1), stallIssue("o/r", 2))
	n := &notes{}
	breakerPass(t, path, n, gh, nil)
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch r-2 session", "dispatch r-1 session"}) {
		t.Fatalf("dispatched %q", got)
	}

	// Both agents are idle and wrote nothing: a third issue is left, another project's is not.
	status := running(n, "r-1", "r-2")
	gh.Add(stallIssue("o/r", 3))
	gh.Add(stallIssue("o/s", 4))
	s, out := breakerPass(t, path, n, gh, status)
	if moved := strings.Count(out, "moved to WAITING"); moved != 2 {
		t.Fatalf("%d moves\n%s", moved, out)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch s-4 session"}) {
		t.Fatalf("dispatched %q\n%s", got, out)
	}
	key := string(events.Stalls) + " o/r"
	if len(s.raised) != 1 || s.raised[key] == "" || !strings.Contains(out, "o/r: not triaged any more") {
		t.Fatalf("raised %q\n%s", s.raised, out)
	}

	// The event open, nothing changes and nothing is said again.
	ev := events.ID(events.Stalls, "o/r", 1)
	n.day.Items = []worklog.Item{{Repo: "o/r", Kind: vocab.KindEvent, ID: ev, State: "TODO"}}
	s, out = breakerPass(t, path, n, gh, nil)
	if got := dispatched(n); slices.Contains(got, "dispatch r-3 session") || len(s.raised) != 0 || strings.Contains(out, "any more") {
		t.Fatalf("dispatched %q, raised %q\n%s", got, s.raised, out)
	}

	// The developer closes it: one candidate is tried, and only one while it runs.
	n.day.Items = nil
	n.closed = map[string]worklog.Item{ev: {Repo: "o/r", Kind: vocab.KindEvent, ID: ev, State: "DONE"}}
	gh.Add(stallIssue("o/r", 5))
	breakerPass(t, path, n, gh, nil)
	of := func() []string {
		return slices.DeleteFunc(dispatched(n), func(l string) bool { return !strings.HasPrefix(l, "dispatch r-") })
	}
	if got := of(); len(got) != 1 {
		t.Fatalf("probe dispatched %q", got)
	}
}

// A stall whose agent commented on the issue, and any other end, count for nothing.
func TestBreakerCountsOnlySilentStalls(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(n *notes, is *tracker.Issue){
		"commented": func(_ *notes, is *tracker.Issue) { is.Comments = []tracker.Comment{said("ann", disclaimer)} },
		"settled": func(n *notes, _ *tracker.Issue) {
			n.day.Items = n.day.Items[1:]
			n.closed = map[string]worklog.Item{"r-1": triageRecord(1, "DONE", "settled")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), breaker.File)
			one, two := stallIssue("o/r", 1), stallIssue("o/r", 2)
			n := &notes{}
			breakerPass(t, path, n, triageGH(t, one, two), nil)
			status := running(n, "r-1", "r-2")
			end(n, &one)
			s, out := breakerPass(t, path, n, triageGH(t, one, two, stallIssue("o/r", 3)), status)
			if !slices.Contains(dispatched(n), "dispatch r-3 session") || s.raised[string(events.Stalls)+" o/r"] != "" {
				t.Fatalf("dispatched %q, raised %q\n%s", dispatched(n), s.raised, out)
			}
		})
	}
}

// A triage record that already waits is a stall by its phase, whatever its summary says.
func TestBreakerReadsTheStallFromThePhase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), breaker.File)
	gh := triageGH(t, stallIssue("o/r", 1), stallIssue("o/r", 2))
	n := &notes{}
	breakerPass(t, path, n, gh, nil)
	running(n, "r-1", "r-2")
	for i := range n.day.Items {
		n.day.Items[i].State, n.day.Items[i].Phase, n.day.Items[i].Summary = "WAITING", vocab.PhaseStalled, "reworded"
	}
	s, out := breakerPass(t, path, n, gh, nil)
	if s.raised[string(events.Stalls)+" o/r"] == "" {
		t.Fatalf("raised %q\n%s", s.raised, out)
	}
}
