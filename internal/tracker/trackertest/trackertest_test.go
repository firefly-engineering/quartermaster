package trackertest

import (
	"errors"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func TestFakeReadyFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := New(t)
	ready := []string{tracker.Label}
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, Labels: ready, Assignees: []string{"ann"}})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 2}, Labels: ready, Assignees: []string{"bob", "cid"}})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 3}, Labels: ready})
	for _, c := range []struct {
		name      string
		me        string
		assignees []string
		want      []int
	}{
		{"no filter", "", nil, []int{1, 2, 3}},
		{"a login", "", []string{"cid"}, []int{2}},
		{"any of several", "", []string{"ann", "cid"}, []int{1, 2}},
		{"me unset matches no one", "", []string{tracker.Me}, nil},
		{"me", "bob", []string{tracker.Me}, []int{2}},
		{"me and a login", "bob", []string{"ann", tracker.Me}, []int{1, 2}},
	} {
		f.SetMe(c.me)
		got, err := f.Ready(ctx, "o/r", tracker.Filter{Assignees: c.assignees})
		if err != nil {
			t.Fatal(err)
		}
		var ns []int
		for _, is := range got {
			ns = append(ns, is.Ref.N)
		}
		if !slices.Equal(ns, c.want) {
			t.Errorf("%s: listed %v, want %v", c.name, ns, c.want)
		}
	}
}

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

	ready, err := f.Ready(ctx, "o/r", tracker.Filter{})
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
	ready, _ = f.Ready(ctx, "o/r", tracker.Filter{})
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

func TestFakeRecordsNativeFilters(t *testing.T) {
	t.Parallel()
	f := New(t)
	one := tracker.Ref{Repo: "o/r", N: 1}
	f.Add(tracker.Issue{Ref: one, Labels: []string{tracker.Label}})
	filter := tracker.Filter{GitHub: "label:x", Linear: map[string]any{"priority": map[string]any{"lte": 2}}}
	got, err := f.Ready(t.Context(), "o/r", filter)
	if err != nil || len(got) != 1 {
		t.Fatalf("native filters are not applied: %+v, err %v", got, err)
	}
	if fs := f.Filters(); len(fs) != 1 || fs[0].GitHub != "label:x" || fs[0].Linear["priority"] == nil {
		t.Errorf("filters %+v", fs)
	}
}

// A Linear team is a project too: Ready lists its refs by `<workspace>/<TEAM>`, and a GitHub
// project's by `owner/repo`, neither the other's.
func TestFakeReadyLinearTeam(t *testing.T) {
	t.Parallel()
	f := New(t)
	ready := []string{tracker.Label}
	f.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}, Labels: ready})
	f.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "OPS", N: 2}, Labels: ready})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 3}, Labels: ready})
	for project, want := range map[string]int{"acme/ENG": 1, "acme/OPS": 2, "o/r": 3} {
		got, err := f.Ready(t.Context(), project, tracker.Filter{})
		if err != nil || len(got) != 1 || got[0].Ref.N != want {
			t.Errorf("Ready(%s) = %+v, %v; want issue %d only", project, got, err, want)
		}
	}
}

func TestFakeBeadwork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := New(t)
	task := tracker.Ref{Repo: "o/r", Task: "bw-a1b2"}
	f.Add(tracker.Issue{Ref: task, Title: "t", Labels: []string{tracker.Label}})
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/other", Task: "bw-c3d4"}, Labels: []string{tracker.Label}})
	got, err := f.Ready(ctx, "o/r", tracker.Filter{})
	if err != nil || len(got) != 1 || got[0].Ref != task {
		t.Fatalf("ready %+v, err %v", got, err)
	}
	if err := f.SetLabel(ctx, task, "needs-triage", true); err != nil {
		t.Fatal(err)
	}
	if err := f.SetState(ctx, task, tracker.Closed, tracker.Completed); err != nil {
		t.Fatal(err)
	}
	is, err := f.Issue(ctx, task)
	if err != nil || is.State != tracker.Closed || !slices.Contains(is.Labels, "needs-triage") {
		t.Errorf("issue %+v, err %v", is, err)
	}
	if _, err := f.Issue(ctx, tracker.Ref{Repo: "o/r", Task: "bw-zzzz"}); !errors.Is(err, tracker.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func TestFakeTriage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := New(t)
	add := func(n int, state tracker.State, labels ...string) {
		f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: n}, State: state, Labels: labels})
	}
	add(1, tracker.Open)
	add(2, tracker.Open, "needs-triage")
	add(3, tracker.Open, tracker.Label)
	add(4, tracker.Closed)
	f.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/other", N: 5}})
	f.Add(tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 6}, StateType: tracker.TriageType})
	got, err := f.Triage(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	var nums []int
	for _, is := range got {
		nums = append(nums, is.Ref.N)
	}
	if !slices.Equal(nums, []int{1, 2}) {
		t.Errorf("listed %v, want the project's open issues awaiting triage", nums)
	}
	if got, _ := f.Triage(ctx, "acme/ENG"); len(got) != 1 || got[0].Ref.N != 6 {
		t.Errorf("Linear team listed %+v", got)
	}
	boom := errors.New("boom")
	f.FailTriage("o/r", boom)
	if _, err := f.Triage(ctx, "o/r"); !errors.Is(err, boom) {
		t.Errorf("failing project: %v", err)
	}
	if !slices.Equal(f.Triages(), []string{"o/r", "acme/ENG", "o/r"}) {
		t.Errorf("triages %v", f.Triages())
	}
}

func TestFakeParent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := New(t)
	epic := tracker.Ref{Repo: "o/r", N: 10}
	child := tracker.Ref{Repo: "o/r", N: 11}
	solo := tracker.Ref{Repo: "o/r", N: 12}
	linEpic := tracker.Ref{Workspace: "acme", Team: "ENG", N: 1}
	linChild := tracker.Ref{Workspace: "acme", Team: "ENG", N: 2}
	f.Add(tracker.Issue{Ref: child, Labels: []string{tracker.Label}, Parent: epic})
	f.Add(tracker.Issue{Ref: solo, Labels: []string{tracker.Label}})
	f.Add(tracker.Issue{Ref: linChild, Labels: []string{tracker.Label}, Parent: linEpic})

	got, err := f.Issue(ctx, child)
	if err != nil || got.Parent != epic {
		t.Fatalf("Issue(child) = %+v, %v; want parent %v", got, err, epic)
	}
	ready, err := f.Ready(ctx, "o/r", tracker.Filter{})
	if err != nil || len(ready) != 2 || ready[0].Parent != epic || ready[1].Parent != (tracker.Ref{}) {
		t.Fatalf("Ready(o/r) = %+v, %v; want parent %v then zero", ready, err, epic)
	}
	owner, err := f.ReadyInOwner(ctx, tracker.OwnerReadyQuery{Owner: "o"})
	if err != nil || len(owner) != 2 || owner[0].Parent != epic || owner[1].Parent != (tracker.Ref{}) {
		t.Fatalf("ReadyInOwner(o) = %+v, %v; want parent %v then zero", owner, err, epic)
	}
	lin, err := f.Ready(ctx, "acme/ENG", tracker.Filter{})
	if err != nil || len(lin) != 1 || lin[0].Parent != linEpic {
		t.Fatalf("Ready(acme/ENG) = %+v, %v; want parent %v", lin, err, linEpic)
	}
}
