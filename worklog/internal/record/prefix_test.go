package record

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Records written before `left_triage` and `acked` were keys read as they did from their
// summaries, gain the key on their next write, and keep the fact when their summary is reworded.
func TestOldFlagShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, front     string
		leftTriage, ack bool
		wantLine        string
		dropKeys        []string
	}{
		{"old left triage", "state: DONE\nkind: triage\nsummary: 'left triage: labelled wontfix'\n", true, false, KeyLeftTriage + ": true", []string{KeyAcked}},
		{"null left_triage treated as absent", "state: DONE\nkind: triage\nleft_triage:\nsummary: 'left triage: labelled wontfix'\n", true, false, KeyLeftTriage + ": true", []string{KeyAcked}},
		{"triage done by hand", "state: DONE\nkind: triage\nsummary: handled by hand\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"triage open with prefix", "state: TODO\nkind: triage\nsummary: 'left triage: stale'\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"issue done with prefix", "state: DONE\nkind: issue\nsummary: 'left triage: closed'\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"explicit left_triage true reworded", "state: DONE\nkind: triage\nleft_triage: true\nsummary: reworded by hand\n", true, false, KeyLeftTriage + ": true", []string{KeyAcked}},
		{"explicit left_triage false wins over old prefix", "state: DONE\nkind: triage\nleft_triage: false\nsummary: 'left triage: labelled wontfix'\n", false, false, KeyLeftTriage + ": false", []string{KeyAcked}},
		{"explicit left_triage false dropped without prefix", "state: DONE\nkind: triage\nleft_triage: false\nsummary: handled by hand\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"old acked", "state: WAITING\nkind: send\nsummary: 'acked: https://github.com/o/r/pull/1'\npane: w1/p1\n", false, true, KeyAcked + ": true", []string{KeyLeftTriage}},
		{"null acked treated as absent", "state: WAITING\nkind: send\nacked:\nsummary: 'acked: https://github.com/o/r/pull/1'\npane: w1/p1\n", false, true, KeyAcked + ": true", []string{KeyLeftTriage}},
		{"send unacked", "state: WAITING\nkind: send\nsummary: waiting on infra\npane: w1/p1\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"issue with acked prefix", "state: WAITING\nkind: issue\nsummary: 'acked: something'\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
		{"explicit acked true reworded", "state: WAITING\nkind: send\nacked: true\nsummary: infra team picked it up\npane: w1/p1\n", false, true, KeyAcked + ": true", []string{KeyLeftTriage}},
		{"explicit acked false wins over old prefix", "state: WAITING\nkind: send\nacked: false\nsummary: 'acked: https://github.com/o/r/pull/1'\npane: w1/p1\n", false, false, KeyAcked + ": false", []string{KeyLeftTriage}},
		{"explicit acked false dropped without prefix", "state: WAITING\nkind: send\nacked: false\nsummary: waiting on infra\npane: w1/p1\n", false, false, "", []string{KeyLeftTriage, KeyAcked}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := Parse("a", []byte("---\n"+tt.front+"---\n"))
			if err != nil {
				t.Fatal(err)
			}
			if r.LeftTriage != tt.leftTriage || r.Acked != tt.ack {
				t.Fatalf("read left_triage=%v acked=%v, want %v %v", r.LeftTriage, r.Acked, tt.leftTriage, tt.ack)
			}
			r.Title = "written"
			b, err := r.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			out := string(b)
			if tt.wantLine != "" && !strings.Contains(out, "\n"+tt.wantLine+"\n") {
				t.Errorf("%q not written:\n%s", tt.wantLine, out)
			}
			for _, k := range tt.dropKeys {
				if strings.Contains(out, "\n"+k+":") {
					t.Errorf("unexpected %s:\n%s", k, out)
				}
			}
			again, err := Parse("a", b)
			if err != nil || again.LeftTriage != tt.leftTriage || again.Acked != tt.ack {
				t.Errorf("read back %+v, %v", again, err)
			}
		})
	}
}

// Rewording a DONE triage record or an acked send record keeps its stored flag, and settle drops
// a flag on a record whose kind or state no longer carries it.
func TestFlagsAcrossMovesAndSettle(t *testing.T) {
	t.Parallel()
	tr, err := Parse("t", []byte("---\nstate: DONE\nkind: triage\nsummary: 'left triage: closed'\n---\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Move(note.Done, "reworded by hand", "2026-12-25"); err != nil {
		t.Fatal(err)
	}
	tr.settle(nil)
	if !tr.LeftTriage {
		t.Fatal("rewording cleared LeftTriage")
	}
	b, err := tr.Bytes()
	if err != nil || !strings.Contains(string(b), "\nleft_triage: true\n") {
		t.Fatalf("migrated bytes: %v\n%s", err, b)
	}
	tr.State = note.Todo
	tr.settle(nil)
	if tr.LeftTriage {
		t.Error("settle kept LeftTriage on non-DONE triage")
	}

	sd, err := Parse("s", []byte("---\nstate: WAITING\nkind: send\nsummary: 'acked: infra#1'\npane: w1/p1\n---\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sd.Move(note.Waiting, "infra team on it", "2026-12-25"); err != nil {
		t.Fatal(err)
	}
	sd.settle(nil)
	if !sd.Acked {
		t.Fatal("rewording cleared Acked")
	}
	b, err = sd.Bytes()
	if err != nil || !strings.Contains(string(b), "\nacked: true\n") {
		t.Fatalf("migrated bytes: %v\n%s", err, b)
	}
	if err := sd.SetProperty(KeyLeftTriage, "true"); err == nil {
		t.Error("SetProperty accepted left_triage")
	}
	if err := sd.SetProperty(KeyAcked, "true"); err == nil {
		t.Error("SetProperty accepted acked")
	}
	sd.Kind = KindIssue
	sd.settle(nil)
	if sd.Acked {
		t.Error("settle kept Acked on non-send record")
	}
}
