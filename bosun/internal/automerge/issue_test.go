package automerge

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

func TestTaskRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, branch string
		private      bool
		want         tracker.Ref
		wantErr      string
	}{
		{"task", "bw-a1b2", true, tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}, ""},
		{"child task", "bw-a1b2.3", true, tracker.Ref{Repo: "o/r", Task: "bw-a1b2.3"}, ""},
		{"no private tracker", "bw-a1b2", false, tracker.Ref{}, "no private tracker"},
		{"not a task id", "bw", true, tracker.Ref{}, "no private task id"},
		{"github branch", "issue-1.x", true, tracker.Ref{}, "no private task id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := TaskRef("o/r", tt.branch, tt.private)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("TaskRef = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

var bw1 = tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}

func privateProjects(linear bool, private_ bool) map[string]config.Project {
	p := projects()["o/r"]
	if linear {
		p.Linear = &config.LinearSource{Team: "acme/ENG"}
	}
	if private_ {
		p.Private = &private.Config{Remote: "private"}
	}
	return map[string]config.Project{"o/r": p}
}

func TestPassReadsPrivateTaskLabels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		labels    []string
		fail      error
		unknown   bool
		noBW      bool
		noPrivate bool
		stale     bool
		want      string // "" merges
	}{
		{name: "no labels merges"},
		{name: "other label merges", labels: []string{"ready-for-agent"}},
		{name: "no-automerge holds", labels: []string{"no-automerge"}, want: "#1 no-automerge: its issue has the label"},
		{name: "ready-for-human holds", labels: []string{tracker.LabelHuman}, want: "#1 ready-for-human: its issue is ready-for-human"},
		{name: "bw fails holds", fail: errors.New("bw: boom"), want: "its issue could not be checked: reading beadwork:o/r/bw-a1b2: bw: boom"},
		{name: "unknown task holds", unknown: true, want: "its issue could not be checked: reading beadwork:o/r/bw-a1b2"},
		{name: "no bw access holds", noBW: true, want: "its issue could not be checked: no private tracker access for beadwork:o/r/bw-a1b2"},
		{name: "failed sync holds", stale: true, want: "its issue could not be checked: reading beadwork:o/r/bw-a1b2: its labels may be stale: bw sync failed"},
		{name: "no private tracker holds", noPrivate: true, want: "its issue could not be checked: branch bw-a1b2 names no GitHub issue, and the project has no Linear team; the project has no private tracker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: linearResp("bw-a1b2"), polls: []string{"merged"}}
			n := note("bw-a1b2")
			fake := trackertest.New(t)
			if !tt.unknown {
				fake.Add(tracker.Issue{Ref: bw1, Labels: tt.labels})
			}
			if tt.fail != nil {
				fake.Fail(bw1, tt.fail)
			}
			var out bytes.Buffer
			ps := newPass(f, n, &out)
			if !tt.noBW {
				ps.Beadwork = fake
			}
			if tt.stale {
				ps.Beadwork = staleTracker{fake}
			}
			if err := ps.Run(t.Context(), privateProjects(false, !tt.noPrivate)); err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if !f.merged() || len(n.parts) != 1 {
					t.Fatalf("not merged: out %q", out.String())
				}
				if reads := fake.Reads(); len(reads) != 1 || reads[0] != bw1 {
					t.Errorf("reads = %v, want %v once", reads, bw1)
				}
				return
			}
			if f.merged() || len(n.parts) != 0 {
				t.Fatalf("a held stack was merged: out %q", out.String())
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("out = %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// TestPassTriesLinearBeforeBeadwork: a branch the Linear team maps to is Linear's even when it
// is also a valid task id, and a missing Linear issue does not fall through to beadwork; a
// branch that is not the team's is a task.
func TestPassTriesLinearBeforeBeadwork(t *testing.T) {
	t.Parallel()
	engTask := tracker.Ref{Repo: "o/r", Task: "eng-412"}
	tests := []struct {
		name, branch string
		lin, bw      []tracker.Ref // issues each fake has
		wantLinear   int
		wantBW       int
		merged       bool
	}{
		{"both shapes: Linear", "eng-412", []tracker.Ref{eng412}, []tracker.Ref{engTask}, 1, 0, true},
		{"both shapes, Linear missing: held, no fallthrough", "eng-412", nil, []tracker.Ref{engTask}, 1, 0, false},
		{"task branch", "bw-a1b2", nil, []tracker.Ref{bw1}, 0, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: linearResp(tt.branch), polls: []string{"merged"}}
			lin, bw := trackertest.New(t), trackertest.New(t)
			for _, r := range tt.lin {
				lin.Add(tracker.Issue{Ref: r})
			}
			for _, r := range tt.bw {
				bw.Add(tracker.Issue{Ref: r})
			}
			ps := newPass(f, note(tt.branch), &bytes.Buffer{})
			ps.Linear, ps.Beadwork = lin, bw
			if err := ps.Run(t.Context(), privateProjects(true, true)); err != nil {
				t.Fatal(err)
			}
			if f.merged() != tt.merged || len(lin.Reads()) != tt.wantLinear || len(bw.Reads()) != tt.wantBW {
				t.Fatalf("merged %v, linear reads %v, bw reads %v", f.merged(), lin.Reads(), bw.Reads())
			}
		})
	}
}

// staleTracker reads as its tracker does, but reports a failed sync, as tracker.SyncedBeadwork does.
type staleTracker struct{ tracker.Tracker }

func (staleTracker) Warnings() []string { return []string{"bw sync failed"} }

func TestNoteTaskRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, branch, ref string
		want              tracker.Ref
		ok                bool
	}{
		{"child task", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1", tracker.Ref{Repo: "o/r", Task: "bw-a1b2.1"}, true},
		{"task", "bw-a1b2", "beadwork:o/r/bw-a1b2", bw1, true},
		{"no ref", "bw-a1b2", "", tracker.Ref{}, false},
		{"github ref", "bw-a1b2", "o/r#4", tracker.Ref{}, false},
		{"linear ref", "eng-4", "acme/ENG-4", tracker.Ref{}, false},
		{"another repo's task", "bw-a1b2", "beadwork:o/other/bw-a1b2", tracker.Ref{}, false},
		{"task the branch does not name", "bw-ffff", "beadwork:o/r/bw-a1b2", tracker.Ref{}, false},
		{"malformed", "bw-a1b2", "beadwork:o/r", tracker.Ref{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := NoteTaskRef("o/r", tt.branch, tt.ref); ok != tt.ok || got != tt.want {
				t.Fatalf("NoteTaskRef = %+v, %v; want %+v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// TestPassMapsChildTaskBranchFromNote: a child task's branch `bw-a1b2-1` is the task
// `bw-a1b2.1` of the item whose dispatch checkout names it, and both label gates read that task.
func TestPassMapsChildTaskBranchFromNote(t *testing.T) {
	t.Parallel()
	child := tracker.Ref{Repo: "o/r", Task: "bw-a1b2.1"}
	tests := []struct {
		name, branch string
		noteRef      string
		have         []tracker.Issue
		want         string // "" merges
		reads        []tracker.Ref
	}{
		{"no labels merges", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1", []tracker.Issue{{Ref: child}}, "", []tracker.Ref{child}},
		{"no-automerge holds", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1", []tracker.Issue{{Ref: child, Labels: []string{"no-automerge"}}},
			"#1 no-automerge: its issue has the label", []tracker.Ref{child}},
		{"ready-for-human holds", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1", []tracker.Issue{{Ref: child, Labels: []string{tracker.LabelHuman}}},
			"#1 ready-for-human: its issue is ready-for-human", []tracker.Ref{child}},
		{"the note wins over the shape", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1",
			[]tracker.Issue{{Ref: child}, {Ref: tracker.Ref{Repo: "o/r", Task: "bw-a1b2-1"}, Labels: []string{"no-automerge"}}}, "", []tracker.Ref{child}},
		{"unknown task holds", "bw-a1b2-1", "beadwork:o/r/bw-a1b2.1", nil,
			"its issue could not be checked: reading beadwork:o/r/bw-a1b2.1", []tracker.Ref{child}},
		{"a branch no dispatch names keeps the shape", "bw-a1b2", "", []tracker.Issue{{Ref: bw1}}, "", []tracker.Ref{bw1}},
		{"a foreign repo's ref is not trusted", "bw-a1b2", "beadwork:o/other/bw-a1b2", []tracker.Issue{{Ref: bw1}}, "", []tracker.Ref{bw1}},
		{"unknown by shape still holds", "bw-a1b2-1", "", nil,
			"its issue could not be checked: reading beadwork:o/r/bw-a1b2-1", []tracker.Ref{{Repo: "o/r", Task: "bw-a1b2-1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeGH{resp: linearResp(tt.branch), polls: []string{"merged"}}
			n := note(tt.branch)
			if tt.noteRef != "" {
				n.project.Refs = map[string]string{tt.branch: tt.noteRef}
			}
			bw := trackertest.New(t)
			for _, is := range tt.have {
				bw.Add(is)
			}
			var out bytes.Buffer
			ps := newPass(f, n, &out)
			ps.Beadwork = bw
			if err := ps.Run(t.Context(), privateProjects(false, true)); err != nil {
				t.Fatal(err)
			}
			if got := bw.Reads(); !slices.Equal(got, tt.reads) {
				t.Errorf("reads = %v, want %v", got, tt.reads)
			}
			if tt.want == "" {
				if !f.merged() {
					t.Fatalf("not merged: out %q", out.String())
				}
				return
			}
			if f.merged() || !strings.Contains(out.String(), tt.want) {
				t.Fatalf("merged %v, out %q, want held with %q", f.merged(), out.String(), tt.want)
			}
		})
	}
}
