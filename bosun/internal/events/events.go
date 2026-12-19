// Package events writes bosun's events into the day's note (ADR 0018): what bosun met in a tick
// that only the developer can settle, such as a project's pass failing, a `max_in_review` hold or
// a triage dispatch that failed. Each is one item of *Decisions for you* in the project's section,
// or, when it belongs to no project, of the note's `## Bosun` section, so `attention` lists it.
// docs/bosun.md specifies it.
//
// The passes report into a [Sink] as they run: [Sink.Raise] for a condition that holds, [Sink.Clear]
// for one they checked and found gone. A pass reports nothing for a condition it could not
// check, and the item stays as it is. The [Recorder] collects the reports and, at the end of the
// tick, [Recorder.Flush] writes them through the worklog's CLI, once.
//
// Every note read and write goes through the worklog's CLI (package worklog). The package reads
// neither the environment nor the cwd.
package events

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
)

// Kind is a kind of event. It is the middle of the item's id, `bosun-<kind>-<project>`, or its
// whole tail when the event belongs to no project, `bosun-<kind>`.
type Kind string

// The kinds of event.
const (
	Error  Kind = "error"  // a project's pass failed
	Hold   Kind = "hold"   // `max_in_review` held back the picks
	Triage Kind = "triage" // a triage dispatch failed
	Budget Kind = "budget" // GitHub's rate-limit budget is below the floor: the passes that use it are held
	// Refresh is the worklog's refresh failing at the start of the tick; it belongs to no project.
	Refresh Kind = "refresh"
)

// QuotaKind is the kind of the event of account being ahead of pace (ADR 0020): `quota-<account>`,
// the account sanitised as [Project] does, so its item is `bosun-quota-<account>` in the note's
// `## Bosun` section. Each account has its own event.
func QuotaKind(account string) Kind { return Kind("quota-" + Project(account)) }

// Event is a condition that holds: for the project named by Repo, or for no project at all when
// Repo is empty, one event for the whole tick whose item belongs to the note's `## Bosun` section.
type Event struct {
	Kind Kind
	Repo string // the project, owner/repo; "" when the event belongs to no project
	// Title is one line that states the event and what the developer can do about it. It is the
	// item's title, and an event whose title is the same as the note's is not written again.
	Title string
}

// Sink is what a pass reports its events to. *Recorder is one; [Discard] is the one that keeps
// nothing.
type Sink interface {
	// Raise reports that the event holds. The first Raise of a kind and project in a tick is kept.
	Raise(Event)
	// Clear reports that the pass checked kind for repo and found it clear. A Raise of the same
	// kind and project in the same tick wins, whichever came first.
	Clear(kind Kind, repo string)
}

type discard struct{}

func (discard) Raise(Event)        {}
func (discard) Clear(Kind, string) {}

// Discard is a [Sink] that keeps nothing, for a pass that has no note to write to.
var Discard Sink = discard{}

// Notes is the worklog's CLI as the recorder uses it; *worklog.Client is one.
type Notes interface {
	Day(ctx context.Context) (worklog.Day, error)
	UpsertItem(ctx context.Context, it worklog.NewItem) error
	Transition(ctx context.Context, id, to, summary string) error
}

type key struct {
	kind Kind
	repo string
}

// Recorder collects the events of one tick. It is not safe for concurrent use: the passes run one
// after the other.
type Recorder struct {
	out     io.Writer // where an event the note could not take goes; nil for nowhere
	raised  map[key]Event
	cleared map[key]bool
}

// New is a Recorder whose events go to out when the note cannot take them.
func New(out io.Writer) *Recorder {
	return &Recorder{out: out, raised: map[key]Event{}, cleared: map[key]bool{}}
}

// Raise implements [Sink].
func (r *Recorder) Raise(e Event) {
	k := key{e.Kind, e.Repo}
	if _, ok := r.raised[k]; !ok {
		r.raised[k] = e
	}
}

// Empty reports whether nothing was raised or cleared: Flush would do nothing.
func (r *Recorder) Empty() bool { return len(r.raised) == 0 && len(r.cleared) == 0 }

// Clear implements [Sink].
func (r *Recorder) Clear(kind Kind, repo string) { r.cleared[key{kind, repo}] = true }

// Project is the part of an item id that names repo (owner/repo): lowercased, with every rune
// outside `a-z0-9` replaced by `-`, so `Firefly-Engineering/quartermaster` is
// `firefly-engineering-quartermaster`, which is a valid item id (spec §4.1). Two projects whose
// names differ only where a `-`, `.`, `_` or `/` falls give the same part, and so share their
// events; one bosun config with such a pair is not supported.
func Project(repo string) string {
	return strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			return c
		case c >= 'A' && c <= 'Z':
			return unicode.ToLower(c)
		}
		return '-'
	}, repo)
}

// ID is the id of the item of kind for repo: `bosun-<kind>-<project>`, or `bosun-<kind>` when
// the event names no project. A `DONE` item is never reopened (spec §4.3), so an event that
// holds again after it was closed, in the same day's note, takes the id of its n-th occurrence,
// `bosun-<kind>-<project>--<n>`, from the second.
func ID(kind Kind, repo string, n int) string {
	id := "bosun-" + string(kind)
	if p := Project(repo); p != "" {
		id += "-" + p
	}
	if n > 1 {
		id += "--" + strconv.Itoa(n)
	}
	return id
}

// latest is the highest occurrence of the event kind for repo that the day has, and its item;
// n is 0 when the day has none.
func latest(day worklog.Day, kind Kind, repo string) (n int, it worklog.Item) {
	byID := map[string]worklog.Item{}
	for _, i := range day.Items {
		if i.Repo == repo {
			byID[i.ID] = i
		}
	}
	for m := 1; ; m++ {
		i, ok := byID[ID(kind, repo, m)]
		if !ok {
			return n, it
		}
		n, it = m, i
	}
}

// Flush writes the collected events into the day's note, in order of kind and project: a raised
// event of a project is upserted into *Decisions for you*, and one that belongs to no project
// into the note's `## Bosun` section, when the note lacks it or has another title, and an
// open item of a cleared one moves to `DONE`. A note that already says it is not written. A day
// with no note takes none: the events go to out. A write that fails goes to out too, is joined
// into the error that Flush returns, and leaves the other events to be written.
func (r *Recorder) Flush(ctx context.Context, notes Notes) error {
	keys := make([]key, 0, len(r.raised)+len(r.cleared))
	for k := range r.raised {
		keys = append(keys, k)
	}
	for k := range r.cleared {
		if _, ok := r.raised[k]; !ok {
			keys = append(keys, k)
		}
	}
	if r.Empty() {
		return nil
	}
	slices.SortFunc(keys, func(a, b key) int {
		return strings.Compare(string(a.kind)+" "+a.repo, string(b.kind)+" "+b.repo)
	})
	day, err := notes.Day(ctx)
	if err != nil {
		for _, k := range keys {
			if e, ok := r.raised[k]; ok {
				r.say(ID(k.kind, k.repo, 1), e.Title)
			}
		}
		if errors.Is(err, worklog.ErrNoNote) {
			return nil // nothing opened today: the note takes no event
		}
		return fmt.Errorf("events: %w", err)
	}
	var errs []error
	for _, k := range keys {
		var err error
		if e, ok := r.raised[k]; ok {
			err = r.write(ctx, notes, day, e)
		} else {
			err = r.close(ctx, notes, day, k)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Recorder) write(ctx context.Context, notes Notes, day worklog.Day, e Event) error {
	n, it := latest(day, e.Kind, e.Repo)
	// Where the event lives: the Decisions bucket of its project's section or, when it names no
	// project, the note's `## Bosun` section, which day_read reports as the item's bucket and
	// an upsert takes as neither repo nor bucket (spec §4.1).
	home, bucket := worklog.Decisions, worklog.Decisions
	if e.Repo == "" {
		home, bucket = worklog.Bosun, ""
	}
	if n > 0 && !worklog.Terminal(it.State) {
		if it.Bucket == home && day.Titles[it.ID] == e.Title {
			return nil // the note already says it
		}
	} else {
		n++ // none yet, or the last one is closed: a new item
	}
	id := ID(e.Kind, e.Repo, n)
	err := notes.UpsertItem(ctx, worklog.NewItem{ID: id, Repo: e.Repo, Bucket: bucket, Title: e.Title})
	if err != nil {
		r.say(id, e.Title)
		return fmt.Errorf("events: ^%s: %w", id, err)
	}
	return nil
}

func (r *Recorder) close(ctx context.Context, notes Notes, day worklog.Day, k key) error {
	n, it := latest(day, k.kind, k.repo)
	if n == 0 || worklog.Terminal(it.State) {
		return nil
	}
	if err := notes.Transition(ctx, it.ID, "DONE", summary(k.kind)); err != nil {
		return fmt.Errorf("events: ^%s stays open: %w", it.ID, err)
	}
	return nil
}

// summaries are the summaries of the items a tick closes, by kind.
var summaries = map[Kind]string{
	Error:  "cleared: the pass ran without failing",
	Hold:   "cleared: fewer items wait in review than max_in_review",
	Triage: "cleared: no triage dispatch failed",
	Budget: "cleared: GitHub's rate-limit budget recovered",
}

// summary is the summary of the item of kind that a tick closes.
func summary(kind Kind) string {
	if strings.HasPrefix(string(kind), "quota-") {
		return "cleared: the account is back on pace"
	}
	return summaries[kind]
}

// say writes the line of an event the note could not take.
func (r *Recorder) say(id, title string) {
	if r.out != nil {
		_, _ = fmt.Fprintf(r.out, "bosun: event ^%s: %s\n", id, title)
	}
}

// line is s as one line of an item title: whitespace collapsed, cut to n runes with `…`, and
// without the ` — ` that separates a title from the rest of an item's line (spec §4.1).
func line(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, " — ", " - ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}

// PassFailed is the event of project repo's pass named pass failing with err: only the first
// line of the error goes into the title.
func PassFailed(pass, repo string, err error) Event {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return Event{Kind: Error, Repo: repo, Title: fmt.Sprintf("bosun's %s pass failed for %s: %s; fix the cause, the next tick retries",
		pass, repo, line(first, 160))}
}

// Held is the event of the picks being held back: waiting items IN_REVIEW in repo, and in all
// `total` of the projects that bosun dispatches in, against a limit of max_in_review.
func Held(repo string, waiting, total, limit int) Event {
	return Event{Kind: Hold, Repo: repo, Title: fmt.Sprintf("bosun holds new picks: %d IN_REVIEW item(s) wait on you (%d in %s), max_in_review is %d; review or merge the open PRs",
		total, waiting, repo, limit)}
}

// TriageFailed is the event of the triage dispatch for ref, placed in project repo, failing with
// err.
func TriageFailed(repo, ref string, err error) Event {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return Event{Kind: Triage, Repo: repo, Title: fmt.Sprintf("bosun could not dispatch the triage of %s: %s; label the issue with its repo yourself, or fix the cause and the next tick retries",
		ref, line(first, 160))}
}

// BudgetLow is the event of the passes being held for GitHub's rate-limit budget: low says which
// resources are below the floor, with what is left and when each resets. It belongs to no
// project: its item is one of the note's `## Bosun` section, one for the whole tick.
func BudgetLow(low string) Event {
	return Event{Kind: Budget, Title: fmt.Sprintf("bosun holds its GitHub passes, the rate-limit budget is low (%s); nothing to do, the first tick after the reset resumes",
		line(low, 160))}
}

// RefreshFailed is the event of the tick's refresh of the note failing with err. It belongs to no
// project: its item is one of the note's `## Bosun` section.
func RefreshFailed(err error) Event {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return Event{Kind: Refresh, Title: fmt.Sprintf("bosun could not refresh the note: %s; merged work, finished tabs and slots stay as they were, fix the cause, the next tick retries",
		line(first, 160))}
}

// QuotaOver is the event of account being ahead of its quota's pace: why says which windows,
// with what is used and when each resets. It belongs to no project: its item is one of the
// note's `## Bosun` section, `bosun-quota-<account>`. Picks and unblocks of tiers that route to
// the account are held; running agents and what the developer starts by hand are not.
func QuotaOver(account, why string) Event {
	return Event{Kind: QuotaKind(account), Title: fmt.Sprintf("bosun holds picks for the %s account, its quota is ahead of pace (%s); running agents go on, picks resume once it is back on pace",
		line(account, 40), line(why, 160))}
}
