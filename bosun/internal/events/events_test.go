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
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// note is a fake worklog that keeps the records: item_upsert and item_transition change them as
// the real ones do, day_read lists the open ones only and record_read any, and every write is
// logged.
type note struct {
	items    []worklog.Item   // every record, closed ones too
	failItem map[string]error // by item id: its upsert fails
	log      []string
}

func (n *note) title(id string) string {
	for _, i := range n.items {
		if i.ID == id {
			return i.Title
		}
	}
	return ""
}

func (n *note) Day(context.Context) (worklog.Day, error) {
	var d worklog.Day
	for _, i := range n.items {
		if !vocab.Terminal(i.State) {
			d.Items = append(d.Items, i)
		}
	}
	return d, nil
}

func (n *note) Record(_ context.Context, by worklog.RecordBy) (worklog.Item, bool, error) {
	for _, i := range n.items {
		if i.ID == by.ID {
			return i, true, nil
		}
	}
	return worklog.Item{}, false, nil
}

func (n *note) UpsertItem(_ context.Context, it worklog.NewItem) (worklog.Item, error) {
	if err := n.failItem[it.ID]; err != nil {
		return worklog.Item{}, err
	}
	n.log = append(n.log, fmt.Sprintf("item %s repo=%s kind=%q title=%q", it.ID, it.Repo, it.Kind, it.Title))
	if i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == it.ID }); i >= 0 {
		n.items[i].Title = it.Title // an update keeps the state
		return n.items[i], nil
	}
	n.items = append(n.items, worklog.Item{Repo: it.Repo, Kind: it.Kind, ID: it.ID, Title: it.Title, State: "TODO"})
	return n.items[len(n.items)-1], nil
}

func (n *note) Transition(_ context.Context, id, to, summary string) (worklog.Item, error) {
	n.log = append(n.log, fmt.Sprintf("transition %s %s %q", id, to, summary))
	i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == id })
	n.items[i].State = to
	return n.items[i], nil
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
	if got := events.ID(events.Hold, "o/r", 2); got != "bosun-hold-o-r-again-2" {
		t.Errorf("second occurrence = %q", got)
	}
	if got := events.ID(events.Budget, "", 1); got != "bosun-budget" {
		t.Errorf("ID with no project = %q, want bosun-budget", got)
	}
	if got := events.ID(events.Budget, "", 2); got != "bosun-budget-again-2" {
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
		s.Raise(events.BudgetLow("", false, "core 100/5000 left, resets 15:00 UTC"))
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
		if i < 0 || n.items[i].Repo != "o/r" || n.items[i].Kind != vocab.KindEvent || n.items[i].State != "TODO" {
			t.Errorf("item %s = %+v", id, n.items)
		}
	}
	if i := slices.IndexFunc(n.items, func(x worklog.Item) bool { return x.ID == "bosun-budget" }); i < 0 ||
		n.items[i].Repo != "" || n.items[i].Kind != vocab.KindEvent || n.items[i].State != "TODO" {
		t.Errorf("budget item = %+v, want an event of no project", n.items)
	}
	if !strings.Contains(n.title("bosun-error-o-r"), "boom") || !strings.Contains(n.title("bosun-hold-o-r"), "review or merge the open PRs") ||
		!strings.Contains(n.title("bosun-budget"), "core 100/5000 left") {
		t.Errorf("titles %+v", n.items)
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

// A budget event belongs to no project: it is upserted with no repo, and
// closed by id, so a change in the configured projects cannot orphan it. An item an older
// bosun filed under a project is neither matched nor closed.
func TestBudgetEventHasNoProject(t *testing.T) {
	t.Parallel()
	raise := func(s events.Sink) { s.Raise(events.BudgetLow("", false, "core 100/5000 left, resets 15:00 UTC")) }
	clear := func(s events.Sink) { s.Clear(events.Budget, "") }
	n := &note{}
	for i := 1; i <= 2; i++ {
		if _, err := tick(t, n, raise); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], `item bosun-budget repo= kind="event" title="bosun holds its GitHub passes`) {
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
		ids = append(ids, it.ID+":"+it.State+":"+string(it.Kind))
	}
	if want := []string{"bosun-budget:DONE:event", "bosun-budget-again-2:TODO:event"}; !slices.Equal(ids, want) {
		t.Errorf("items %q, want %q", ids, want)
	}
	if len(n.log) != 2 || !strings.HasPrefix(n.log[0], "transition bosun-budget DONE \"cleared: ") ||
		!strings.HasPrefix(n.log[1], "item bosun-budget-again-2 repo=") {
		t.Errorf("log %q, want the close by id then the second occurrence", n.log)
	}

	// An older bosun filed the event under a project: the new id is written beside it, and the
	// clear closes only its own.
	const title = "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes"
	n = &note{
		items: []worklog.Item{{Repo: "o/old", Kind: vocab.KindEvent, ID: "bosun-budget-o-old", State: "TODO", Title: title}},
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
	want := []string{"bosun-hold-o-r:DONE", "bosun-hold-o-r-again-2:DONE", "bosun-hold-o-r-again-3:TODO"}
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

// PickFailed names the backed-off pick failure with instructions to retry sooner, and re-raising
// it over another pass's Clear replaces an earlier solved error under the same record id.
func TestPickFailedEvent(t *testing.T) {
	t.Parallel()
	e := events.PickFailed("o/r", "dispatch: o/r#1: no machine has gpu\nsecond line")
	if e.Kind != events.Error || e.Repo != "o/r" ||
		strings.Contains(e.Title, "second line") || strings.Contains(e.Title, "next tick retries") ||
		!strings.Contains(e.Title, "no machine has gpu") ||
		!strings.Contains(e.Title, "backed off") ||
		!strings.Contains(e.Title, "start it by hand") ||
		!strings.Contains(e.Title, "backoff.json") {
		t.Fatalf("unexpected PickFailed event: %+v", e)
	}
	if empty := events.PickFailed("o/r", ""); !strings.Contains(empty.Title, "a pick's dispatch failed") {
		t.Fatalf("empty reason fallback: %+v", empty)
	}
	n := &note{}
	// Tick 1: auto-merge fails first, then pick fails (first Raise wins).
	if _, err := tick(t, n, func(s events.Sink) {
		s.Raise(events.PassFailed("auto-merge", "o/r", errors.New("gh timeout")))
		s.Raise(e)
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(n.title("bosun-error-o-r"), "auto-merge") {
		t.Fatalf("tick 1 title = %q, want auto-merge", n.title("bosun-error-o-r"))
	}
	// Tick 2: auto-merge is clean (Clear) while dispatch re-raises PickFailed; the same id updates
	// its title to the pick failure, and a third identical tick writes nothing.
	n.log = nil
	for i := 2; i <= 3; i++ {
		if _, err := tick(t, n, func(s events.Sink) {
			s.Clear(events.Error, "o/r")
			s.Raise(e)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.log) != 1 || len(n.items) != 1 || n.items[0].ID != "bosun-error-o-r" || !strings.Contains(n.items[0].Title, "backed off") {
		t.Fatalf("ticks 2-3: log=%q items=%+v", n.log, n.items)
	}
}

// Settle closes the open events of its kind whose project it says is gone, and no other: a raise wins,
// and a tick that settles nothing else still reads the records, once.
func TestSettle(t *testing.T) {
	t.Parallel()
	n := &note{}
	raise := func(repos ...string) func(events.Sink) {
		return func(s events.Sink) {
			for _, repo := range repos {
				s.Raise(events.TemplateMissing(vocab.Unprepared{Environment: "box", Repo: repo}))
			}
		}
	}
	if _, err := tick(t, n, raise("o/gone", "o/kept", "o/raised")); err != nil {
		t.Fatal(err)
	}
	if _, err := tick(t, n, func(s events.Sink) { s.Raise(events.PassFailed("dispatch", "o/gone", errors.New("x"))) }); err != nil {
		t.Fatal(err)
	}
	n.log = nil
	rec := events.New(nil)
	rec.Settle(events.Template, func(open []worklog.Item, repo string) bool { return len(open) == 4 && repo != "o/kept" })
	if rec.Empty() {
		t.Error("empty")
	}
	raise("o/raised")(rec)
	if err := rec.Flush(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 1 || !strings.HasPrefix(n.log[0], "transition bosun-template-o-gone DONE ") {
		t.Errorf("log %q", n.log)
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

// A quota event is one item per quota in the note's Bosun section, `bosun-quota-<account>` or
// `bosun-quota-<account>-<pool>`, closed once the quota is back on pace.
func TestQuotaEventPerQuota(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ account, pool, id string }{
		{"Work Claude", "", "bosun-quota-work-claude"},
		{"antigravity", "Gemini Models", "bosun-quota-antigravity-gemini-models"},
	} {
		if got := events.ID(events.QuotaKind(tt.account, tt.pool), "", 1); got != tt.id {
			t.Errorf("ID = %q, want %q", got, tt.id)
		}
	}
	n := &note{}
	over := func(s events.Sink) {
		s.Raise(events.QuotaOver("antigravity", "Gemini Models", "5h window 80% used, 50% elapsed"))
		s.Raise(events.QuotaOver("antigravity", "Claude and GPT models", "5h window 90% used, 50% elapsed"))
		s.Clear(events.QuotaKind("antigravity", ""), "") // ADR 0020's per-account event
	}
	if _, err := tick(t, n, over); err != nil {
		t.Fatal(err)
	}
	if len(n.log) != 2 ||
		!strings.HasPrefix(n.log[0], `item bosun-quota-antigravity-claude-and-gpt-models repo= kind="event" title="bosun passes over the antigravity (Claude and GPT models) quota`) ||
		!strings.HasPrefix(n.log[1], `item bosun-quota-antigravity-gemini-models repo= kind="event"`) {
		t.Fatalf("log %q", n.log)
	}
	if _, err := tick(t, n, over); err != nil || len(n.log) != 2 {
		t.Fatalf("a repeat wrote: %q, %v", n.log, err)
	}
	if _, err := tick(t, n, func(s events.Sink) { s.Clear(events.QuotaKind("antigravity", "Gemini Models"), "") }); err != nil {
		t.Fatal(err)
	}
	if last := n.log[len(n.log)-1]; last != `transition bosun-quota-antigravity-gemini-models DONE "cleared: the quota is back on pace"` {
		t.Errorf("log %q", n.log)
	}
}

// A harness that fails its preflight in a configured environment has an event of its own.
func TestPreflightFailedInAnEnvironment(t *testing.T) {
	t.Parallel()
	e := events.PreflightFailed("box", "claude", []string{"harness claude: tool nix not found"})
	if e.Kind != "preflight-claude-in-box" || !strings.Contains(e.Title, "harness claude in environment box, its preflight fails: tool nix") {
		t.Errorf("event %+v", e)
	}
	if k := events.PreflightKind(vocab.DefaultPlaypen, "claude"); k != "preflight-claude-in-default-playpen" {
		t.Errorf("in the default playpen, kind %q", k)
	}
	if k := events.PreflightKind("", "claude"); k != "preflight-claude" {
		t.Errorf("kind %q", k)
	}
}

// A harness that only a reviewer would be on has an event of its own, beside the one of the
// harness's dispatches, and it says none is held.
func TestReviewPreflightFailed(t *testing.T) {
	t.Parallel()
	e := events.ReviewPreflightFailed("claude", []string{"harness claude: tool nix not found"})
	if e.Kind != "review-preflight-claude" || e.Repo != "" || strings.Contains(e.Title, "holds dispatches") ||
		!strings.Contains(e.Title, "harness claude") || !strings.Contains(e.Title, "its preflight fails: tool nix not found; no dispatch is held") {
		t.Errorf("event %+v", e)
	}
	n := &note{}
	if _, err := tick(t, n, func(s events.Sink) {
		s.Raise(e)
		s.Raise(events.PreflightFailed("", "claude", []string{"x"}))
	}); err != nil || len(n.log) != 2 {
		t.Fatalf("log %q, %v", n.log, err)
	}
}

// A machine's silence is one event while it lasts, and closes when it answers, whatever else is said of
// machines; its preflight's stays while nothing is known of it.
func TestMachineEvents(t *testing.T) {
	t.Parallel()
	n := &note{}
	step := func(want []string, report func(*events.Recorder)) {
		t.Helper()
		n.log = nil
		rec := events.New(nil)
		report(rec)
		if err := rec.Flush(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		ok := len(n.log) == len(want)
		for i := range min(len(want), len(n.log)) {
			ok = ok && strings.HasPrefix(n.log[i], want[i])
		}
		if !ok {
			t.Errorf("log %q, want %q", n.log, want)
		}
	}
	silent := func(r *events.Recorder) {
		r.Raise(events.MachineUnanswered("Shirka", "no route"))
		r.SettleAll(events.MachineSilent)
		r.SettleAll(events.MachinePreflight, "Shirka")
	}
	step([]string{"item bosun-machine-preflight-gone ", "item bosun-machine-preflight-shirka "}, func(r *events.Recorder) {
		r.Raise(events.MachinePreflightFailed("Shirka", []string{"nix: not found"}))
		r.Raise(events.MachinePreflightFailed("gone", []string{"x"}))
		r.SettleAll(events.MachinePreflight)
	})
	step([]string{"transition bosun-machine-preflight-gone DONE ", "item bosun-machine-silent-shirka "}, silent)
	step(nil, silent)
	answers := func(r *events.Recorder) {
		r.SettleAll(events.MachineSilent)
		r.SettleAll(events.MachinePreflight)
	}
	step([]string{"transition bosun-machine-preflight-shirka DONE ", "transition bosun-machine-silent-shirka DONE "}, answers)
	step([]string{"item bosun-machine-renewal-shirka "}, func(r *events.Recorder) {
		r.Raise(events.MachineRenewalFailed("Shirka", "r-1", "no route"))
		r.SettleAll(events.MachineRenewal)
	})
	step([]string{"transition bosun-machine-renewal-shirka DONE "}, func(r *events.Recorder) { r.SettleAll(events.MachineRenewal) })
	step([]string{"item bosun-machine-silent-shirka-again-2 "}, silent)
	step([]string{"transition bosun-machine-silent-shirka-again-2 DONE "}, answers)
}

// Each identity's budget has an event of its own, whose id no occurrence of the default one's has.
func TestBudgetEventNamesItsIdentity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		identity string
		shared   bool
		id, says string
	}{
		{"", false, "bosun-budget", "bosun holds its GitHub passes, the rate-limit budget is low (x)"},
		{"", true, "bosun-budget", "passes for the projects of the default identity, the"},
		{"Work", false, "bosun-budget-as-work", "passes for the projects of identity Work, the"},
		{"again-2", true, "bosun-budget-as-again-2", "of identity again-2, the"},
	} {
		e := events.BudgetLow(tt.identity, tt.shared, "x")
		if id := events.ID(e.Kind, e.Repo, 1); id != tt.id || !strings.Contains(e.Title, tt.says) || e.Kind != events.BudgetKind(tt.identity) {
			t.Errorf("%q: %s %q", tt.identity, id, e.Title)
		}
	}
}

// A run whose publish is held has one event, however many ticks raise it, which closes once no open record
// says it is held; another run's stays, and one held again takes the next id.
func TestPublishHeldEvents(t *testing.T) {
	t.Parallel()
	n := &note{items: []worklog.Item{
		{ID: "r-7", Repo: "o/r", Kind: vocab.KindIssue, State: vocab.InProgress, HoldOverdue: true},
		{ID: "try-again-2", Repo: "o/r", Kind: vocab.KindIssue, State: vocab.InProgress, HoldOverdue: true},
		{ID: "loose-again-2", Kind: vocab.KindIssue, State: vocab.InProgress, HoldOverdue: true},
	}}
	step := func(want []string, raise ...string) {
		t.Helper()
		n.log = nil
		r := events.New(nil)
		for _, id := range raise {
			repo := "o/r"
			if id == "loose-again-2" {
				repo = ""
			}
			r.Raise(events.PublishHeld(repo, id, "the signing agent refused to sign", "2026-12-24 10:00:00"))
		}
		r.SettlePrefix(events.PublishPrefix, events.PublishReleased)
		if err := r.Flush(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(n.log, want, strings.HasPrefix) {
			t.Errorf("log %q, want %q", n.log, want)
		}
	}
	all := []string{"r-7", "try-again-2", "loose-again-2"}
	step([]string{
		"item bosun-publish-held-loose-again-2 repo= ",
		`item bosun-publish-held-r-7-o-r repo=o/r kind="event" title="the publish of r-7 is held since 2026-12-24 10:00:00 local time: the signing agent refused to sign; check`,
		"item bosun-publish-held-try-again-2-o-r repo=o/r ",
	}, all...)
	step(nil, all...)
	step(nil) // a refresh that did not get to them: their records still say it
	for i := range all {
		n.items[i].HoldOverdue = false
	}
	step([]string{
		"transition bosun-publish-held-loose-again-2 DONE ",
		`transition bosun-publish-held-r-7-o-r DONE "cleared: the publish is held for a signature no more`,
		"transition bosun-publish-held-try-again-2-o-r DONE ",
	})
	step(nil)
	n.items[0].HoldOverdue = true
	step([]string{"item bosun-publish-held-r-7-o-r-again-2 "}, "r-7")
	step(nil, "r-7")
	n.items[0].HoldOverdue = false
	step(nil, "r-7") // a Raise wins over a record that does not say it
	step([]string{"transition bosun-publish-held-r-7-o-r-again-2 DONE "})
}
