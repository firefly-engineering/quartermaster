package record

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// A refusal is read as it was written, whatever its files are called, and a write that changes
// nothing of it leaves the file as it is; a clone shares nothing with it.
func TestRefusalRoundTrip(t *testing.T) {
	t.Parallel()
	r, err := Parse("a", []byte("---\nstate: WAITING\nkind: issue\nphase: refused\ngate: deny\n---\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := &runlog.Refusal{Count: 6, Base: "12", Head: "34", Also: runlog.Also{Oversize: true, Unreviewed: true}, Paths: []runlog.ChangedPath{
		{Path: "true", Added: 6}, {Path: "a: b\x1b[2J\n---\n", Shown: `"a: b"`, Removed: 2}, {Path: "logo.png", Binary: true}}}
	r.Refusal = want.Clone()
	first, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse("a", first)
	if err != nil || !back.Refusal.Equal(want) {
		t.Fatalf("read back %+v, %v from\n%s", back.Refusal, err, first)
	}
	if again, err := back.Bytes(); err != nil || string(again) != string(first) {
		t.Errorf("written again, %v:\n%s\nwant\n%s", err, again, first)
	}
	c := back.Clone()
	c.Refusal.Paths[0].Path = "other"
	if !back.Refusal.Equal(want) {
		t.Error("a clone shares the refusal")
	}
	back.Reach(PhaseAwaiting, "", "")
	if src, err := back.Bytes(); err != nil || strings.Contains(string(src), KeyRefusal+":") {
		t.Errorf("a run no longer refused keeps its refusal, %v:\n%s", err, src)
	}
	if _, err := Parse("a", []byte("---\nstate: WAITING\nrefusal: [x]\n---\n")); err == nil {
		t.Error("a list is read as a refusal")
	}
}
