// Package viewmodel is the dashboard as data, with nothing of Obsidian's formats (ADR 0031,
// spec §4.6): one pure function, [Of], turns the records, the day and the pulse's inputs into
// sections, their rows and the actions each row offers, over record's predicates. It alone
// decides where a record shows. A surface (Obsidian's files, the `attention` tool, `worklog
// dash`) shows what it says and invokes the actions, so nothing here knows how any of them draws.
// Obsidian's formulas are a second copy of these rules, which cannot be generated: the package
// dashboard takes its names from here.
//
// File roles: action.go defines the verbs, which need a text or a confirmation, and
// [Action.Command], the one place an action becomes a `worklog` command line (Obsidian's links
// take their part of it, Verb.Item, [ProfileItem] or [ViewItem]); rules.go holds Rank, Deep, Waiting, Queued and AboveMinimum;
// profile.go holds what bosun works on, the developer's choice, as a surface shows and offers it; view.go
// holds the view filter, whose projects' records the views show;
// question.go holds what a refused run asks, by its gate, whose words the `ask` formula takes;
// pulse.go holds Count and Verdict.
package viewmodel

import (
	"cmp"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The sections, by name.
const (
	SectionWaiting    = "Waiting on you"
	SectionNext       = "Next"
	SectionQuick      = "Quick feedback"
	SectionDesign     = "Design session"
	SectionInProgress = "In progress"
	SectionInReview   = "In review"
	SectionQueue      = "Agent queue"
	SectionBacklog    = "Backlog"
)

// The sections of a day, named as those of its note.
const (
	SectionLanded = note.LandedSection
	SectionOpened = note.OpenedSection
	SectionMoving = note.MovingSection
)

// PageSections are the sections that are of no day, in the dashboard's order.
var PageSections = []string{SectionWaiting, SectionNext, SectionQuick, SectionDesign, SectionInProgress, SectionInReview, SectionQueue, SectionBacklog}

// In is what the view is made from.
type In struct {
	// Records are the open ones and those closed on Day, or more: a section takes what is its own.
	// Rows keep their order.
	Records  []*record.Record
	Inactive []string // the projects switched off (Projects.md), whose records are in no section
	Profile  string   // the profile chosen (Projects.md), "" for none
	// ProfileUnread is that Projects.md could not be read for Profile, which then says nothing.
	ProfileUnread bool
	View          string // the view filter chosen (Projects.md), "" for none, which shows every project
	ViewUnread    bool   // that Projects.md could not be read for View, which then hides nothing
	Day           string // YYYY-MM-DD, the day of Landed, Opened and Moving; "" leaves them empty
	Pulse         Pulse  // all but its Counts, which are the records', and its Off, which is Profile's
	Config        config.Config
}

// Model is the dashboard.
type Model struct {
	Pulse    Pulse
	Profile  Profile
	View     View
	Sections []Section // every one, an empty one too: PageSections, then the day's
	// Waits is every row with a Why, whatever its section, once each: what a surface with no
	// sections lists. It is more than *Waiting on you*, whose rows Pulse.OnYou counts: that section
	// has only what an agent or a publish waits for, and Waits the decisions, triages, manual
	// actions, rituals and events too. The count also has the projects switched off, and a ticked
	// manual action that asks, which Waits leaves out. The view filter takes nothing from it.
	Waits []Row
}

// Section is a named list of rows.
type Section struct {
	Name   string
	ByRepo bool // its rows are grouped by Repo, and sorted by it
	Rows   []Row
}

// Section is the section called name, empty when there is none.
func (m Model) Section(name string) Section {
	if i := slices.IndexFunc(m.Sections, func(s Section) bool { return s.Name == name }); i >= 0 {
		return m.Sections[i]
	}
	return Section{Name: name}
}

// Why is what a record waits on the developer for.
type Why string

// The reasons beside the kinds of WaitingKinds, each of which is one by its own name.
const (
	WhyRefused  Why = "publish refused" // at a gate nothing passes
	WhyToReview Why = "review before publishing"
	WhyQuestion     = Why(record.PhaseQuestion)
	WhyStuck        = Why(record.PhaseStuck)
	WhyExited       = Why(record.PhaseExited)
	WhyStalled      = Why(record.PhaseStalled) // it stopped, or left a report that fails a check
	WhyHeld     Why = "publish held"           // for the signing agent, for too long
	WhyBlocked  Why = "blocked"                // its agent waits at a prompt
)

// Row is a record as every section shows it.
type Row struct {
	ID           string
	State        note.State
	Kind         record.Kind
	Title        string
	Repo         string
	Ref          string // the issue, "" for none
	Batch        string
	Stage        record.Stage
	Tier         string
	Route        string
	Summary      string
	PR           string // its URL or `owner/repo#N`
	Links        []string
	Model        string
	AboveMinimum bool // Model ranks above what the tier needs
	Next         int  // the developer's rank, 0 for none
	Pane         string
	// PaneMachine is the machine Pane is on and Machine the one the run's checkout is on, each "" when it
	// is this one.
	PaneMachine, Machine string
	// Since is when it started to wait on the developer (record.SinceLayout), "" when it does not,
	// or waits since before that was kept.
	Since string
	// Held is why the run's publish is held for the signing agent, in plain words, and HeldSince
	// (record.SinceLayout) since when; "" when it is not, as for a run an agent is at work on.
	Held, HeldSince string

	Ritual   string // the ritual's name (record.RitualName), "" unless it is one
	Why      Why    // "" when it does not wait on the developer
	Reason   string // the summary without the words that say Why
	Question string // what a stopped run asks, "" unless its record keeps its refusal; Ask is then the same
	Ask      string // what *Waiting on you* asks, "" for a row it does not have
	WaitsFor string // what a day says it waits for, "" when it does not wait on the developer
	Actions  []Action
}

// What a row of *Waiting on you* asks beside its summary.
const (
	// AskBlocked is the ask when only its pane says it waits.
	AskBlocked = "its agent waits at a prompt"
	// A stopped run's choices, before the summary, where the record does not keep what its question
	// is made of (Row.Question).
	AskSendBack = "Send it back"
	AskReview   = "Review it before it is published, or send it back"
	// A publish held for too long, around why (Row.Held).
	AskHeld     = "Its publish is held: "
	AskHeldDoes = ". Check that the signing agent runs, is unlocked and does not wait for you to approve it. Each refresh tries again, and once the commits are signed this goes away."
)

// Of is the dashboard of in. It reads the records alone and changes none.
func Of(in In) Model {
	m := Model{Pulse: in.Pulse, Profile: ProfileOf(in.Config, in.Profile), View: ViewOf(in.Config, in.View)}
	if in.ProfileUnread {
		m.Profile = unreadProfile(in.Config)
	}
	if in.ViewUnread {
		m.View = ViewOf(in.Config, vocab.ProfileNone)
		m.View.Unread = true
	}
	m.Pulse.Counts, m.Pulse.Off = Count(in.Records), m.Profile.Off()

	type shown struct {
		r   *record.Record
		row Row
	}
	var all, viewed []shown // of the projects not switched off, and those of them the view filter lets through
	for _, r := range in.Records {
		if r.Repo != "" && slices.Contains(in.Inactive, r.Repo) {
			continue
		}
		s := shown{r, row(r, in.Config)}
		all = append(all, s)
		if s.row.Why != "" {
			m.Waits = append(m.Waits, s.row)
		}
		if m.View.Has(r.Repo) {
			viewed = append(viewed, s)
		} else if s.row.Why != "" {
			m.View.Hidden++
		}
	}
	from := viewed
	section := func(name string, byRepo bool, has func(*record.Record) bool) {
		s := Section{Name: name, ByRepo: byRepo}
		for _, x := range from {
			if has(x.r) {
				s.Rows = append(s.Rows, x.row)
			}
		}
		if byRepo {
			slices.SortStableFunc(s.Rows, func(a, b Row) int { return cmp.Compare(a.Repo, b.Repo) })
		}
		m.Sections = append(m.Sections, s)
	}
	inState := func(st note.State) func(*record.Record) bool {
		return func(r *record.Record) bool { return r.State == st }
	}
	onDay := func(date string, r *record.Record) bool {
		return in.Day != "" && date == in.Day && r.Kind != record.KindEvent
	}

	section(SectionWaiting, false, (*record.Record).WaitsOnDeveloper)
	m.Sections = append(m.Sections, Section{Name: SectionNext})
	next := &m.Sections[len(m.Sections)-1]
	ranked := slices.DeleteFunc(slices.Clone(viewed), func(x shown) bool { return Rank(*x.r) == NotRanked })
	slices.SortStableFunc(ranked, func(a, b shown) int {
		return cmp.Or(cmp.Compare(Rank(*a.r), Rank(*b.r)), comparePins(a.r.Next, b.r.Next))
	})
	for _, x := range ranked[:min(len(ranked), NextLimit)] {
		next.Rows = append(next.Rows, x.row)
	}
	section(SectionQuick, false, func(r *record.Record) bool { return Waiting(r) && !Deep(r.Tier, r.Phase) })
	section(SectionDesign, false, func(r *record.Record) bool { return Waiting(r) && Deep(r.Tier, r.Phase) })
	section(SectionInProgress, false, inState(note.InProgress))
	section(SectionInReview, false, inState(note.InReview))
	section(SectionQueue, false, Queued)
	section(SectionBacklog, true, (*record.Record).Open)

	from = all // the journal's views are not filtered
	section(SectionLanded, true, func(r *record.Record) bool { return onDay(r.Closed, r) && !r.Open() })
	section(SectionOpened, true, func(r *record.Record) bool { return onDay(r.Created, r) })
	// A manual action ticked in Obsidian is finished, whatever its state says (spec §4.4).
	section(SectionMoving, true, func(r *record.Record) bool { return onDay(r.Changed, r) && r.Open() && !r.Done })
	return m
}

// comparePins orders two `next` ranks, an unranked one, 0, last.
func comparePins(a, b int) int {
	if (a == 0) != (b == 0) {
		return cmp.Compare(b, a)
	}
	return cmp.Compare(a, b)
}

func row(r *record.Record, cfg config.Config) Row {
	ref := ""
	if r.Ref != (tracker.Ref{}) {
		ref = r.Ref.String()
	}
	ritual, _ := r.RitualName()
	out := Row{
		ID: r.ID, State: r.State, Kind: r.Kind, Title: r.Title, Repo: r.Repo, Ref: ref, Batch: r.Batch,
		Stage: r.Stage, Tier: r.Tier, Route: r.Route, Summary: r.Summary, PR: r.PR, Links: r.Links,
		Model: r.Model, AboveMinimum: AboveMinimum(cfg, r.Tier, r.Model), Next: r.Next, Pane: r.Pane, Since: r.WaitingSince,
		Held: r.HeldReason, HeldSince: r.HeldSince,
		Ritual: ritual, Why: why(r), Reason: r.Reason(), Actions: actions(r, cfg.Rituals),
	}
	if r.Pane != "" && cfg.Elsewhere(r.PaneMachine) {
		out.PaneMachine = r.PaneMachine
	}
	if r.WS != "" && cfg.Elsewhere(r.Machine) {
		out.Machine = r.Machine
	}
	if r.WaitsOnDeveloper() {
		out.Question = Question(r)
		out.Ask = cmp.Or(out.Question, ask(r))
	}
	switch {
	case out.Why == "":
	case out.Why == WhyHeld:
		out.WaitsFor = r.HeldReason
	case out.Why != WhyBlocked && r.Summary != "":
		out.WaitsFor = r.Summary
	case r.Blocked:
		out.WaitsFor = AskBlocked
	case slices.Contains(WaitingKinds, r.Kind): // a triage or a manual action often has no summary
		out.WaitsFor = string(r.Kind)
	}
	return out
}

// why is the first reason r waits on the developer for: its run's phase, its kind, its pane. One
// whose box is ticked is finished, whatever its state says (spec §4.4), and waits for nothing,
// though the sections have it until its record closes, as Obsidian's formulas do.
func why(r *record.Record) Why {
	switch {
	case !r.Open() || r.Done:
		return ""
	case r.ToReview():
		return WhyToReview
	case r.Phase == record.PhaseRefused:
		return WhyRefused
	case r.HoldOverdue:
		return WhyHeld
	case r.State == note.Waiting && r.Phase.Traits().WaitsOnDeveloper:
		switch r.Phase {
		case record.PhaseQuestion, record.PhaseStuck, record.PhaseExited:
			return Why(r.Phase)
		}
		return WhyStalled
	case slices.Contains(WaitingKinds, r.Kind):
		return Why(r.Kind)
	case r.Blocked:
		return WhyBlocked
	}
	return ""
}

// ask is what *Waiting on you* asks of r, which waits on the developer and has no question: the summary in full, after
// the choices of a run the publisher stopped, or that its agent waits.
func ask(r *record.Record) string {
	switch {
	case r.ToReview():
		return AskReview + ". " + r.Summary
	case len(r.Choices()) > 0:
		return AskSendBack + ". " + r.Summary
	case r.HoldOverdue:
		return AskHeld + r.HeldReason + AskHeldDoes
	case r.State == note.Waiting && r.Asks() || r.Phase == record.PhaseRefused:
		return r.Summary
	}
	return AskBlocked
}
