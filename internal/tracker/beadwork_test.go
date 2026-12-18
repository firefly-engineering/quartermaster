package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// bwCall is one run of the fake bw.
type bwCall struct {
	dir  string
	args []string
}

// fakeBW answers bw with replies keyed by the first argument, else with err, and keeps each call.
type fakeBW struct {
	replies map[string]string
	err     error
	calls   []bwCall
}

func (f *fakeBW) run(_ context.Context, dir string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, bwCall{dir, args})
	if f.err != nil {
		return nil, f.err
	}
	return []byte(f.replies[args[0]]), nil
}

func (f *fakeBW) tracker() *Beadwork {
	return NewBeadwork(f.run, func(project string) (string, error) {
		if project == "o/nowhere" {
			return "", errors.New("no checkout")
		}
		return "/checkouts/" + project, nil
	})
}

const bwTaskJSON = `{"id":"bw-a1b2","title":"T","description":"D","status":"open","labels":["ready-for-agent","bug"],
"priority":1,"assignee":"ann","type":"task","blocked_by":[],"blocks":[],"created":"2026-12-01T00:00:00Z",
"comments":[{"text":"c1","author":"bob","timestamp":"x"},{"text":"c2","timestamp":"y"}]}`

var bwRef = Ref{Repo: "o/r", Task: "bw-a1b2"}

func TestBeadworkIssue(t *testing.T) {
	t.Parallel()
	f := &fakeBW{replies: map[string]string{"show": bwTaskJSON}}
	is, err := f.tracker().Issue(t.Context(), bwRef)
	if err != nil {
		t.Fatal(err)
	}
	if want := (bwCall{"/checkouts/o/r", []string{"show", "bw-a1b2", "--json"}}); len(f.calls) != 1 ||
		f.calls[0].dir != want.dir || !slices.Equal(f.calls[0].args, want.args) {
		t.Errorf("calls %+v, want %+v", f.calls, want)
	}
	if is.Ref != bwRef || is.Title != "T" || is.Body != "D" || is.URL != "beadwork:o/r/bw-a1b2" || is.State != Open ||
		is.Priority != 2 || !slices.Equal(is.Labels, []string{"ready-for-agent", "bug"}) ||
		!slices.Equal(is.Assignees, []string{"ann"}) || is.PullRequest ||
		!slices.Equal(is.Comments, []Comment{{Author: "bob", Text: "c1"}, {Text: "c2"}}) {
		t.Errorf("issue %+v", is)
	}
}

func TestBeadworkIssueStates(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status, reason string
		state          State
		want           Reason
		ok             bool
	}{
		{"open", "", Open, "", true},
		{"in_progress", "", Open, "", true},
		{"deferred", "", Open, "", true},
		{"closed", "", Closed, "", true},
		{"closed", "Completed", Closed, Completed, true},
		{"closed", "wont do", Closed, "wont do", true},
		{"archived", "", 0, "", false},
	} {
		f := &fakeBW{replies: map[string]string{"show": `{"id":"bw-a1b2","status":"` + c.status + `","close_reason":"` + c.reason + `"}`}}
		is, err := f.tracker().Issue(t.Context(), bwRef)
		if (err == nil) != c.ok || is.State != c.state || is.Reason != c.want {
			t.Errorf("%s/%s: %+v, %v", c.status, c.reason, is, err)
		}
	}
}

func TestBeadworkPriority(t *testing.T) {
	t.Parallel()
	for p, want := range map[int]int{0: 1, 1: 2, 2: 3, 3: 4, 4: 4, -1: 0, 5: 0} {
		if got := priorityOf(p); got != want {
			t.Errorf("P%d = %d, want %d", p, got, want)
		}
	}
}

func TestBeadworkIssueErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	t.Run("unknown id is not found, with bw's words", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{err: errors.New(`exited non-zero: error: no issue found matching "bw-a1b2"`)}
		_, err := f.tracker().Issue(ctx, bwRef)
		if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), `no issue found matching "bw-a1b2"`) {
			t.Errorf("err %v", err)
		}
	})
	t.Run("another failure carries stderr and is not not-found", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{err: errors.New("beadwork not initialized. Run: bw init")}
		_, err := f.tracker().Issue(ctx, bwRef)
		if err == nil || errors.Is(err, ErrNotFound) || !strings.HasPrefix(err.Error(), "bw: ") ||
			!strings.Contains(err.Error(), "beadwork not initialized") {
			t.Errorf("err %v", err)
		}
	})
	t.Run("a partial id matched another task", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{replies: map[string]string{"show": `{"id":"bw-a1b2c","status":"open"}`}}
		if _, err := f.tracker().Issue(ctx, Ref{Repo: "o/r", Task: "bw-a1b"}); !errors.Is(err, ErrNotFound) {
			t.Errorf("err %v", err)
		}
	})
	t.Run("bad JSON", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{replies: map[string]string{"show": `nope`}}
		if _, err := f.tracker().Issue(ctx, bwRef); err == nil {
			t.Error("no error")
		}
	})
	t.Run("another kind of ref", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{}
		for _, ref := range []Ref{{Repo: "o/r", N: 1}, {Workspace: "acme", Team: "ENG", N: 1}, {}} {
			if _, err := f.tracker().Issue(ctx, ref); err == nil {
				t.Errorf("%v read", ref)
			}
		}
		if len(f.calls) != 0 {
			t.Errorf("ran bw: %+v", f.calls)
		}
	})
	t.Run("no checkout", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{}
		_, err := f.tracker().Issue(ctx, Ref{Repo: "o/nowhere", Task: "bw-a1b2"})
		if err == nil || !strings.Contains(err.Error(), "no checkout") || len(f.calls) != 0 {
			t.Errorf("err %v, calls %+v", err, f.calls)
		}
	})
	t.Run("not available", func(t *testing.T) {
		t.Parallel()
		if _, err := NewBeadwork(nil, nil).Issue(ctx, bwRef); err == nil {
			t.Error("no error")
		}
		if _, err := NewBeadwork(nil, nil).Ready(ctx, "o/r", Filter{}); err == nil {
			t.Error("no error")
		}
	})
}

func TestBeadworkReady(t *testing.T) {
	t.Parallel()
	ready := `[
 {"id":"bw-0001","title":"a","status":"open","labels":["ready-for-agent"],"priority":0,"assignee":"ann"},
 {"id":"bw-0002","title":"human","status":"open","labels":["ready-for-human"],"priority":0},
 {"id":"bw-0003","title":"both","status":"open","labels":["ready-for-agent","ready-for-human"]},
 {"id":"bw-0004","title":"untriaged","status":"open","labels":["needs-triage"]},
 {"id":"bw-0005","title":"b","status":"deferred","labels":["ready-for-agent","x"],"priority":3,"assignee":"bob"},
 {"id":"bw-0006","title":"c","status":"open","labels":null}
]`
	list := func(t *testing.T, filter Filter) []string {
		t.Helper()
		f := &fakeBW{replies: map[string]string{"ready": ready}}
		got, err := f.tracker().Ready(t.Context(), "o/r", filter)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 1 || f.calls[0].dir != "/checkouts/o/r" || !slices.Equal(f.calls[0].args, []string{"ready", "--json"}) {
			t.Errorf("calls %+v", f.calls)
		}
		var ids []string
		for _, is := range got {
			if is.Ref.Repo != "o/r" || is.State != Open || is.URL != is.Ref.URL() || !is.Ref.Valid() {
				t.Errorf("issue %+v", is)
			}
			ids = append(ids, is.Ref.Task)
		}
		return ids
	}
	if got := list(t, Filter{}); !slices.Equal(got, []string{"bw-0001", "bw-0005"}) {
		t.Errorf("listed %v: only ready-for-agent, never ready-for-human", got)
	}
	if got := list(t, Filter{Assignees: []string{"bob", "cid"}}); !slices.Equal(got, []string{"bw-0005"}) {
		t.Errorf("assignee filter listed %v", got)
	}
	f := &fakeBW{replies: map[string]string{"ready": ready}}
	got, _ := f.tracker().Ready(t.Context(), "o/r", Filter{})
	if got[0].Priority != 1 || got[1].Priority != 4 || got[0].Assignees[0] != "ann" {
		t.Errorf("fields %+v", got)
	}
}

func TestBeadworkReadyEdges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := &fakeBW{replies: map[string]string{"ready": "null\n"}}
	if got, err := f.tracker().Ready(ctx, "o/r", Filter{}); err != nil || len(got) != 0 {
		t.Errorf("null: %v, %v", got, err)
	}
	if _, err := f.tracker().Ready(ctx, "o/r", Filter{Assignees: []string{Me}}); err == nil {
		t.Error("me resolved")
	}
	if _, err := f.tracker().Ready(ctx, "not a repo", Filter{}); err == nil {
		t.Error("bad project")
	}
	f.replies["ready"] = `[{"id":"weird id","status":"open","labels":["ready-for-agent"]}]`
	if _, err := f.tracker().Ready(ctx, "o/r", Filter{}); err == nil {
		t.Error("a task id no ref can name was listed")
	}
	f.err = errors.New("exited non-zero: error: beadwork not initialized")
	if _, err := f.tracker().Ready(ctx, "o/r", Filter{}); err == nil || !strings.Contains(err.Error(), "beadwork not initialized") {
		t.Errorf("err %v", err)
	}
}

func TestBeadworkWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, c := range []struct {
		name string
		do   func(*Beadwork) error
		want []string
	}{
		{"comment", func(b *Beadwork) error { return b.Comment(ctx, bwRef, "hi -x --json") }, []string{"comment", "bw-a1b2", "hi -x --json"}},
		{"label on", func(b *Beadwork) error { return b.SetLabel(ctx, bwRef, "needs-triage", true) }, []string{"label", "bw-a1b2", "+needs-triage"}},
		{"label off", func(b *Beadwork) error { return b.SetLabel(ctx, bwRef, Label, false) }, []string{"label", "bw-a1b2", "-ready-for-agent"}},
		{"close", func(b *Beadwork) error { return b.SetState(ctx, bwRef, Closed, "") }, []string{"close", "bw-a1b2"}},
		{"close with reason", func(b *Beadwork) error { return b.SetState(ctx, bwRef, Closed, Completed) }, []string{"close", "bw-a1b2", "--reason", "completed"}},
		{"reopen", func(b *Beadwork) error { return b.SetState(ctx, bwRef, Open, "") }, []string{"reopen", "bw-a1b2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeBW{replies: map[string]string{"show": bwTaskJSON}}
			if err := c.do(f.tracker()); err != nil {
				t.Fatal(err)
			}
			// every write first reads the task, so a partial id cannot reach another one
			if len(f.calls) != 2 || f.calls[0].args[0] != "show" || f.calls[1].dir != "/checkouts/o/r" ||
				!slices.Equal(f.calls[1].args, c.want) {
				t.Errorf("calls %+v, want a show then %v", f.calls, c.want)
			}
		})
	}
}

func TestBeadworkWriteRefusals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := &fakeBW{replies: map[string]string{"show": bwTaskJSON}}
	b := f.tracker()
	for name, err := range map[string]error{
		"merged":       b.SetState(ctx, bwRef, Merged, ""),
		"github ref":   b.Comment(ctx, Ref{Repo: "o/r", N: 1}, "x"),
		"linear ref":   b.SetLabel(ctx, Ref{Workspace: "acme", Team: "ENG", N: 1}, "x", true),
		"empty label":  b.SetLabel(ctx, bwRef, "", true),
		"flag-like":    b.SetLabel(ctx, bwRef, "-x", true),
		"signed label": b.SetLabel(ctx, bwRef, "+x", true),
		"spaced label": b.SetLabel(ctx, bwRef, "a b", true),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("ran bw: %+v", f.calls)
	}
	// a write to a task bw does not know is not found, and writes nothing
	g := &fakeBW{err: errors.New(`error: no issue found matching "bw-a1b2"`)}
	if err := g.tracker().Comment(ctx, bwRef, "x"); !errors.Is(err, ErrNotFound) || len(g.calls) != 1 {
		t.Errorf("err %v, calls %+v", err, g.calls)
	}
}

func TestBeadworkCreate(t *testing.T) {
	t.Parallel()
	p := 0
	f := &fakeBW{replies: map[string]string{"create": "bw-c3d4\n"}}
	ref, err := f.tracker().Create(t.Context(), "o/r", NewTask{Title: "T", Description: "D", Type: "bug", Priority: &p,
		Labels: []string{"x", LabelTriage}})
	if err != nil {
		t.Fatal(err)
	}
	if ref != (Ref{Repo: "o/r", Task: "bw-c3d4"}) || ref.URL() != "beadwork:o/r/bw-c3d4" {
		t.Errorf("ref %+v", ref)
	}
	want := []string{"create", "T", "--silent", "--labels", "needs-triage,x", "--type", "bug", "--priority", "0", "--description", "D"}
	if len(f.calls) != 1 || f.calls[0].dir != "/checkouts/o/r" || !slices.Equal(f.calls[0].args, want) {
		t.Errorf("calls %+v, want %v", f.calls, want)
	}
}

func TestBeadworkCreateMinimalAlwaysTriages(t *testing.T) {
	t.Parallel()
	f := &fakeBW{replies: map[string]string{"create": "bw-c3d4"}}
	if _, err := f.tracker().Create(t.Context(), "o/r", NewTask{Title: "T"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"create", "T", "--silent", "--labels", "needs-triage"}; !slices.Equal(f.calls[0].args, want) {
		t.Errorf("args %v, want %v", f.calls[0].args, want)
	}
}

func TestBeadworkCreateRefusals(t *testing.T) {
	t.Parallel()
	five := 5
	for _, c := range []struct {
		name, project, reply string
		task                 NewTask
		want                 string
	}{
		{"project", "nope", "bw-a1b2", NewTask{Title: "T"}, "owner/repo"},
		{"empty title", "o/r", "bw-a1b2", NewTask{Title: " "}, "title"},
		{"flag title", "o/r", "bw-a1b2", NewTask{Title: "--json"}, "title"},
		{"priority", "o/r", "bw-a1b2", NewTask{Title: "T", Priority: &five}, "priority"},
		{"label", "o/r", "bw-a1b2", NewTask{Title: "T", Labels: []string{"a,b"}}, "label"},
		{"type", "o/r", "bw-a1b2", NewTask{Title: "T", Type: "a b"}, "type"},
		{"no checkout", "o/nowhere", "bw-a1b2", NewTask{Title: "T"}, "no checkout"},
		{"junk id", "o/r", "created bw-a1b2", NewTask{Title: "T"}, "not a task id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeBW{replies: map[string]string{"create": c.reply}}
			_, err := f.tracker().Create(t.Context(), c.project, c.task)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

func TestBeadworkCommentRefusesFlagLikeText(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "  ", "-p", "--json"} {
		b := NewBeadwork(func(context.Context, string, ...string) ([]byte, error) {
			t.Fatalf("bw ran for comment %q", body)
			return nil, nil
		}, func(string) (string, error) { return "/repo", nil })
		if err := b.Comment(context.Background(), Ref{Repo: "o/r", Task: "bw-a1b2"}, body); err == nil {
			t.Errorf("Comment(%q): want an error", body)
		}
	}
}

func TestBeadworkReadyFilter(t *testing.T) {
	t.Parallel()
	ready := `[
 {"id":"bw-0001","status":"open","labels":["ready-for-agent"]},
 {"id":"bw-0002","status":"open","labels":["ready-for-human","bug"]},
 {"id":"bw-0003","status":"open","labels":["ready-for-agent","bug"]},
 {"id":"bw-0004","status":"open","labels":["ready-for-agent","bug"],"assignee":"ann"}
]`
	// bw list --label bug also lists a task that is not ready, one not labelled ready-for-agent, and
	// the ready-for-human one: the filter intersects, so none of these widens the result.
	list := `[{"id":"bw-0002"},{"id":"bw-0003"},{"id":"bw-0004"},{"id":"bw-9999"}]`
	f := &fakeBW{replies: map[string]string{"ready": ready, "list": list}}
	got, err := f.tracker().Ready(t.Context(), "o/r", Filter{Beadwork: []string{"--label", "bug", "--priority", "1"}})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, is := range got {
		ids = append(ids, is.Ref.Task)
	}
	if !slices.Equal(ids, []string{"bw-0003", "bw-0004"}) {
		t.Errorf("listed %v", ids)
	}
	if len(f.calls) != 2 || !slices.Equal(f.calls[1].args, []string{"list", "--label", "bug", "--priority", "1", "--limit", "0", "--json"}) ||
		f.calls[1].dir != "/checkouts/o/r" {
		t.Errorf("calls %+v", f.calls)
	}

	// With an assignee too, both narrow.
	f = &fakeBW{replies: map[string]string{"ready": ready, "list": list}}
	got, _ = f.tracker().Ready(t.Context(), "o/r", Filter{Beadwork: []string{"--label", "bug"}, Assignees: []string{"ann"}})
	if len(got) != 1 || got[0].Ref.Task != "bw-0004" {
		t.Errorf("assignee and filter: %+v", got)
	}

	// A list that is "null" keeps nothing; no ready task runs no list.
	f = &fakeBW{replies: map[string]string{"ready": ready, "list": "null"}}
	if got, err = f.tracker().Ready(t.Context(), "o/r", Filter{Beadwork: []string{"--type", "bug"}}); err != nil || len(got) != 0 {
		t.Errorf("null list: %+v, %v", got, err)
	}
	f = &fakeBW{replies: map[string]string{"ready": "null"}}
	if _, err = f.tracker().Ready(t.Context(), "o/r", Filter{Beadwork: []string{"--type", "bug"}}); err != nil || len(f.calls) != 1 {
		t.Errorf("no ready task: %v, calls %+v", err, f.calls)
	}

	// A flag that is not a selector never reaches bw.
	f = &fakeBW{replies: map[string]string{"ready": ready}}
	if _, err = f.tracker().Ready(t.Context(), "o/r", Filter{Beadwork: []string{"--all"}}); err == nil || len(f.calls) != 0 {
		t.Errorf("--all: err %v, calls %+v", err, f.calls)
	}
}

func TestCheckBeadworkFilter(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		ok   bool
	}{
		{nil, true},
		{[]string{"--type", "bug", "--label", "x y", "--priority", "1", "--grep", "needle"}, true},
		{[]string{"--label", "a", "--label", "b"}, true},
		{[]string{"--status", "closed"}, false},
		{[]string{"--limit", "3"}, false},
		{[]string{"--all"}, false},
		{[]string{"--json"}, false},
		{[]string{"--label"}, false},
		{[]string{"--label", ""}, false},
		{[]string{"--label", "--all"}, false},
		{[]string{"bug"}, false},
		{[]string{"--label=bug"}, false},
	} {
		if err := CheckBeadworkFilter(c.args); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.args, err)
		}
	}
}
