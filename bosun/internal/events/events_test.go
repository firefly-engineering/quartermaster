package events_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
)

// note is a fake worklog that keeps a day: item_upsert and item_transition change it as the real
// ones do, and every write is logged.
type note struct {
	items    []worklog.Item
	titles   map[string]string
	noNote   bool
	failItem map[string]error // by item id: its upsert fails
	log      []string
}

func (n *note) Day(context.Context) (worklog.Day, error) {
	if n.noNote {
		return worklog.Day{}, worklog.ErrNoNote
	}
	return worklog.Day{Items: slices.Clone(n.items), Titles: n.titles}, nil
}

func (n *note) UpsertItem(_ context.Context, it worklog.NewItem) error {
	if err := n.failItem[it.ID]; err != nil {
		return err
	}
	n.log = append(n.log, fmt.Sprintf("item %s repo=%s bucket=%q title=%q", it.ID, it.Repo, it.Bucket, it.Title))
	if n.titles == nil {
		n.titles = map[string]string{}
	}
	n.titles[it.ID] = it.Title
	// where it lands: its bucket, or the note's Bosun section when it names no project, as
	// day_read reports the item back
	at := it.Bucket
	if it.Repo == "" {
		at = worklog.Bosun
	}
	if i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == it.ID }); i >= 0 {
		n.items[i].Bucket = at // an update keeps the state
		return nil
	}
	n.items = append(n.items, worklog.Item{Repo: it.Repo, Bucket: at, ID: it.ID, State: "TODO"})
	return nil
}

func (n *note) Transition(_ context.Context, id, to, summary string) error {
	n.log = append(n.log, fmt.Sprintf("transition %s %s %q", id, to, summary))
	i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == id })
	n.items[i].State = to
	return nil
}

// tick is one tick: the reports go to a new recorder, then are flushed.
func tick(t *testing.T, n *note, report func(events.Sink)) (string, error) {
	t.Helper()
	var out bytes.Buffer
	rec := events.New(&out)
	report(rec)
	err := rec.Flush(t.Context(), n)
	return out.String(), err
}

func TestProject(t *testing.T) {
	t.Parallel()
	for repo, want := range map[string]string{
		"o/r":                               "o-r",
		"firefly-engineering/quartermaster": "firefly-engineering-quartermaster",
		"Acme/Web_App.v2":                   "acme-web-app-v2",
	} {
		if got := events.Project(repo); got != want {
			t.Errorf("Project(%q) = %q, want %q", repo, got, want)
		}
		// A valid item id (spec §4.1): lowercase letters, digits and `-`.
		if id := events.ID(events.Error, repo, 1); strings.ContainsFunc(id, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-'
		}) {
			t.Errorf("ID %q is no item id", id)
		}
	}
	if got := events.ID(events.Hold, "o/r", 2); got != "bosun-hold-o-r--2" {
		t.Errorf("second occurrence = %q", got)
	}
	if got := events.ID(events.Budget, "", 1); got != "bosun-budget" {
		t.Errorf("ID with no project = %q, want bosun-budget", got)
	}
	if got := events.ID(events.Budget, "", 2); got != "bosun-budget--2" {
		t.Errorf("second occurrence with no project = %q", got)
	}
}

// Each kind is upserted once over repeated ticks, and moved to DONE once clear.
func TestEachKindOnceThenDone(t *testing.T) {
	t.Parallel()
	n := &note{}
	raise := func(s events.Sink) {
		s.Raise(events.PassFailed("dispatch", "o/r", errors.New("dispatch: o/r: boom")))
		s.Raise(events.Held("o/r", 2, 3, 3))
		s.Raise(events.TriageFailed("o/r", "acme/ENG-1", errors.New("rex not found")))
		s.Raise(events.BudgetLow("core 100/5000 left, resets 15:00 UTC"))
	}
	for i := 1; i <= 3; i++ {
		if _, err := tick(t, n, raise); err != nil {
			t.Fatal(err)
		}
		if len(n.log) != 4 {
			t.Fatalf("after tick %d the note was written %d times: %q", i, len(n.log), n.log)
		}
	}
	for _, id := range []string{"bosun-error-o-r", "bosun-hold-o-r", "bosun-triage-o-r"} {
		i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == id })
		if i < 0 || n.items[i].Repo != "o/r" || n.items[i].Bucket != "Decisions for you" || n.items[i].State != "TODO" {
			t.Errorf("item %s = %+v", id, n.items)
		}
	}
	if i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == "bosun-budget" }); i < 0 ||
		n.items[i].Repo != "" || n.items[i].Bucket != worklog.Bosun || n.items[i].State != "TODO" {
		t.Errorf("budget item = %+v, want no project and the Bosun section", n.items)
	}
	if !strings.Contains(n.titles["bosun-error-o-r"], "boom") || !strings.Contains(n.titles["bosun-hold-o-r"], "review or merge the open PRs") ||
		!strings.Contains(n.titles["bosun-budget"], "core 100/5000 left") {
		t.Errorf("titles %v", n.titles)
	}

	n.log = nil
	clear := func(s events.Sink) {
		s.Clear(events.Error, "o/r")
		s.Clear(events.Hold, "o/r")
		s.Clear(events.Triage, "o/r")
		s.Clear(events.Budget, "")
	}
	for i := 1; i <= 2; i++ {
		if _, err := tick(t, n, clear); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.log) != 4 {
		t.Fatalf("log %q, want four closes, once", n.log)
	}
	for _, id := range []string{"bosun-error-o-r", "bosun-hold-o-r", "bosun-triage-o-r", "bosun-budget"} {
		if !slices.ContainsFunc(n.log, func(l string) bool { return strings.HasPrefix(l, "transition "+id+" DONE \"cleared: ") }) {
			t.Errorf("%s not closed: %q", id, n.log)
		}
	}
}

// A budget event belongs to no project: it is upserted with neither repo nor bucket, and
// closed by id, so a change in the configured projects cannot orphan it. An item an older
// bosun filed under a project is neither matched nor closed.
func TestBudgetEventHasNoProject(t *testing.T) {
	t.Parallel()
	raise := func(s events.Sink) { s.Raise(events.BudgetLow("core 100/5000 left, resets 15:00 UTC")) }
	clear := func(s events.Sink) { s.Clear(events.Budget, "") }
	n := &note{}
	for i := 1; i <= 2; i++ {
		if _, err := tick(t, n, raise); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], `item bosun-budget repo= bucket="" title="bosun holds its GitHub passes`) {
		t.Fatalf("log %q, want one upsert of ^bosun-budget naming no project", n.log)
	}
	n.log = nil
	for _, step := range []func(events.Sink){clear, raise, raise} {
		if _, err := tick(t, n, step); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for _, it := range n.items {
		ids = append(ids, it.ID+":"+it.State+":"+it.Bucket)
	}
	if want := []string{"bosun-budget:DONE:" + worklog.Bosun, "bosun-budget--2:TODO:" + worklog.Bosun}; !slices.Equal(ids, want) {
		t.Errorf("items %q, want %q", ids, want)
	}
	if len(n.log) != 2 || !strings.HasPrefix(n.log[0], "transition bosun-budget DONE \"cleared: ") ||
		!strings.HasPrefix(n.log[1], "item bosun-budget--2 repo=") {
		t.Errorf("log %q, want the close by id then the second occurrence", n.log)
	}

	// An older bosun filed the event under a project: the new id is written beside it, and the
	// clear closes only its own.
	const title = "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes"
	n = &note{
		items:  []worklog.Item{{Repo: "o/old", Bucket: worklog.Decisions, ID: "bosun-budget-o-old", State: "TODO"}},
		titles: map[string]string{"bosun-budget-o-old": title},
	}
	if _, err := tick(t, n, raise); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], "item bosun-budget repo=") {
		t.Fatalf("log %q, want the event's own item", n.log)
	}
	n.log = nil
	if _, err := tick(t, n, clear); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], "transition bosun-budget DONE") {
		t.Errorf("log %q, want only the event's own item closed", n.log)
	}
}

func TestChangedTitleRewrites(t *testing.T) {
	t.Parallel()
	n := &note{}
	for _, waiting := range []int{3, 3, 4} {
		if _, err := tick(t, n, func(s events.Sink) { s.Raise(events.Held("o/r", waiting, waiting, 3)) }); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.log) != 2 {
		t.Errorf("log %q, want a write for the first title and the changed one", n.log)
	}
}

// A closed item is never reopened: the event that holds again is a new item.
func TestReraisedAfterDone(t *testing.T) {
	t.Parallel()
	n := &note{}
	hold := func(s events.Sink) { s.Raise(events.Held("o/r", 3, 3, 3)) }
	for _, step := range []func(events.Sink){hold, func(s events.Sink) { s.Clear(events.Hold, "o/r") }, hold, hold,
		func(s events.Sink) { s.Clear(events.Hold, "o/r") }, hold} {
		if _, err := tick(t, n, step); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for _, it := range n.items {
		ids = append(ids, it.ID+":"+it.State)
	}
	want := []string{"bosun-hold-o-r:DONE", "bosun-hold-o-r--2:DONE", "bosun-hold-o-r--3:TODO"}
	if !slices.Equal(ids, want) {
		t.Errorf("items %q, want %q", ids, want)
	}
}

// A raise and a clear of one kind in a tick: the raise wins, from either pass. Nothing reported
// leaves the item alone, and a clear with no item writes nothing.
func TestRaiseWinsAndUnreportedStays(t *testing.T) {
	t.Parallel()
	n := &note{}
	if _, err := tick(t, n, func(s events.Sink) { s.Raise(events.PassFailed("dispatch", "o/r", errors.New("x"))) }); err != nil {
		t.Fatal(err)
	}
	n.log = nil
	if _, err := tick(t, n, func(s events.Sink) {
		s.Clear(events.Error, "o/r")
		s.Raise(events.PassFailed("dispatch", "o/r", errors.New("x")))
		s.Raise(events.PassFailed("auto-merge", "o/r", errors.New("later: ignored")))
		s.Clear(events.Error, "o/other")
	}); err != nil || len(n.log) != 0 {
		t.Fatalf("log %q, err %v", n.log, err)
	}
	if _, err := tick(t, n, func(events.Sink) {}); err != nil || len(n.log) != 0 || n.items[0].State != "TODO" {
		t.Fatalf("log %q, items %+v, err %v", n.log, n.items, err)
	}
}

// A write that fails goes to the output and fails no other event; a day with no note takes none.
func TestWriteFailsAndNoNote(t *testing.T) {
	t.Parallel()
	n := &note{failItem: map[string]error{"bosun-hold-o-r": errors.New("vault locked")}}
	out, err := tick(t, n, func(s events.Sink) {
		s.Raise(events.Held("o/r", 3, 3, 3))
		s.Raise(events.PassFailed("dispatch", "o/r", errors.New("boom")))
	})
	if err == nil || !strings.Contains(err.Error(), "vault locked") {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out, "bosun: event ^bosun-hold-o-r: bosun holds new picks") || strings.Contains(out, "^bosun-error-o-r") {
		t.Errorf("out %q", out)
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], "item bosun-error-o-r ") {
		t.Errorf("log %q: the other event is still written", n.log)
	}

	n = &note{noNote: true}
	out, err = tick(t, n, func(s events.Sink) { s.Raise(events.Held("o/r", 3, 3, 3)) })
	if err != nil || len(n.log) != 0 || !strings.Contains(out, "bosun: event ^bosun-hold-o-r") {
		t.Errorf("no note: out %q, log %q, err %v", out, n.log, err)
	}
}

func TestTitlesAreOneLine(t *testing.T) {
	t.Parallel()
	e := events.PassFailed("auto-merge", "o/r", errors.New("first — with a dash\n\tsecond line\n"+strings.Repeat("x", 500)))
	if strings.ContainsAny(e.Title, "\n\t") || strings.Contains(e.Title, " — ") || strings.Contains(e.Title, "second line") {
		t.Errorf("title %q", e.Title)
	}
	long := events.PassFailed("dispatch", "o/r", errors.New(strings.Repeat("x", 500)))
	if len([]rune(long.Title)) > 300 {
		t.Errorf("title is %d runes", len([]rune(long.Title)))
	}
}

// A quota event is one item per account in the note's Bosun section, `bosun-quota-<account>`,
// closed once the account is back on pace.
func TestQuotaEventPerAccount(t *testing.T) {
	t.Parallel()
	if got := events.ID(events.QuotaKind("Work Claude"), "", 1); got != "bosun-quota-work-claude" {
		t.Errorf("ID = %q", got)
	}
	n := &note{}
	over := func(s events.Sink) {
		s.Raise(events.QuotaOver("claude", "5h window 80% used, 50% elapsed"))
		s.Clear(events.QuotaKind("antigravity"), "")
	}
	if _, err := tick(t, n, over); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], `item bosun-quota-claude repo= bucket="" title="bosun holds picks for the claude account`) {
		t.Fatalf("log %q", n.log)
	}
	if _, err := tick(t, n, over); err != nil || len(n.log) != 1 {
		t.Fatalf("a repeat wrote: %q, %v", n.log, err)
	}
	if _, err := tick(t, n, func(s events.Sink) { s.Clear(events.QuotaKind("claude"), "") }); err != nil {
		t.Fatal(err)
	}
	if last := n.log[len(n.log)-1]; last != `transition bosun-quota-claude DONE "cleared: the account is back on pace"` {
		t.Errorf("log %q", n.log)
	}
}
