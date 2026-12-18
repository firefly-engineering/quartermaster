package trackertest

import (
	"errors"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func TestFake(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := New(t)
	one := tracker.Ref{Repo: "o/r", N: 1}
	two := tracker.Ref{Repo: "o/r", N: 2}
	f.Add(tracker.Issue{Ref: one, Title: "one", Labels: []string{tracker.Label}})
	f.Add(tracker.Issue{Ref: two, Title: "two"})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/other", N: 1}, Labels: []string{tracker.Label}})

	got, err := f.Issue(ctx, one)
	if err != nil || got.Title != "one" || got.State != tracker.Open {
		t.Fatalf("issue %+v, err %v", got, err)
	}
	if _, err := f.Issue(ctx, tracker.Ref{Repo: "o/r", N: 9}); !errors.Is(err, tracker.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	boom := errors.New("boom")
	f.Fail(two, boom)
	if _, err := f.Issue(ctx, two); !errors.Is(err, boom) {
		t.Errorf("failing: %v", err)
	}
	f.Fail(two, nil)

	ready, err := f.Ready(ctx, "o/r")
	if err != nil || len(ready) != 1 || ready[0].Ref != one {
		t.Fatalf("ready %+v, err %v", ready, err)
	}

	for _, err := range []error{
		f.Comment(ctx, one, "hello"),
		f.SetLabel(ctx, two, tracker.Label, true),
		f.SetLabel(ctx, one, tracker.Label, false),
		f.SetState(ctx, one, tracker.Closed, tracker.Completed),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := f.SetState(ctx, one, tracker.Merged, ""); err == nil {
		t.Error("merged accepted")
	}
	wantLog := []string{"comment o/r#1: hello", "label o/r#2 +ready-for-agent", "label o/r#1 -ready-for-agent", "state o/r#1 closed completed"}
	if !slices.Equal(f.Log(), wantLog) {
		t.Errorf("log %q", f.Log())
	}
	got, _ = f.Issue(ctx, one)
	if got.State != tracker.Closed || got.Reason != tracker.Completed || len(got.Labels) != 0 {
		t.Errorf("after writes %+v", got)
	}
	ready, _ = f.Ready(ctx, "o/r")
	if len(ready) != 1 || ready[0].Ref != two {
		t.Errorf("ready after writes %+v", ready)
	}
	if err := f.Comment(ctx, tracker.Ref{Repo: "o/r", N: 9}, "x"); !errors.Is(err, tracker.ErrNotFound) {
		t.Errorf("comment on a missing issue: %v", err)
	}
	if want := []tracker.Ref{one, {Repo: "o/r", N: 9}, two, one}; !slices.Equal(f.Reads(), want) {
		t.Errorf("reads %v", f.Reads())
	}
}
