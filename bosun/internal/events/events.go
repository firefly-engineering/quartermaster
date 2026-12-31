// Package events writes bosun's events as records (ADR 0018, ADR 0021): what bosun met in a tick
// that only the developer can settle, such as a project's pass failing, a `max_in_review` hold, a
// failed triage dispatch, a project's triage stopped, a project's template missing, a publish held for the signing agent, a machine
// that does not answer, lacks what it declares or whose tokens are not renewed, an environment's base that could not be prepared, a ready issue stale-skipped, or GitHub's low rate-limit budget. Each is one record of kind `event`, with the
// project as its repo, or none when it belongs to no project, so `attention` lists it.
// docs/bosun.md specifies it.
//
// A project's template missing is the exception: while bosun has it prepared, the event asks nothing of the developer, and
// says why the project's work is late and how the preparation stands (ADR 0036).
//
// The passes report into a [Sink] as they run: [Sink.Raise] for a condition that holds, and
// [Sink.Clear] for one they checked and found gone. A pass reports nothing for a condition it
// could not check, and the item stays as it is. The [Recorder] collects the reports and, at the
// end of the tick, [Recorder.Flush] upserts each through the worklog's CLI once and closes it
// once clear; a re-raised event takes the next free `-again-<n>` id, found with `record`.
//
// Every read and write goes through the worklog's CLI (package worklog). The package reads
// neither the environment nor the cwd.
package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Kind is a kind of event. It is the middle of the item's id, `bosun-<kind>-<project>`, or its
// whole tail when the event belongs to no project, `bosun-<kind>`.
type Kind string

// The kinds of event.
const (
	Error  Kind = "error"  // a project's pass failed
	Hold   Kind = "hold"   // `max_in_review` held back the picks
	Triage Kind = "triage" // a triage dispatch failed
	Stalls Kind = "stalls" // a project's triage stopped: its agents keep stalling
	// Template is a project's work waiting for its environment, or another machine, to be prepared for it.
	Template Kind = "template"
	// Budget is the rate-limit budget of the default GitHub identity being below the floor: the passes that
	// use it are held for its projects. Another identity's kind is BudgetKind's.
	Budget Kind = "budget"
	// Refresh is the worklog's refresh failing at the start of the tick; it belongs to no project.
	Refresh Kind = "refresh"
	// RenewalGap is bosun's full ticks being too far apart to renew the tokens of runs on other machines in
	// time; it belongs to no project.
	RenewalGap Kind = "renewal-gap"
)

// QuotaKind is the kind of the event of a quota being ahead of pace (ADR 0024):
// `quota-<account>` or, for a pool, `quota-<account>-<pool>`, each part sanitised as [Project]
// does, so its record is `bosun-quota-<account>-<pool>`, with no repo. Each quota has its own
// event. The account's own kind, with an empty pool, is also the event ADR 0020 raised per
// account.
func QuotaKind(account, pool string) Kind {
	k := "quota-" + Project(account)
	if pool != "" {
		k += "-" + Project(pool)
	}
	return Kind(k)
}

// PreflightKind is the kind of the event of a sandboxed harness failing its preflight:
// `preflight-<harness>`, or `preflight-<harness>-in-<environment>` when it fails in a configured
// environment, sanitised as [Project] does, or in the default playpen by a project's isolation, with no repo.
func PreflightKind(environment, harness string) Kind {
	k := "preflight-" + Project(harness)
	switch environment {
	case "":
	case vocab.DefaultPlaypen: // its sign would make a `--`, which no id has, and without it is a name
		k += "-in-default-playpen"
	default:
		k += "-in-" + Project(environment)
	}
	return Kind(k)
}

// reviewPreflightPrefix starts the kind of the event of a harness that only a reviewer would be on. It is
// not PreflightKind's start, so no name of a harness or an environment makes one the other.
const reviewPreflightPrefix = "review-preflight-"

// ReviewPreflightKind is the kind of the event of harness failing the preflight of a reviewer in the
// default playpen, where no other run on it works: `review-preflight-<harness>`, sanitised as
// [Project] does, with no repo.
func ReviewPreflightKind(harness string) Kind { return Kind(reviewPreflightPrefix + Project(harness)) }

// The starts of the kinds of a machine's events, before its name sanitised as [Project] does, with no repo.
const (
	// MachineSilent is a machine that does not answer the worklog's refresh: `machine-silent-<name>`.
	MachineSilent = "machine-silent-"
	// MachinePreflight is one that lacks what the config declares of it: `machine-preflight-<name>`.
	MachinePreflight = "machine-preflight-"
	// MachineRenewal is one whose runs' tokens could not be renewed: `machine-renewal-<name>`.
	MachineRenewal = "machine-renewal-"
)

// PrepareBase starts the kind of the event of the base of an environment that could not be prepared, before the
// environment's name sanitised as [Project] does, with no repo: `prepare-base-<name>`.
const PrepareBase = "prepare-base-"

// BudgetAs starts the kind of the [Budget] event of an identity that is not the default one, before its name
// sanitised as [Project] does, with no repo: `budget-as-<name>`. With no `as`, an identity's event could take the
// id of a later occurrence of the default one's, `bosun-budget-again-2`.
const BudgetAs = "budget-as-"

// BudgetKind is the kind of the event of the rate-limit budget of the GitHub identity named identity, "" for the
// default one. Each identity has its own event.
func BudgetKind(identity string) Kind {
	if identity == "" {
		return Budget
	}
	return Kind(BudgetAs + Project(identity))
}

// stalePrefix starts the kind of the event of a ready issue that stays skipped.
const stalePrefix = "stale-"

// StaleKind is the kind of the event of the ready issue whose records have the id id being
// skipped for an unexpected reason for too long: `stale-<id>`, sanitised as [Project] does. Each
// issue has its own event.
func StaleKind(id string) Kind { return Kind(stalePrefix + Project(id)) }

// PublishPrefix starts the kind of the event of a run whose publish is held for too long.
const PublishPrefix = "publish-held-"

// PublishKind is the kind of the event of the publish of the run of record id being held for the signing
// agent for too long: `publish-held-<id>`, sanitised as [Project] does. Each run has its own event.
func PublishKind(id string) Kind { return Kind(PublishPrefix + Project(id)) }

// PublishReleased reports whether no record among open, the open ones, still says that its publish is held
// for too long and has event as its event of [PublishKind]. It is what [Recorder.SettlePrefix] takes for
// [PublishPrefix]. The record decides, and not that the tick saw no hold: a refresh leaves some runs
// alone, or fails before it asks for a signature.
func PublishReleased(open []worklog.Item, event worklog.Item) bool {
	return !slices.ContainsFunc(open, func(i worklog.Item) bool {
		return i.HoldOverdue && occurrence(event, PublishKind(i.ID), i.Repo) > 0
	})
}

// OpenStale is the kinds of the open events of [StaleKind] of project repo, among the open records
// items: what a pass that looked at repo clears when it raises them no more.
func OpenStale(items []worklog.Item, repo string) []Kind {
	var kinds []Kind
	for _, i := range items {
		rest, ok := strings.CutPrefix(i.ID, "bosun-")
		if !ok || i.Repo != repo || i.Kind != vocab.KindEvent || !strings.HasPrefix(rest, stalePrefix) {
			continue
		}
		rest, _, _ = strings.Cut(rest, again)
		if kind, ok := strings.CutSuffix(rest, "-"+Project(repo)); ok {
			kinds = append(kinds, Kind(kind))
		}
	}
	return kinds
}

// AwaitsRefresh reports whether a run of project repo, among the open records items, awaits the
// worklog's refresh, which publishes it or starts its next agent. Unless that refresh said so,
// nobody can tell that the run does not wait for its environment to be prepared, so its [Template]
// event is not cleared.
func AwaitsRefresh(items []worklog.Item, repo string) bool {
	return slices.ContainsFunc(items, func(i worklog.Item) bool {
		return i.Repo == repo && i.State == vocab.InProgress && i.Phase == vocab.PhaseAwaiting
	})
}

// Event is a condition that holds: for the project named by Repo, or for no project at all when
// Repo is empty, one event for the whole tick whose record has no repo.
type Event struct {
	Kind Kind
	Repo string // the project, owner/repo; "" when the event belongs to no project
	// Title is one line that states the event and what the developer can do about it. It is the
	// item's title, and an event whose title is the same as the open record's is not written again.
	Title string
	Wait  Wait // of a [Template] event: what waits for what
}

// Wait is what the title of a [Template] event says.
type Wait struct {
	For   vocab.Unprepared
	Items string // the issues and the records that wait, "" when the title names none
	// First is the refusal that asks the developer for more than to prepare For, as a harness whose program its guests
	// lack: For may be there already, and preparing it changes nothing. "" for any other.
	First string
}

// Sink is what a pass reports its events to. *Recorder is one; [Discard] is the one that keeps
// nothing.
type Sink interface {
	// Raise reports that the event holds. The first Raise of a kind and project in a tick is kept, with, of a
	// [Template] event, what each other one waits for.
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
	UpsertItem(ctx context.Context, it worklog.NewItem) (worklog.Item, error)
	Record(ctx context.Context, by worklog.RecordBy) (worklog.Item, bool, error)
	Transition(ctx context.Context, id, to, summary string) (worklog.Item, error)
}

type key struct {
	kind Kind
	repo string
}

// Recorder collects the events of one tick. It is not safe for concurrent use: the passes run one
// after the other.
type Recorder struct {
	out      io.Writer // where an event the note could not take goes; nil for nowhere
	raised   map[key]Event
	waits    []Wait // of the [Template] events raised, one for each thing waited for
	cleared  map[key]bool
	settled  []settling
	swept    []sweeping
	prefixed []prefixing
}

// settling is one [Recorder.Settle].
type settling struct {
	kind Kind
	gone func(open []worklog.Item, repo string) bool
}

// sweeping is one [Recorder.SettleAll].
type sweeping struct {
	prefix string
	except []string
}

// prefixing is one [Recorder.SettlePrefix].
type prefixing struct {
	prefix string
	gone   func(open []worklog.Item, event worklog.Item) bool
}

// New is a Recorder whose events go to out when the note cannot take them.
func New(out io.Writer) *Recorder {
	return &Recorder{out: out, raised: map[key]Event{}, cleared: map[key]bool{}}
}

// Raise implements [Sink]. A [TemplateMissing] of what the one kept is of adds what waits to it.
func (r *Recorder) Raise(e Event) {
	if e.Kind == Template {
		e = r.wait(e)
	}
	k := key{e.Kind, e.Repo}
	if was, ok := r.raised[k]; !ok || e.Kind == Template && e.Wait.For == was.Wait.For {
		r.raised[k] = e
	}
}

// wait keeps what e waits for, and gives e with all that was raised to wait for the same.
func (r *Recorder) wait(e Event) Event {
	i := slices.IndexFunc(r.waits, func(w Wait) bool { return w.For == e.Wait.For })
	if i < 0 {
		r.waits = append(r.waits, e.Wait)
		return e
	}
	was, first := r.waits[i], e.Wait.First
	e = TemplateMissing(was.For, was.Items, e.Wait.Items)
	e.Wait.First = cmp.Or(was.First, first)
	r.waits[i] = e.Wait
	return e
}

// Replace is a Raise that takes the place of an earlier one of its kind and project.
func (r *Recorder) Replace(e Event) { r.raised[key{e.Kind, e.Repo}] = e }

// Waits is what the [Template] events raised so far wait for, by project, each project's in the order raised. A
// project may wait for several things, of which its event names one.
func (r *Recorder) Waits() []Wait {
	out := slices.Clone(r.waits)
	slices.SortStableFunc(out, func(a, b Wait) int { return strings.Compare(a.For.Repo, b.For.Repo) })
	return out
}

// Empty reports whether nothing was raised, cleared or settled: Flush would do nothing.
func (r *Recorder) Empty() bool {
	return len(r.raised) == 0 && len(r.cleared) == 0 && len(r.settled) == 0 && len(r.swept) == 0 && len(r.prefixed) == 0
}

// Clear implements [Sink].
func (r *Recorder) Clear(kind Kind, repo string) { r.cleared[key{kind, repo}] = true }

// Settle clears, in [Recorder.Flush], each open event of kind for whose project gone holds, given
// the open records that Flush reads. It is for the projects that no pass visits, which only their
// open events name. A Raise of the same kind and project wins, as over a Clear.
func (r *Recorder) Settle(kind Kind, gone func(open []worklog.Item, repo string) bool) {
	r.settled = append(r.settled, settling{kind, gone})
}

// SettleAll clears, in [Recorder.Flush], each open event of no project whose kind is prefix and a name,
// but for the names of except, which nothing was learned about. It is for a check that sees every name
// at once: an event whose name the config no longer has goes too. A Raise of the same kind wins.
func (r *Recorder) SettleAll(prefix string, except ...string) {
	r.swept = append(r.swept, sweeping{prefix, except})
}

// SettlePrefix clears, in [Recorder.Flush], each open event whose kind starts with prefix and for which
// gone holds, given the open records that Flush reads and the event's own. It is for a kind with one
// event per record, whatever its project. A Raise of the same event wins.
func (r *Recorder) SettlePrefix(prefix string, gone func(open []worklog.Item, event worklog.Item) bool) {
	r.prefixed = append(r.prefixed, prefixing{prefix, gone})
}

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

// again joins an event's id to its occurrence number, from the second.
const again = "-again-"

// ID is the id of the record of kind for repo: `bosun-<kind>-<project>`, or `bosun-<kind>` when
// the event names no project. bosun never reopens an event's record (spec §4.3), so an event that
// holds again after it was cleared, whatever the day, takes the id of its n-th occurrence,
// `bosun-<kind>-<project>-again-<n>`, from the second (an id has no `--`, ADR 0021).
func ID(kind Kind, repo string, n int) string {
	id := "bosun-" + string(kind)
	if p := Project(repo); p != "" {
		id += "-" + p
	}
	if n > 1 {
		id += again + strconv.Itoa(n)
	}
	return id
}

// occurrence is which occurrence of the event kind for repo the record i is, 0 when it is none.
func occurrence(i worklog.Item, kind Kind, repo string) int {
	if i.Repo != repo || i.Kind != vocab.KindEvent {
		return 0
	}
	n := 0
	switch rest, ok := strings.CutPrefix(i.ID, ID(kind, repo, 1)); {
	case ok && rest == "":
		n = 1
	case ok && strings.HasPrefix(rest, again):
		n, _ = strconv.Atoi(rest[len(again):])
	}
	if n < 1 || ID(kind, repo, n) != i.ID {
		return 0
	}
	return n
}

// open is the occurrence of the event kind for repo that is open, with its number, which is the
// highest when several are; n is 0 when none is. day lists the open records only, whatever the
// day they were made.
func open(day worklog.Day, kind Kind, repo string) (n int, it worklog.Item) {
	for _, i := range day.Items {
		if m := occurrence(i, kind, repo); m > n {
			n, it = m, i
		}
	}
	return n, it
}

// Records reads one record; *worklog.Client is one.
type Records interface {
	Record(ctx context.Context, by worklog.RecordBy) (worklog.Item, bool, error)
}

// Occurrence is the number of the event kind for repo that a Raise this tick writes: the open
// one's, else that of the first with no record.
func Occurrence(ctx context.Context, notes Records, day worklog.Day, kind Kind, repo string) (int, error) {
	if n, _ := open(day, kind, repo); n > 0 {
		return n, nil
	}
	return next(ctx, notes, kind, repo)
}

// next is the number of the first occurrence of the event kind for repo that has no record, in
// any state: the one a re-raised event takes after its earlier ones were cleared.
func next(ctx context.Context, notes Records, kind Kind, repo string) (int, error) {
	for n := 1; ; n++ {
		_, ok, err := notes.Record(ctx, worklog.RecordBy{ID: ID(kind, repo, n)})
		if err != nil {
			return 0, err
		}
		if !ok {
			return n, nil
		}
	}
}

// Flush writes the collected events as records, in order of kind and project: a raised event is
// upserted as a record of kind `event` when none is open with its title, and the open record of
// a cleared one moves to `DONE`. A record that already says it is not written. A day with no
// journal, which reading the open records needs, takes none: the events go to out. A write that
// fails goes to out too, is joined into the error that Flush returns, and leaves the other
// events to be written.
func (r *Recorder) Flush(ctx context.Context, notes Notes) error {
	if r.Empty() {
		return nil
	}
	day, dayErr := notes.Day(ctx)
	r.settle(day) // nothing when the day could not be read: it has no records
	for _, s := range r.swept {
		for _, i := range day.Items {
			name, ok := strings.CutPrefix(i.ID, "bosun-"+s.prefix)
			if !ok || i.Repo != "" || i.Kind != vocab.KindEvent {
				continue
			}
			name, _, _ = strings.Cut(name, again)
			if !slices.ContainsFunc(s.except, func(e string) bool { return Project(e) == name }) {
				r.Clear(Kind(s.prefix+name), "")
			}
		}
	}
	keys := make([]key, 0, len(r.raised)+len(r.cleared))
	for k := range r.raised {
		keys = append(keys, k)
	}
	for k := range r.cleared {
		if _, ok := r.raised[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b key) int {
		return strings.Compare(string(a.kind)+" "+a.repo, string(b.kind)+" "+b.repo)
	})
	if dayErr != nil {
		for _, k := range keys {
			if e, ok := r.raised[k]; ok {
				r.say(ID(k.kind, k.repo, 1), e.Title)
			}
		}
		return fmt.Errorf("events: %w", dayErr)
	}
	var errs []error
	for _, i := range r.released(day) {
		if err := end(ctx, notes, i, Kind(strings.TrimPrefix(i.ID, "bosun-"))); err != nil {
			errs = append(errs, err)
		}
	}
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

// settle clears what each Settle says is gone, by the open records of day.
func (r *Recorder) settle(day worklog.Day) {
	for _, s := range r.settled {
		for _, i := range day.Items {
			if n, _ := open(day, s.kind, i.Repo); n > 0 && s.gone(day.Items, i.Repo) {
				r.Clear(s.kind, i.Repo)
			}
		}
	}
}

func (r *Recorder) write(ctx context.Context, notes Notes, day worklog.Day, e Event) error {
	n, it := open(day, e.Kind, e.Repo)
	switch {
	case n > 0 && it.Title == e.Title:
		return nil // the record already says it
	case n == 0:
		// None is open: bosun never reopens an event (spec §4.3), so the one that holds
		// again takes the next id nobody used, whatever the day the earlier ones closed.
		var err error
		if n, err = next(ctx, notes, e.Kind, e.Repo); err != nil {
			r.say(ID(e.Kind, e.Repo, 1), e.Title)
			return fmt.Errorf("events: ^%s: %w", ID(e.Kind, e.Repo, 1), err)
		}
	}
	id := ID(e.Kind, e.Repo, n)
	_, err := notes.UpsertItem(ctx, worklog.NewItem{ID: id, Repo: e.Repo, Kind: vocab.KindEvent, Title: e.Title})
	if err != nil {
		r.say(id, e.Title)
		return fmt.Errorf("events: ^%s: %w", id, err)
	}
	return nil
}

func (r *Recorder) close(ctx context.Context, notes Notes, day worklog.Day, k key) error {
	n, it := open(day, k.kind, k.repo)
	if n == 0 {
		return nil
	}
	return end(ctx, notes, it, k.kind)
}

// released is the open events that a [Recorder.SettlePrefix] clears and no Raise keeps, by id.
func (r *Recorder) released(day worklog.Day) []worklog.Item {
	raised := map[string]bool{} // the ids of the open events raised again
	for k := range r.raised {
		if n, it := open(day, k.kind, k.repo); n > 0 {
			raised[it.ID] = true
		}
	}
	var out []worklog.Item
	for _, i := range day.Items {
		if i.Kind == vocab.KindEvent && !raised[i.ID] && slices.ContainsFunc(r.prefixed, func(p prefixing) bool {
			return strings.HasPrefix(i.ID, "bosun-"+p.prefix) && p.gone(day.Items, i)
		}) {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(a, b worklog.Item) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// end moves the open event it, of kind, to DONE.
func end(ctx context.Context, notes Notes, it worklog.Item, kind Kind) error {
	if _, err := notes.Transition(ctx, it.ID, vocab.Done, summary(kind)); err != nil {
		return fmt.Errorf("events: ^%s stays open: %w", it.ID, err)
	}
	return nil
}

// summaries are the summaries of the items a tick closes, by kind.
var summaries = map[Kind]string{
	Error:      "cleared: the pass ran without failing",
	Hold:       "cleared: fewer items wait in review than max_in_review",
	Triage:     "cleared: no triage dispatch failed",
	Stalls:     "cleared: a later triage of the project did not stall",
	Budget:     budgetCleared,
	RenewalGap: "cleared: the full ticks are close enough, or no project has another machine",
	Template:   "cleared: the project's environment is prepared, or nothing waits on it",
}

const budgetCleared = "cleared: GitHub's rate-limit budget recovered, or no project uses it"

// summary is the summary of the item of kind that a tick closes.
func summary(kind Kind) string {
	if strings.HasPrefix(string(kind), BudgetAs) {
		return budgetCleared
	}
	if strings.HasPrefix(string(kind), "quota-") {
		return "cleared: the quota is back on pace"
	}
	if strings.HasPrefix(string(kind), "preflight-") {
		return "cleared: the preflight passes"
	}
	if strings.HasPrefix(string(kind), reviewPreflightPrefix) {
		return "cleared: the preflight passes, or no review needs it"
	}
	if strings.HasPrefix(string(kind), MachineSilent) {
		return "cleared: the machine answers, or nothing is kept of it"
	}
	if strings.HasPrefix(string(kind), MachinePreflight) {
		return "cleared: the machine has what the config declares, or is no longer in it"
	}
	if strings.HasPrefix(string(kind), MachineRenewal) {
		return "cleared: no run there has a token that is due"
	}
	if strings.HasPrefix(string(kind), PublishPrefix) {
		return "cleared: the publish is held for a signature no more, or not for longer than the worklog's [refresh] held_after"
	}
	if strings.HasPrefix(string(kind), PrepareBase) {
		return "cleared: the base is prepared, or no project needs it"
	}
	if strings.HasPrefix(string(kind), stalePrefix) {
		return "cleared: the issue is no longer skipped for that reason"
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

// PickFailed is the event of an implement pick of project repo failing, or waiting in backoff
// after a failure: only the first line of reason goes into the title.
func PickFailed(repo, reason string) Event {
	first, _, _ := strings.Cut(reason, "\n")
	if strings.TrimSpace(first) == "" {
		first = "a pick's dispatch failed"
	}
	return Event{Kind: Error, Repo: repo, Title: fmt.Sprintf("bosun's dispatch pass failed for %s: %s; backed off, fix the cause and start it by hand or drop its entry in backoff.json to retry sooner",
		repo, line(first, 160))}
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

// CandidateTriageFailed is the event of the triage pass's dispatch for ref, a triage candidate of
// project repo, failing with err.
func CandidateTriageFailed(repo, ref string, err error) Event {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return Event{Kind: Triage, Repo: repo, Title: fmt.Sprintf("bosun could not dispatch the triage of %s: %s; triage it yourself, or fix the cause and the next tick retries",
		ref, line(first, 160))}
}

// TemplateMissing is the event of the work of project u.Repo, a dispatch or the rework, response or rebase of a
// run, waiting for u to be prepared for it, by the developer unless BeingPrepared takes its place. Its title names
// the issues and records of items, and holds u's command, by which vocab.UnpreparedIn tells u again, as do those of the two below.
func TemplateMissing(u vocab.Unprepared, items ...string) Event {
	w := Wait{For: u, Items: strings.Join(slices.DeleteFunc(items, func(i string) bool { return i == "" }), ", ")}
	kind, name := u.Subject()
	return waiting(w, fmt.Sprintf("%s %s is not prepared for it; run `%s`, the next tick retries", kind, name, u.Command()))
}

// waiting is the [Template] event of w, for the reason why.
func waiting(w Wait, why string) Event {
	return Event{Kind: Template, Repo: w.For.Repo, Title: waits(w.For.Repo) + named(w.Items) + ": " + why, Wait: w}
}

func waits(repo string) string { return "work in " + repo + " waits" }

func named(items string) string {
	if items == "" {
		return ""
	}
	return " (" + items + ")"
}

// BeingPrepared is TemplateMissing once the tick's upkeep sees to it: how says how that stands.
func BeingPrepared(w Wait, how string) Event {
	kind, name := w.For.Subject()
	return waiting(w, fmt.Sprintf("%s %s is not prepared for it, %s; nothing to do, or run `%s` yourself", kind, name, line(how, 200), w.For.Command()))
}

// PreparationFailed is the event of the upkeep failing to prepare i, which w waits for, or, for a base, of its
// environment and no project. It holds until a preparation succeeds, or another image is wanted.
func PreparationFailed(i vocab.Image, w Wait) Event {
	if i.Repo == "" {
		return Event{Kind: Kind(PrepareBase + Project(i.Environment)), Title: failed(i, i.Command())}
	}
	return waiting(w, failed(i, i.Command()))
}

func failed(i vocab.Image, command string) string {
	first, _, _ := strings.Cut(i.Failed, "\n")
	return fmt.Sprintf("bosun could not prepare %s: %s; tried again after %s, fix the cause, or run `%s` to try sooner",
		i.What(), line(first, 160), i.Retry.UTC().Format("2006-01-02 15:04 UTC"), command)
}

// BaseFailed is PreparationFailed of base, which the template that w waits for is made from. Its command is the
// template's, which makes the base too, and by which vocab.UnpreparedIn tells w.For again.
func BaseFailed(base vocab.Image, w Wait) Event { return waiting(w, failed(base, w.For.Command())) }

// FirstDo is what refusal, the worklog's of work whose environment is not prepared, says is missing and must be done,
// when that is more than to prepare it (Wait.First), else "".
func FirstDo(refusal string) string {
	_, why, ok := strings.Cut(refusal, vocab.EnvironmentNotReady+": ")
	why, _, _ = strings.Cut(why, "\n")
	if !ok || !vocab.AsksFirst(why) {
		return ""
	}
	return strings.TrimSuffix(why, ", which takes minutes")
}

// Unequipped is TemplateMissing of w, whose image is there and will not do: its title is w.First.
func Unequipped(w Wait) Event { return waiting(w, strings.Join(strings.Fields(w.First), " ")) }

// Standing is the [Template] events that are open in day and of which this tick learned nothing: neither raised nor
// cleared. Their work was held back for another reason before its image was asked for, and waits still.
func (r *Recorder) Standing(day worklog.Day) []Wait {
	r.settle(day)
	var out []Wait
	for _, i := range day.Items {
		k := key{Template, i.Repo}
		if n, it := open(day, Template, i.Repo); n == 0 || it.ID != i.ID || r.cleared[k] {
			continue
		}
		if _, ok := r.raised[k]; ok {
			continue
		}
		if u, ok := vocab.UnpreparedIn(i.Title); ok {
			w := Wait{For: u}
			if rest, ok := strings.CutPrefix(i.Title, waits(i.Repo)+" ("); ok {
				w.Items, _, _ = strings.Cut(rest, "): ")
			}
			if vocab.AsksFirst(i.Title) {
				_, w.First, _ = strings.Cut(i.Title, ": ")
			}
			out = append(out, w)
		}
	}
	return out
}

// WaitsFor is what the open [Template] event of project repo among items, the open records, says must be
// prepared; ok is false when none is open or it does not say.
func WaitsFor(items []worklog.Item, repo string) (u vocab.Unprepared, ok bool) {
	n, it := open(worklog.Day{Items: items}, Template, repo)
	if n == 0 {
		return u, false
	}
	return vocab.UnpreparedIn(it.Title)
}

// TriageStopped is the event of project repo's triage being stopped after n triages in a row ended
// stalled with no comment on their issue.
func TriageStopped(repo string, n int) Event {
	return Event{Kind: Stalls, Repo: repo, Title: fmt.Sprintf("bosun stopped triaging %s, %d triages in a row stalled with no comment; see what their agents say, then close this to try one again",
		repo, n)}
}

// BudgetLow is the event of the passes being held for the rate-limit budget of the GitHub identity named
// identity, "" for the default one: low says which resources are below the floor, with what is left and when
// each resets. shared says that the tick's projects use another identity too, which this one does not hold. It
// belongs to no project: its record has no repo, and each identity has one for the whole tick.
func BudgetLow(identity string, shared bool, low string) Event {
	whose := ""
	switch {
	case identity != "":
		whose = " for the projects of identity " + line(identity, 60)
	case shared:
		whose = " for the projects of the default identity"
	}
	return Event{Kind: BudgetKind(identity), Title: fmt.Sprintf("bosun holds its GitHub passes%s, the rate-limit budget is low (%s); nothing to do, the first tick after the reset resumes",
		whose, line(low, 160))}
}

// RefreshFailed is the event of the tick's refresh of the note failing with err. It belongs to no
// project: its record has no repo.
func RefreshFailed(err error) Event {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return Event{Kind: Refresh, Title: fmt.Sprintf("bosun could not refresh the note: %s; merged work, finished tabs and slots stay as they were, fix the cause, the next tick retries",
		line(first, 160))}
}

// PreflightFailed is the event of harness failing its preflight in environment, "" for its own
// sandbox key's, with the lines failures. It belongs to no project: its record has no repo.
func PreflightFailed(environment, harness string, failures []string) Event {
	name := harness
	if environment != "" {
		name += " in environment " + environment
	}
	return Event{Kind: PreflightKind(environment, harness), Title: fmt.Sprintf("bosun holds dispatches to harness %s, its preflight fails: %s; fix it, the next tick checks again",
		line(name, 60), lacks(harness, failures))}
}

// MachineUnanswered is the event of machine not answering the worklog's refresh, for reason. It belongs to
// no project: its record has no repo.
func MachineUnanswered(machine, reason string) Event {
	return Event{Kind: Kind(MachineSilent + Project(machine)), Title: fmt.Sprintf("machine %s does not answer: %s; its records stay as they were and it takes no work, bring it back, the next tick asks again",
		line(machine, 60), line(reason, 160))}
}

// MachinePreflightFailed is the event of machine lacking what the config says it has, with the lines
// failures. It belongs to no project: its record has no repo.
func MachinePreflightFailed(machine string, failures []string) Event {
	return Event{Kind: Kind(MachinePreflight + Project(machine)), Title: fmt.Sprintf("machine %s fails its preflight: %s; work that needs it goes to another machine or waits, fix it, the next tick checks again",
		line(machine, 60), line(strings.Join(failures, "; "), 200))}
}

// MachineRenewalFailed is the event of the tokens of item's run on machine not being renewed, for reason. It
// belongs to no project: its record has no repo.
func MachineRenewalFailed(machine, item, reason string) Event {
	return Event{Kind: Kind(MachineRenewal + Project(machine)), Title: fmt.Sprintf("the tokens of %s on machine %s are not renewed: %s; its agent stops once they expire, fix it, the next tick tries again",
		line(item, 60), line(machine, 60), line(reason, 160))}
}

// RenewalTooSlow is the event of full ticks coming gap apart, by the config, where they must be less than limit
// apart for the tokens of runs on other machines, which project repo may have. It belongs to no project: its record has no repo.
func RenewalTooSlow(gap, limit time.Duration, repo string) Event {
	return Event{Kind: RenewalGap, Title: fmt.Sprintf("bosun's full ticks are %s apart and runs of %s may go to another machine, where their tokens can expire between two; set [pace] idle and probe, added up, or the timer's interval with no [pace], under %s",
		gap, line(repo, 60), limit)}
}

// ReviewPreflightFailed is the event of harness failing, with the lines failures, the preflight of a
// reviewer in the default playpen alone, which holds no dispatch. It belongs to no project: its
// record has no repo.
func ReviewPreflightFailed(harness string, failures []string) Event {
	return Event{Kind: ReviewPreflightKind(harness), Title: fmt.Sprintf("the review of a vm's or container's run on harness %s could not start in the default playpen, its preflight fails: %s; no dispatch is held; fix it, the next tick checks again",
		line(harness, 60), lacks(harness, failures))}
}

// lacks is the lines of harness's failing preflight as one, each without the harness's name.
func lacks(harness string, failures []string) string {
	why := make([]string, len(failures))
	for i, f := range failures {
		why[i] = strings.TrimPrefix(f, "harness "+harness+": ")
	}
	return line(strings.Join(why, "; "), 200)
}

// Stale is the event of the ready issue ref of project repo, whose records have the id id, being
// skipped since since for reason.
func Stale(repo, id, ref, reason string, since time.Time) Event {
	return Event{Kind: StaleKind(id), Repo: repo, Title: fmt.Sprintf("bosun has skipped %s since %s: %s; fix the cause, or start the issue yourself",
		ref, since.UTC().Format("2006-01-02 15:04 UTC"), line(reason, 160))}
}

// PublishHeld is the event of the publish of the run of record id, of project repo, being held for the
// signing agent since since, the worklog's local time as its dashboards show it, for why. The title changes only with why: a hold is one event, however many
// ticks try again.
func PublishHeld(repo, id, why, since string) Event {
	return Event{Kind: PublishKind(id), Repo: repo, Title: fmt.Sprintf("the publish of %s is held since %s local time: %s; check that the agent runs, is unlocked and does not wait for your approval, the next tick tries again",
		line(id, 60), since, line(why, 160))}
}

// QuotaOver is the event of a quota, an account and its pool ("" for none), being ahead of pace:
// why says which windows, with what is used and when each resets. It belongs to no project: its
// record has no repo, `bosun-quota-<account>` or `bosun-quota-<account>-<pool>`. Channels on the
// quota are passed over, and a tier is held only while none of its channels has headroom;
// running agents and what the developer starts by hand are not held.
func QuotaOver(account, pool, why string) Event {
	name := account
	if pool != "" {
		name += " (" + pool + ")"
	}
	return Event{Kind: QuotaKind(account, pool), Title: fmt.Sprintf("bosun passes over the %s quota, it is ahead of pace (%s); a tier is held only while none of its channels has headroom, running agents go on",
		line(name, 60), line(why, 160))}
}
