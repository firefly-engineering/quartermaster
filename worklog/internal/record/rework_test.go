package record

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// The rework and the spare checkout are keys of the record. A claim keeps a rework that has an
// outcome, drops one still at work, and keeps the spare, which is still on disk.
func TestReworkKeys(t *testing.T) {
	t.Parallel()
	r, err := Parse("a", []byte("---\nstate: WAITING\nsummary: \"question: q\"\nspare_ws: /w/o/r/issue-1\nrework:\n  report: abc\n---\n"))
	if err != nil || r.SpareWS != "/w/o/r/issue-1" || r.Rework == nil || r.Rework.Report != "abc" {
		t.Fatalf("%+v, %v", r, err)
	}
	r.Rework = &publish.Rework{Outcome: publish.ReworkKept, Reason: "a: \"b\"", Report: "abc"}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse("a", b)
	if err != nil || *back.Rework != *r.Rework {
		t.Fatalf("%s: %+v, %v", b, back.Rework, err)
	}
	if !back.KeepsRework() {
		t.Error("a claim would drop a settled rework")
	}
	if err := back.Claim("go", "2026-12-26"); err != nil || back.Rework == nil || *back.Rework != *r.Rework || back.State != note.InProgress {
		t.Fatalf("%+v, %v", back, err)
	}
	back.State, back.Rework = note.Waiting, &publish.Rework{Report: "abc"}
	if err := back.Claim("go", "2026-12-26"); err != nil || back.Rework != nil || back.SpareWS == "" || back.State != note.InProgress {
		t.Fatalf("%+v, %v", back, err)
	}
	if b, err = back.Bytes(); err != nil || strings.Contains(string(b), "rework:") {
		t.Errorf("%s, %v", b, err)
	}
}
