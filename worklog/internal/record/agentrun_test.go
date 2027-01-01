package record

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// fullRun is a run with every field set, in phase p.
func fullRun(p Phase) AgentRun {
	return AgentRun{
		Pane: "p", PaneMachine: "shirka", WS: "/ws/1", Environment: "box", Machine: "ash", Model: "m", Harness: "h", HarnessVersion: "2.1.358", Session: "s", Account: "a", Report: "beef",
		Phase: p, Stage: StageReview, ReviewOwed: true, Rework: &runlog.Rework{Outcome: runlog.ReworkKept, Report: "abc"}, SpareWS: "/ws/2", SpareEnvironment: "old",
		ReviewRound: 2, Recommendations: []runlog.ReviewItem{item(2, 2)}, AdviceNotKept: 3, Earlier: []runlog.ReviewItem{item(1, 1)}, ConflictRound: 1,
		Decisions: []runlog.Decision{{Name: runlog.NothingNew}}, DevReview: &runlog.DevReview{Head: "1"}, Gate: runlog.GateReview, ReviewerStopped: "gone",
		Refusal:    &runlog.Refusal{Count: 1, Paths: []runlog.ChangedPath{{Path: "a", Added: 1}}},
		HeldReason: "no agent", HeldSince: "2026-12-24 10:00:00", HoldOverdue: true,
		Branches: []string{"issue-1"}, Forced: []string{"size"}, Followups: []Followup{{Key: "k"}}, Blocked: true, Unattended: true,
	}
}

// survivors names the fields of got that are was's, and, marked `~`, those that hold something else.
func survivors(was, got AgentRun) string {
	var out []string
	w, g := reflect.ValueOf(was), reflect.ValueOf(got)
	for i := range w.NumField() {
		name := w.Type().Field(i).Name
		switch {
		case g.Field(i).IsZero():
		case reflect.DeepEqual(w.Field(i).Interface(), g.Field(i).Interface()):
			out = append(out, name)
		default:
			out = append(out, name+"~")
		}
	}
	return strings.Join(out, " ")
}

// What of a run outlives each event, as written: a field added to AgentRun is in fullRun, or this
// fails, and so in every row here.
func TestWhatOutlivesARun(t *testing.T) {
	t.Parallel()
	for i, v := 0, reflect.ValueOf(fullRun(PhaseRefused)); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("fullRun does not set %s", v.Type().Field(i).Name)
		}
	}
	const (
		marker  = "Pane PaneMachine WS Environment Machine Model Harness HarnessVersion Session Account"
		pushed  = "Branches Forced Followups"
		agent   = " Blocked Unattended"
		loop    = "ReviewOwed Rework SpareWS SpareEnvironment ReviewRound Recommendations AdviceNotKept Earlier ConflictRound Decisions DevReview "
		refusal = "Gate ReviewerStopped Refusal "
	)
	move := func(to note.State, summary string) func(*Record) error {
		return func(r *Record) error { return r.Move(to, summary, day) }
	}
	claim := func(r *Record) error { return r.Claim("go", day) }
	tests := []struct {
		name  string
		from  note.State
		phase Phase
		do    func(*Record) error
		want  string
	}{
		{"claim", note.Waiting, PhaseRefused, claim, marker + " Rework SpareWS SpareEnvironment Earlier~ DevReview " + pushed},
		{"claim of a published run", note.InReview, PhasePublished, claim, marker + " Rework SpareWS SpareEnvironment Earlier~ " + pushed},
		{"claim from the backlog, a branch pushed", note.Todo, "", claim, marker + " Rework SpareWS SpareEnvironment Earlier~ DevReview " + pushed},
		{"claim from the backlog, nothing pushed", note.Todo, "", func(r *Record) error { r.Branches = nil; return claim(r) },
			marker + " SpareWS SpareEnvironment Forced Followups"},

		{"to TODO", note.Waiting, PhaseRefused, move(note.Todo, "x"), ""},
		{"to IN_PROGRESS", note.Waiting, PhaseRefused, move(note.InProgress, "x"), marker + " Report Stage " + loop + pushed + agent},
		{"to IN_PROGRESS, a refused report", note.Waiting, PhaseRefusedReport, move(note.InProgress, "x"), marker + " Report Stage " + loop + pushed + agent},
		{"to IN_PROGRESS, published", note.InReview, PhasePublished, move(note.InProgress, "x"), marker + " Report Stage " + strings.Replace(loop, "DevReview ", "", 1) + pushed + agent},
		{"to WAITING, by hand", note.InProgress, PhaseWorking, move(note.Waiting, "x"), marker + " Report Stage " + loop + pushed + agent},
		{"to WAITING, asking", note.InProgress, PhaseWorking, move(note.Waiting, "question: x"), marker + " Report Phase~ Stage " + loop + pushed + agent},
		{"to WAITING, on the publisher", note.InProgress, PhaseAwaiting, move(note.Waiting, "x"), marker + " Report Phase Stage " + loop + "Gate " + pushed + agent},
		{"to WAITING, asking, on the publisher", note.InProgress, PhaseAwaiting, move(note.Waiting, "stuck: x"), marker + " Report Phase~ Stage " + loop + pushed + agent},
		{"restated, a refused report", note.Waiting, PhaseRefusedReport, move(note.Waiting, "x"), marker + " Report Phase Stage " + loop + "Gate " + pushed + agent},
		{"restated", note.Waiting, PhaseRefused, move(note.Waiting, "x"), marker + " Report Phase Stage " + loop + refusal + pushed + agent},
		{"to IN_REVIEW", note.InProgress, PhaseWorking, move(note.InReview, "x"), marker + " Report Stage " + loop + pushed + agent},
		{"to DONE", note.InProgress, PhaseWorking, move(note.Done, "x"), marker + " Report SpareWS SpareEnvironment Branches Followups"},
		{"to DONE, published", note.InReview, PhasePublished, move(note.Done, "x"), marker + " Report Phase Stage " + loop + "Branches Followups"},
		{"to DROPPED", note.Waiting, PhaseRefused, move(note.Dropped, "x"), marker + " Report SpareWS SpareEnvironment Branches Followups"},
		{"to DROPPED, published", note.InReview, PhasePublished, move(note.Dropped, "x"), marker + " Report Phase Stage " + loop + "Branches Followups"},

		{"reopen by the developer", note.Done, PhasePublished, func(r *Record) error { return r.Reopen(ByDeveloper, false) }, "Machine SpareWS SpareEnvironment Followups"},
		{"reopen by the developer, its pr open", note.Done, PhasePublished, func(r *Record) error { return r.Reopen(ByDeveloper, true) },
			"Machine Rework SpareWS SpareEnvironment Earlier~ Branches Followups"},
		{"reopen by bosun", note.Done, PhasePublished, func(r *Record) error { return r.Reopen(ByBosun, false) }, "Machine SpareWS SpareEnvironment Followups"},
		{"reopen by bosun, its pr open", note.Done, PhasePublished, func(r *Record) error { return r.Reopen(ByBosun, true) },
			"Machine Rework SpareWS SpareEnvironment Earlier~ Branches Followups"},

		{"unclaim", note.Waiting, PhaseRefused, func(r *Record) error {
			was := r.Clone()
			if err := claim(r); err != nil {
				return err
			}
			r.AgentRun = AgentRun{Pane: "p9", WS: "/ws/9", Branches: r.Branches, Forced: r.Forced, Followups: r.Followups}
			r.StartRun()
			r.restore(was)
			return nil
		}, marker + " Report Phase Stage " + loop + refusal + pushed + agent},
		{"unclaim, a follow-up filed since", note.Waiting, PhaseRefused, func(r *Record) error {
			was := r.Clone()
			if err := claim(r); err != nil {
				return err
			}
			r.Followups = []Followup{{Key: "k", URL: "u"}}
			r.restore(was)
			return nil
		}, marker + " Report Phase Stage " + loop + refusal + "Branches Forced Followups~" + agent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Record{ID: "a", Kind: KindIssue, State: tt.from, Summary: "s", AgentRun: fullRun(tt.phase)}
			err := tt.do(r)
			if tt.name == "to TODO" { // no record moves back there but by a reopen
				if err == nil {
					t.Error("it moved")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r.settle(nil)
			if got := survivors(fullRun(tt.phase), r.AgentRun); got != tt.want {
				t.Errorf("kept %s\nwant %s", got, tt.want)
			}
		})
	}
}

// A wait written by hand has its phase at the move, before anything is written, and keeps it
// however it is reworded.
func TestAskingMoveStoresPhase(t *testing.T) {
	t.Parallel()
	for summary, want := range map[string]Phase{"question: which?": PhaseQuestion, "stuck: no": PhaseStuck, "on a call": ""} {
		r := &Record{State: note.InProgress, AgentRun: AgentRun{Phase: PhaseWorking}}
		for _, s := range []string{summary, "reworded"} {
			if err := r.Move(note.Waiting, s, day); err != nil || r.Phase != want {
				t.Errorf("%q, then %q: phase %q, %v", summary, s, r.Phase, err)
			}
		}
	}
}

// A record waiting since before the phase was a key reads with none, and its next write stores it,
// a rewording too, as no change of the work.
func TestOldWaitGetsPhaseOnWrite(t *testing.T) {
	t.Parallel()
	const front = "---\nstate: WAITING\nkind: issue\nsummary: \"question: which?\"\nwaiting_since: 2026-12-24 10:00:00\nchanged: 2026-12-24\n---\n"
	for name, c := range map[string]struct {
		edit    func(*Record) error
		changed string
	}{
		"ranked":   {func(r *Record) error { r.Next = 1; return nil }, "2026-12-24"},
		"reworded": {func(r *Record) error { return r.Move(note.Waiting, "the database one", "2026-12-26") }, "2026-12-26"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newStore(t, false)
			if _, err := s.Create(t.Context(), day, "test", &Record{ID: "a", Kind: KindIssue}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.Path("a"), []byte(front), 0o644); err != nil {
				t.Fatal(err)
			}
			if r, err := s.Get("a"); err != nil || r.Phase != "" {
				t.Fatalf("read phase %q, %v", r.Phase, err)
			}
			if _, err := s.Update(t.Context(), "2026-12-26", "test", "a", c.edit); err != nil {
				t.Fatal(err)
			}
			if r, err := s.Get("a"); err != nil || r.Phase != PhaseQuestion || r.Changed != c.changed {
				t.Errorf("phase %q, changed %q, %v", r.Phase, r.Changed, err)
			}
		})
	}
}

// Each checkout's environment is known for as long as that checkout is left, through a rework and back
// and a claim made in another environment; it goes with it, and is none of a session's.
func TestEnvironmentOutlivesItsCheckoutNoLonger(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "a", State: note.Waiting, AgentRun: AgentRun{WS: "/ws/1", Environment: "box"}}
	kept := func(when, first, rework string) {
		t.Helper()
		r.settle(nil)
		src, err := r.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		got, err := Parse("a", src)
		if err != nil {
			t.Fatal(err)
		}
		of := func(ws string) string {
			if ws != got.WS && ws != got.SpareWS {
				return ""
			}
			return got.EnvironmentOf(ws)
		}
		if of("/ws/1") != first || of("/ws/1-rework") != rework {
			t.Errorf("%s: the first in %q, the rework in %q, want %q and %q", when, of("/ws/1"), of("/ws/1-rework"), first, rework)
		}
	}
	r.StartRework("/ws/1-rework", "")
	kept("in a rework", "box", "box")
	r.BackToFirst(&runlog.Rework{Outcome: runlog.ReworkKept})
	kept("back to the first", "box", "box")
	if err := r.Claim("again", day); err != nil {
		t.Fatal(err)
	}
	r.WorkIn("/ws/1")
	r.Environment = "far"
	kept("claimed again elsewhere", "far", "box")
	r.WS = ""
	kept("with the spare alone left", "", "box")
	r.WorkIn("/ws/1-rework")
	r.Environment = "far"
	kept("the spare worked in", "", "far")
	r.WS = ""
	if kept("with none left", "", ""); r.Environment != "" || r.SpareEnvironment != "" || r.Machine != "" {
		t.Errorf("environments %q and %q, machine %q of no checkout", r.Environment, r.SpareEnvironment, r.Machine)
	}
}
