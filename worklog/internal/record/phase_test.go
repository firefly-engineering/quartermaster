package record

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

func TestPhaseTable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		phase                 Phase
		reads, waits, running bool
	}{
		{PhaseWorking, false, false, true},
		{PhaseQuestion, true, true, false},
		{PhaseStuck, true, true, false},
		{PhaseStalled, true, true, false},
		{PhaseExited, true, true, false},
		{PhaseRefusedReport, true, true, false},
		{PhaseAwaiting, false, false, false},
		{PhaseReview, false, false, true},
		{PhaseRefused, false, true, false},
		{PhasePublished, false, false, false},
	}
	var names []Phase
	for _, tt := range tests {
		names = append(names, tt.phase)
		got := tt.phase.Traits()
		if want := (PhaseTraits{Phase: tt.phase, ReadsReport: tt.reads, WaitsOnDeveloper: tt.waits, AgentRuns: tt.running}); got != want {
			t.Errorf("%s: %+v, want %+v", tt.phase, got, want)
		}
	}
	if !slices.Equal(names, vocab.Phases()) {
		t.Errorf("vocab.Phases() = %v, want %v", vocab.Phases(), names)
	}
	if got := Phase("").Traits(); got != (PhaseTraits{}) || Phase("").Valid() {
		t.Errorf("no run: %+v", got)
	}
}

// A record written before the phase was a key reads the phase its `publish` key means, and one that
// only its summary says from its next write, which stores either in place of `publish`.
func TestOldShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, front   string
		want          Phase
		gate, stopped string
	}{
		{"awaiting", "state: IN_PROGRESS\npublish: awaiting\n", PhaseAwaiting, "", ""},
		{"review", "state: IN_PROGRESS\npublish: review\n", PhaseReview, "", ""},
		{"refused", "state: WAITING\npublish: refused\nsummary: \"publish refused: deny: x\"\n", PhaseRefused, "deny", ""},
		{"refused, restated", "state: WAITING\npublish: refused\nsummary: mine\n", PhaseRefused, "", ""},
		{"refused, reviewer stopped", "state: WAITING\npublish: refused\nsummary: \"publish refused: review: the reviewer stopped with no recommendations for these commits: gone\"\n",
			PhaseRefused, "review", "gone"},
		{"refused summary", "state: WAITING\nsummary: \"publish refused: sign: x\"\n", PhaseRefused, "sign", ""},
		{"question", "state: WAITING\nsummary: \"question: which?\"\n", PhaseQuestion, "", ""},
		{"stuck", "state: WAITING\nsummary: \"stuck: no repo\"\n", PhaseStuck, "", ""},
		{"stalled", "state: WAITING\nsummary: \"stalled: worker idle in pane w1/p1\"\n", PhaseStalled, "", ""},
		{"refused report", "state: WAITING\nsummary: \"stalled: report skipped: no; worker idle in pane w1/p1\"\n", PhaseRefusedReport, "", ""},
		{"exited", "state: WAITING\nsummary: \"worker exited: pane w1/p1 is gone\"\n", PhaseExited, "", ""},
		{"by hand", "state: WAITING\nsummary: on a call\n", "", "", ""},
		{"escalated", "state: WAITING\nsummary: escalated from x\n", "", "", ""},
		{"not waiting", "state: IN_PROGRESS\nsummary: \"question: which?\"\n", "", "", ""},
		{"stored wins", "state: WAITING\nphase: stuck\nsummary: \"question: reworded\"\n", PhaseStuck, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := Parse("a", []byte("---\n"+tt.front+"---\n"))
			if err != nil {
				t.Fatal(err)
			}
			if keyed := strings.Contains(tt.front, "publish: ") || strings.Contains(tt.front, "phase: "); !keyed && r.Phase != "" {
				t.Fatalf("read phase %q from the summary", r.Phase)
			}
			r.Title = "written"
			r.settle(nil)
			if r.Phase != tt.want || r.Gate != tt.gate || r.ReviewerStopped != tt.stopped {
				t.Fatalf("phase %q, gate %q, stopped %q", r.Phase, r.Gate, r.ReviewerStopped)
			}
			b, err := r.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			out := string(b)
			if strings.Contains(out, "publish:") && !strings.Contains(out, "summary: \"publish") {
				t.Errorf("publish is still written:\n%s", out)
			}
			if tt.want != "" && !strings.Contains(out, "\nphase: "+string(tt.want)+"\n") {
				t.Errorf("phase is not written:\n%s", out)
			}
			if again, err := Parse("a", b); err != nil || again.Phase != tt.want || again.Gate != tt.gate || again.ReviewerStopped != tt.stopped {
				t.Errorf("read back %+v, %v", again, err)
			}
		})
	}
}

func TestPhaseAcrossMoves(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		from  note.State
		phase Phase
		to    note.State
		want  Phase
	}{
		{"restated", note.Waiting, PhaseQuestion, note.Waiting, PhaseQuestion},
		{"answered", note.Waiting, PhaseQuestion, note.InProgress, ""},
		{"refused, then worked on", note.Waiting, PhaseRefused, note.InProgress, ""},
		{"worker moved itself", note.InProgress, PhaseWorking, note.Waiting, ""},
		{"awaiting stays", note.InProgress, PhaseAwaiting, note.Waiting, PhaseAwaiting},
		{"published and merged", note.InReview, PhasePublished, note.Done, PhasePublished},
		{"published, comments", note.InReview, PhasePublished, note.InProgress, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Record{State: tt.from, AgentRun: AgentRun{Phase: tt.phase}}
			if err := r.Move(tt.to, "because", "2026-12-25"); err != nil {
				t.Fatal(err)
			}
			if r.Phase != tt.want {
				t.Errorf("phase %q, want %q", r.Phase, tt.want)
			}
		})
	}
	r := &Record{State: note.Waiting, AgentRun: AgentRun{Phase: PhaseRefused}}
	if err := r.Claim("again", "2026-12-25"); err != nil || r.Phase != "" {
		t.Errorf("claimed: %q, %v", r.Phase, err)
	}
	if r.StartRun(); r.Phase != PhaseWorking {
		t.Errorf("started: %q", r.Phase)
	}
}
