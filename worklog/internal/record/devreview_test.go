package record

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The developer's review is read as it was written, and outlives a claim until the run is published.
func TestDevReviewIsKept(t *testing.T) {
	t.Parallel()
	want := &runlog.DevReview{Base: "12", Head: "34", Comments: []runlog.DevComment{
		{At: "a.go:3", Text: "Why?\n---\n: \"x\"", Answer: "true"}, {Text: "Split it."}}}
	for phase, kept := range map[Phase]bool{PhaseRefused: true, PhaseWorking: true, PhasePublished: false} {
		r := &Record{ID: "a", State: note.Waiting, Kind: KindIssue, Summary: "s"}
		r.Phase, r.DevReview = phase, want.Clone()
		src, err := r.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		back, err := Parse("a", src)
		if err != nil || !back.DevReview.Equal(want) {
			t.Fatalf("read back %+v, %v from\n%s", back.DevReview, err, src)
		}
		if again, err := back.Bytes(); err != nil || string(again) != string(src) {
			t.Errorf("written again, %v:\n%s\nwant\n%s", err, again, src)
		}
		if err := back.Claim("again", "2026-12-31"); err != nil {
			t.Fatal(err)
		}
		if got := back.DevReview.Equal(want); got != kept {
			t.Errorf("%s: kept is %v: %+v", phase, got, back.DevReview)
		}
	}
	if _, err := Parse("a", []byte("---\nstate: WAITING\ndev_review: [x]\n---\n")); err == nil {
		t.Error("a list is read as a review")
	}
}
