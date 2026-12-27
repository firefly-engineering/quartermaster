package record

import (
	"bytes"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// `changed` is the last day a write changed the record while it was open.
func TestWritesStampChanged(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	ctx := t.Context()
	want := func(id, changed string) {
		t.Helper()
		if r, err := s.Get(id); err != nil || r.Changed != changed {
			t.Errorf("%s: changed %q, want %q (%v)", id, r.Changed, changed, err)
		}
	}
	update := func(date string, fn func(*Record) error) {
		t.Helper()
		if _, err := s.Update(ctx, date, "test", "a", fn); err != nil {
			t.Fatal(err)
		}
	}
	for id, state := range map[string]note.State{"a": note.Todo, "b": note.InProgress} {
		if _, err := s.Create(ctx, "2026-12-24", "test", &Record{ID: id, Kind: KindIssue, State: state, Title: id}); err != nil {
			t.Fatal(err)
		}
	}
	want("a", "") // only its creation is that day's
	want("b", "2026-12-24")

	update("2026-12-25", func(r *Record) error { r.Title = "x"; return nil })
	want("a", "2026-12-25")
	update("2026-12-26", func(*Record) error { return nil })
	want("a", "2026-12-25")
	update("2026-12-24", func(r *Record) error { r.Title = "y"; return nil })
	want("a", "2026-12-25")               // it never goes back
	for _, rank := range []int{2, 1, 0} { // a rank set, shifted and cleared moves no work
		update("2026-12-26", func(r *Record) error { r.Next = rank; return nil })
		if r, err := s.Get("a"); err != nil || r.Next != rank {
			t.Errorf("rank %d, want %d (%v)", r.Next, rank, err)
		}
		want("a", "2026-12-25")
	}
	update("2026-12-26", func(r *Record) error { r.Next, r.Title = 1, "z"; return nil })
	want("a", "2026-12-26") // a rank with anything else is a change
	update("2026-12-27", func(r *Record) error { return r.Move(note.Done, "", "2026-12-27") })
	want("a", "2026-12-26") // closing is `closed`'s
}

// A write of housekeeping keys alone, as refresh makes on its own, is no day's change.
func TestHousekeepingKeepsChanged(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*Record){
		"old pane dropped":      func(r *Record) { r.DropOldPane("p1") },
		"last old pane dropped": func(r *Record) { r.OldPanes = nil },
		"spare checkout gone":   func(r *Record) { r.SpareWS = "" },
		"run link backfilled":   func(r *Record) { r.Run = "obsidian://run" },
		"all, and a rank":       func(r *Record) { r.OldPanes, r.SpareWS, r.Run, r.Next = nil, "", "obsidian://run", 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newStore(t, false)
			write := func(date string, fn func(*Record)) *Record {
				t.Helper()
				r, err := s.Update(t.Context(), date, "test", "a", func(r *Record) error { fn(r); return nil })
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			if _, err := s.Create(t.Context(), "2026-12-24", "test", &Record{
				ID: "a", Kind: KindTriage, State: note.InProgress, Title: "a",
				OldPanes: []string{"p1", "p2"}, AgentRun: AgentRun{SpareWS: "/ws/spare", SpareEnvironment: "box"},
			}); err != nil {
				t.Fatal(err)
			}
			before, err := s.Get("a")
			if err != nil {
				t.Fatal(err)
			}
			r := write("2026-12-25", edit)
			b0, _ := before.Bytes()
			b1, _ := r.Bytes()
			if bytes.Equal(b0, b1) {
				t.Fatal("the edit wrote nothing")
			}
			if r.Changed != "2026-12-24" {
				t.Errorf("housekeeping: changed %q", r.Changed)
			}
			r = write("2026-12-26", func(r *Record) { r.Run, r.Title = "obsidian://other", "b" })
			if r.Changed != "2026-12-26" {
				t.Errorf("with a title: changed %q", r.Changed)
			}
		})
	}
}

// A claim that is put back leaves no trace, `changed` included.
func TestUnclaimRestoresChanged(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	ctx := t.Context()
	if _, err := s.Create(ctx, "2026-12-24", "test", &Record{ID: "a", Kind: KindIssue, Title: "a"}); err != nil {
		t.Fatal(err)
	}
	var prev []*Record
	if _, err := s.Mutate(ctx, "2026-12-25", "test", func(tx *Tx) (_ string, err error) {
		prev, err = tx.Claim("a", "", "2026-12-25", func(*Record) {})
		return "claim", err
	}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get("a"); r.Changed != "2026-12-25" {
		t.Errorf("claimed: changed %q", r.Changed)
	}
	if err := s.Unclaim(ctx, "2026-12-25", "test", prev); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get("a"); r.Changed != "" || r.State != note.Todo {
		t.Errorf("unclaimed: changed %q, %s", r.Changed, r.State)
	}
}
