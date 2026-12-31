package record

import (
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// AskedPrefixes are the summary starts of the phases that ask, as a record that stores no phase
// has them.
var AskedPrefixes = askedPrefixes()

func askedPrefixes() (out []string) {
	for _, p := range vocab.Phases() {
		// A refused report's summary starts as a stalled one's does.
		if p.Asks() && !slices.ContainsFunc(out, func(q string) bool { return strings.HasPrefix(prefixOf(p), q) }) {
			out = append(out, prefixOf(p))
		}
	}
	return out
}

// SinceLayout is how `waiting_since` is written: the local time, in the one format Bases'
// date() documents.
const SinceLayout = "2006-01-02 15:04:05"

// Asks reports whether r asks something of the developer.
func (r *Record) Asks() bool { return r.Phase.Asks() }

// WaitsOnDeveloper reports whether an agent or a publish of r waits on the developer for
// something specific, the Go twin of the dashboard's *Waiting on you* filter: r is open, no
// event, and it is WAITING in a phase that waits on them, its publish was refused, or held for too
// long, or its pane is blocked.
func (r *Record) WaitsOnDeveloper() bool {
	return r.Open() && r.Kind != KindEvent &&
		(r.State == note.Waiting && r.Phase.Traits().WaitsOnDeveloper || r.Phase == PhaseRefused || r.HoldOverdue || r.Blocked)
}

// JumpsToPane reports whether what r waits for is in its pane: a blocked agent. Its ▶ then
// focuses that pane. A refused run's pane holds nothing to act on, whatever its agent does: the run
// waits on a [Choice].
func (r *Record) JumpsToPane() bool {
	return r.Open() && r.Pane != "" && r.Blocked && r.Phase != PhaseRefused
}

// Reviewable reports whether r has a PR that waits on the developer's review: its ▶ then opens that
// review, even when it has a prompt.
func (r *Record) Reviewable() bool { return r.State == note.InReview && r.PR != "" }

// RitualName is the name of the ritual r is for, and whether r is a ritual item: kind `ritual`
// with an id `ritual-<name>` (spec §9.1). A record of another kind whose id starts with `ritual-`
// (an issue of a repo named `ritual-*`), or one of kind `ritual` without the prefix, is not one.
func (r *Record) RitualName() (string, bool) {
	if r.Kind != KindRitual {
		return "", false
	}
	name, ok := strings.CutPrefix(r.ID, note.RitualPrefix)
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// Choice is what the developer can make of a run the publisher stopped (spec §9.2). A review is what the
// record's ▶ does; sending back is a link of its row on the dashboard, whose URL is the ▶ with Suffix
// after the id.
type Choice string

// The choices.
const (
	ChoiceSendBack Choice = "send-back" // the run goes back to an implementer, with what stopped it
	ChoiceReview   Choice = "review"    // `worklog review`: its change is read, then sent back or published
)

// choiceMark parts a record's id from a choice. No id holds it (CheckID).
const choiceMark = "--"

// Suffix is what follows a record's id to name c of it.
func (c Choice) Suffix() string { return choiceMark + string(c) }

// Label is c in words.
func (c Choice) Label() string { return strings.ReplaceAll(string(c), "-", " ") }

// CutChoice is the record id and the choice that item, what a ▶ hands to `worklog send`, names;
// "" for no choice.
func CutChoice(item string) (id string, c Choice) {
	id, after, _ := strings.Cut(item, choiceMark)
	return id, Choice(after)
}

// Choices are the ones r waits on, the one its ▶ makes first; none unless it is a run the publisher
// stopped. A review, which may publish it, is one only at a gate that `--force` passes.
func (r *Record) Choices() []Choice {
	switch {
	case r.State != note.Waiting || r.Phase != PhaseRefused || r.WS == "":
		return nil
	case runlog.Forceable(r.Gate):
		return []Choice{ChoiceReview, ChoiceSendBack}
	}
	return []Choice{ChoiceSendBack}
}

// ToReview reports whether r is a run the developer is to review before it is published: one the
// publisher stopped at a gate that `--force` passes.
func (r *Record) ToReview() bool { return slices.Contains(r.Choices(), ChoiceReview) }

// Reviewed reports whether the record holds a review of the changes last reported: an item of the
// last round that no response answered, as an answer comes with changes nobody reviewed yet. Advice
// that a final review gave and the record did not keep counts too: that review leaves no item, but
// it was made. A review that asked for nothing leaves no item either, but then the review gate
// refuses nothing.
func (r *Record) Reviewed() bool {
	return r.AdviceNotKept > 0 || slices.ContainsFunc(r.Recommendations, func(i runlog.ReviewItem) bool {
		return i.Round == r.ReviewRound && i.Answer == ""
	})
}

// ReadAgentsPane reports whether the agent in r's pane is a reviewer, or an implementer that
// answered one, whose file was read: the run went past it, and the tab may close. After a first
// reviewer (ReviewRound) no other agent of the run is given a pane. One that stopped with no
// recommendations (ReviewerStopped) was not read: its pane says why.
func (r *Record) ReadAgentsPane() bool {
	return r.Pane != "" && r.WS != "" && r.ReviewRound > 0 && r.ReviewerStopped == "" &&
		(r.Phase == PhaseAwaiting || r.Phase == PhaseRefused || r.Phase == PhasePublished)
}

// OwesPhase reports whether r waits with no phase though its summary says one, as a record from
// before the key does, or one given its summary in Obsidian: any write of it stores the phase.
func (r *Record) OwesPhase() bool {
	if r.State != note.Waiting || r.Phase != "" {
		return false
	}
	var a AgentRun
	a.waits(r.Summary)
	return a.Phase != ""
}

// settle keeps the keys that follow from the others, on every write: a WAITING record that has no
// phase gets the one its summary says, only an open record with a pane is blocked, and `waiting_since` says when the record started to wait on the developer (an
// open event too, so a view shows its age; the start of the hold for a publish held too long), which it loses when it no longer does.
func (r *Record) settle(now func() time.Time) {
	if r.State == note.Waiting {
		r.waits(r.Summary) // one that Move gave none, as from before the key
	}
	r.AgentRun.settle(r.Open())
	if r.State != note.InProgress {
		r.Release() // moved by hand: no refresh tries that publish again
	}
	if r.Kind != KindTriage || r.State != note.Done {
		r.LeftTriage = false
	}
	if r.Kind != KindSend {
		r.Acked = false
	}
	switch {
	case !r.WaitsOnDeveloper() && (r.Kind != KindEvent || !r.Open()):
		r.WaitingSince = ""
	case r.WaitingSince == "" && r.HoldOverdue:
		r.WaitingSince = r.HeldSince
	case r.WaitingSince == "":
		if now == nil {
			now = time.Now
		}
		at := now()
		// An event raised on an earlier day, written before this key, is not a new hold.
		if day, err := time.Parse(time.DateOnly, r.Created); r.Kind == KindEvent && err == nil && r.Created < at.Format(time.DateOnly) {
			at = day
		}
		r.WaitingSince = at.Format(SinceLayout)
	}
}
