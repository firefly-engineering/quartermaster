package record

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// TestBatchKey: `batch` is a known key, written after the ref; setting and clearing it keeps
// every other line of the file.
func TestBatchKey(t *testing.T) {
	t.Parallel()
	const src = "---\nstate: TODO\nkind: issue\nrating: 4.50 # mine\nref: o/r#7\n---\nnotes\n"
	r, err := Parse("r-7", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	r.Batch = "wave-1"
	got, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(src, "ref: o/r#7\n", "ref: o/r#7\nbatch: wave-1\n", 1); string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if r, err = Parse("r-7", got); err != nil || r.Batch != "wave-1" {
		t.Fatalf("read back %+v, %v", r, err)
	}
	r.Batch = ""
	if got, err = r.Bytes(); err != nil || string(got) != src {
		t.Errorf("cleared: %v\n%s", err, got)
	}
	if err := r.SetProperty(KeyBatch, "x"); err == nil {
		t.Error("batch is accepted as an unknown property")
	}
}

// TestClaimBatch claims a batch with one member in each state a member may be in, before its
// first dispatch and again after it: either every record moves, or none does.
func TestClaimBatch(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		batch, member note.State
		pane, ws      string
		refused       bool
		want          note.State
	}{
		"first, backlog":                   {batch: note.Todo, member: note.Todo, want: note.InProgress},
		"first, sent to a session once":    {batch: note.Todo, member: note.Todo, pane: "p1", want: note.InProgress},
		"first, running alone":             {batch: note.Todo, member: note.InProgress, pane: "p1", ws: "/ws/1", refused: true},
		"first, claimed by hand":           {batch: note.Todo, member: note.InProgress, refused: true},
		"first, in review":                 {batch: note.Todo, member: note.InReview, refused: true},
		"first, waiting":                   {batch: note.Todo, member: note.Waiting, refused: true},
		"first, done":                      {batch: note.Todo, member: note.Done, refused: true},
		"first, has a checkout":            {batch: note.Todo, member: note.Todo, ws: "/ws/1", refused: true},
		"again, its own":                   {batch: note.Waiting, member: note.InProgress, want: note.InProgress},
		"again, in review":                 {batch: note.InReview, member: note.InReview, want: note.InProgress},
		"again, merged":                    {batch: note.Waiting, member: note.Done, want: note.Done},
		"again, running alone":             {batch: note.Waiting, member: note.InProgress, pane: "p1", ws: "/ws/1", refused: true},
		"again, with a session of its own": {batch: note.Waiting, member: note.InProgress, pane: "p1", refused: true},
		"batch claimed":                    {batch: note.InProgress, member: note.Todo, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newStore(t, false)
			recs := []*Record{
				{ID: "wave-1", Kind: KindBatch, State: c.batch, Repo: "o/r"},
				{Ref: ref(t, "o/r#1"), State: note.Todo, Batch: "wave-1"},
				{Ref: ref(t, "o/r#2"), State: c.member, Batch: "wave-1", AgentRun: AgentRun{Pane: c.pane, WS: c.ws}, Summary: "was"},
				{Ref: ref(t, "o/r#3"), State: note.Todo, Batch: "wave-2"},
			}
			if _, err := s.Mutate(t.Context(), day, "test", func(tx *Tx) (string, error) {
				for _, r := range recs {
					if err := tx.Create(r.Clone()); err != nil {
						return "", err
					}
				}
				return "seed", nil
			}); err != nil {
				t.Fatal(err)
			}
			before := dump(t, s)
			b, err := s.Get("wave-1")
			if err != nil {
				t.Fatal(err)
			}
			check := s.CheckClaim(b)
			var prev []*Record
			_, err = s.Mutate(t.Context(), day, "test", func(tx *Tx) (_ string, err error) {
				prev, err = tx.Claim("wave-1", "go", day, func(r *Record) { r.Pane, r.WS = "p9", "/ws/9" })
				return "claim", err
			})
			if errors.Is(err, ErrClaimed) != c.refused || errors.Is(check, ErrClaimed) != c.refused || !c.refused && err != nil {
				t.Fatalf("claim: %v, check: %v, want refused %v", err, check, c.refused)
			}
			if c.refused {
				if name := "r-2"; c.batch != note.InProgress && !strings.Contains(err.Error(), name) {
					t.Errorf("%v does not name %s", err, name)
				}
				if got := dump(t, s); got != before {
					t.Errorf("a refused claim wrote:\n%s", got)
				}
				return
			}
			for id, want := range map[string]note.State{"wave-1": note.InProgress, "r-1": note.InProgress, "r-2": c.want, "r-3": note.Todo} {
				r, err := s.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				marked := r.Pane == "p9" && r.WS == "/ws/9"
				if r.State != want || marked != (id == "wave-1") || !marked && (r.Pane != "" || r.WS != "") {
					t.Errorf("%s: %+v, want %s", id, r, want)
				}
			}
			if err := s.Unclaim(t.Context(), day, "test", prev); err != nil {
				t.Fatal(err)
			}
			if got := dump(t, s); got != before {
				t.Errorf("unclaimed:\n%s\nwant:\n%s", got, before)
			}
		})
	}
}

// TestClaimBatchUnreadableRecord: a record that does not read may be a member, so the claim is
// refused, naming it.
func TestClaimBatchUnreadableRecord(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	b, err := s.Create(t.Context(), day, "test", &Record{ID: "wave-1", Kind: KindBatch})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path("r-1"), []byte("---\nstate: NOPE\nbatch: wave-1\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckClaim(b); err == nil || !strings.Contains(err.Error(), "r-1") {
		t.Errorf("err %v, want one naming r-1", err)
	}
}

// TestClaimClearsReportAndUnclaimRestores: claiming a record drops its previous run's report
// hash (and phase), and unclaiming puts both back.
func TestClaimClearsReportAndUnclaimRestores(t *testing.T) {
	t.Parallel()
	for name, seed := range map[string]*Record{
		"in review with report": {
			Ref: ref(t, "o/r#1"), State: note.InReview, Summary: "in review: r#1", AgentRun: AgentRun{Report: "deadbeef"},
		},
		"waiting with report and publish refused": {
			Ref: ref(t, "o/r#2"), State: note.Waiting, Summary: "publish refused: deny: x", AgentRun: AgentRun{Report: "cafebabe", Phase: PhaseRefused},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newStore(t, false)
			rec, err := s.Create(t.Context(), day, "test", seed.Clone())
			if err != nil {
				t.Fatal(err)
			}
			before := dump(t, s)
			var prev []*Record
			if _, err := s.Mutate(t.Context(), day, "test", func(tx *Tx) (_ string, err error) {
				prev, err = tx.Claim(rec.ID, "again", day, func(r *Record) { r.Pane, r.WS = "p9", "/ws/9" })
				return "claim", err
			}); err != nil {
				t.Fatal(err)
			}
			claimed, err := s.Get(rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if claimed.Report != "" || claimed.Phase != "" {
				t.Errorf("claimed: report=%q phase=%q, want both empty", claimed.Report, claimed.Phase)
			}
			if err := s.Unclaim(t.Context(), day, "test", prev); err != nil {
				t.Fatal(err)
			}
			// A key put back goes last: the lines are compared, not their order.
			lines := func(s string) []string { return slices.Sorted(strings.SplitSeq(s, "\n")) }
			if got := dump(t, s); !slices.Equal(lines(got), lines(before)) {
				t.Errorf("unclaimed:\n%s\nwant:\n%s", got, before)
			}
		})
	}
}

// A dispatch into the spare checkout makes it the run's; unclaiming makes it the spare again, so
// refresh still removes it (ADR 0029).
func TestUnclaimRestoresSpareCheckout(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	rec, err := s.Create(t.Context(), day, "test", &Record{Ref: ref(t, "o/r#1"), State: note.Todo, AgentRun: AgentRun{SpareWS: "/ws/1"}})
	if err != nil {
		t.Fatal(err)
	}
	before := dump(t, s)
	var prev []*Record
	if _, err := s.Mutate(t.Context(), day, "test", func(tx *Tx) (_ string, err error) {
		prev, err = tx.Claim(rec.ID, "again", day, func(r *Record) { r.Pane, r.WS, r.SpareWS = "p9", r.SpareWS, "" })
		return "claim", err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Unclaim(t.Context(), day, "test", prev); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, s); got != before {
		t.Errorf("unclaimed:\n%s\nwant:\n%s", got, before)
	}
}

// dump is every record of s as written, what a test compares to see that nothing changed.
func dump(t *testing.T, s *Store) string {
	t.Helper()
	rs, err := s.List(nil)
	if err != nil {
		t.Fatal(err)
	}
	out := strconv.Itoa(len(rs)) + " records\n"
	for _, r := range rs {
		b, err := r.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		out += r.ID + "\n" + string(b)
	}
	return out
}
