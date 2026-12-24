package refresh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Triage keeps each configured project's triage candidates (ADR 0018) as records of kind
// `triage`, the kind `attention` lists. For every project of the configuration, Gather lists its
// shared tracker (its Linear team when config names one, else its GitHub repo) and its private
// tracker (ADR 0017) when it has one, through [tracker.Tracker.Triage]:
//
//   - a candidate whose ref no record has is added as a TODO record of kind `triage` with the
//     issue's ref and title, its id derived from the ref as every record's is (record.ID), so the
//     record keeps its place when the issue is later picked; a triage record already there is only
//     retitled when the issue was renamed, and one that refresh itself moved to DONE (its summary
//     starts [triagedPrefix]) is reopened when its issue needs triage again, as a reporter's reply
//     puts a needs-info issue back;
//   - a triage record whose ref is one of the project's trackers' and that is not DONE or
//     DROPPED is moved to DONE, the summary saying why, once its issue is no longer listed:
//     closed, or labelled into a state past triage. A needs-info one stays while its triage
//     runs or waits on an answer (see left);
//   - nothing else is touched: a record of another kind, one with no tracker ref, or one whose
//     ref this project's trackers do not list is left alone, and so is a candidate whose ref
//     another kind of record already tracks.
//
// A Reconciler with no Sources lists nothing. A tracker that cannot be listed is a warning naming the project; the other project's and the
// other tracker's candidates are still written, and no record of the failed tracker is closed.

// triagedPrefix starts the summary of a record refresh moved to DONE, and so marks it as refresh's
// to reopen.
const triagedPrefix = "left triage: "

// triageOp is one change to a project's triage records.
type triageOp struct {
	repo    string
	ref     tracker.Ref
	title   string // upsert: the issue's title, as one line
	closing bool   // close the record of ref, instead of upserting it
	summary string // closing: why
}

// source is one tracker a project's candidates are listed from.
type source struct {
	t       tracker.Tracker
	project string // what Triage takes: owner/repo, or <workspace>/<TEAM>
	name    string // names the tracker in a warning
	covers  func(tracker.Ref) bool
}

// sources are the trackers repo's candidates come from: its Linear team or its GitHub repo, then
// its private tracker. An absent tracker is a source with a nil t, whose listing fails.
func (g *gatherer) sources(repo string) []source {
	pr := g.Projects.Project(repo)
	var out []source
	if pr.Linear != nil {
		team := pr.Linear.Team
		out = append(out, source{t: g.Sources.Linear, project: team, name: "linear", covers: func(r tracker.Ref) bool {
			return r.Linear() && r.Workspace+"/"+r.Team == team
		}})
	} else {
		out = append(out, source{t: g.Sources.GitHub, project: repo, name: "gh", covers: func(r tracker.Ref) bool {
			return !r.Linear() && !r.Beadwork() && strings.EqualFold(r.Repo, repo)
		}})
	}
	if pr.Private != nil {
		out = append(out, source{t: g.Sources.Beadwork, project: repo, name: "bw", covers: func(r tracker.Ref) bool {
			return r.Beadwork() && strings.EqualFold(r.Repo, repo)
		}})
	}
	return out
}

// covered reports whether one of repo's tracker sources lists ref, so refresh owns an item of
// *Triage* with it.
func (g *gatherer) covered(repo string, ref tracker.Ref) bool {
	if ref == (tracker.Ref{}) {
		return false
	}
	return slices.ContainsFunc(g.sources(repo), func(s source) bool { return s.covers(ref) })
}

// triage plans the triage records of every configured project.
func (g *gatherer) triage(ctx context.Context, recs []*record.Record, p *Plan) {
	if !g.triaged() {
		return // no tracker to list from: a Reconciler built without Sources does not triage
	}
	listed := map[string]listing{} // one listing per tracker project, as projects may share a team
	repos := slices.Sorted(maps.Keys(g.Projects.Repos))
	for _, repo := range repos {
		if strings.Contains(repo, "*") {
			continue // a glob names no one project
		}
		var cands []tracker.Issue
		var failed []source
		for _, s := range g.sources(repo) {
			key := s.name + " " + s.project
			l, ok := listed[key]
			if !ok {
				l.issues, l.err = g.list(ctx, s)
				listed[key] = l
			}
			if l.err != nil {
				failed = append(failed, s)
				p.warnings = append(p.warnings, fmt.Sprintf("%s: triage candidates from %s: %v", repo, s.name, l.err))
				continue
			}
			cands = append(cands, l.issues...)
		}
		listedRefs := map[tracker.Ref]bool{}
		for _, is := range cands {
			listedRefs[is.Ref] = true
			p.triage = append(p.triage, triageOp{repo: repo, ref: is.Ref, title: oneLine(is.Title)})
		}
		for _, rec := range recs {
			if rec.Kind != record.KindTriage || rec.Repo != repo || rec.Ref == (tracker.Ref{}) || !rec.Open() {
				continue
			}
			ref := rec.Ref
			if !g.covered(repo, ref) || listedRefs[ref] {
				continue
			}
			if slices.ContainsFunc(failed, func(s source) bool { return s.covers(ref) }) {
				continue
			}
			summary, why := g.left(ctx, rec)
			if summary == "" && why == "" {
				continue // its triage still waits, or runs
			}
			if why != "" {
				p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: ref.String(), Reason: why})
				continue
			}
			p.triage = append(p.triage, triageOp{repo: repo, ref: ref, closing: true, summary: summary})
		}
	}
}

// listing is one Triage call's answer.
type listing struct {
	issues []tracker.Issue
	err    error
}

// list asks s for its candidates, once per refresh.
func (g *gatherer) list(ctx context.Context, s source) ([]tracker.Issue, error) {
	if s.t == nil {
		return nil, errors.New(s.name + ": not available")
	}
	return s.t.Triage(ctx, s.project)
}

// left says why the issue of rec, not listed as awaiting triage, is out of triage: the summary of
// its item's move to DONE. why is set instead when the issue cannot be read, or reads as one that
// still awaits triage (a listing that did not reach it), which leaves the item as it is. Both are
// empty, and the item stays, for a needs-info issue whose triage waits on an answer (WAITING,
// asking), holds an answer bosun has not acted on yet, or still runs (IN_PROGRESS): the record is
// what the developer sees of it.
func (g *gatherer) left(ctx context.Context, rec *record.Record) (summary, why string) {
	ref := rec.Ref
	if g.Tracker == nil {
		return "", "tracker: not available"
	}
	is, err := g.Tracker.Issue(ctx, ref)
	if err != nil {
		return "", err.Error()
	}
	switch {
	case is.State == tracker.Merged:
		return triagedPrefix + "merged", ""
	case is.State == tracker.Closed && is.Reason != "":
		return triagedPrefix + "closed as " + strings.ReplaceAll(string(is.Reason), "_", " "), ""
	case is.State == tracker.Closed:
		return triagedPrefix + "closed", ""
	case tracker.NeedsTriage(is):
		return "", ref.String() + " still awaits triage but the listing did not reach it"
	}
	for _, l := range is.Labels {
		if slices.ContainsFunc(tracker.StateLabels, func(s string) bool { return strings.EqualFold(s, l) }) &&
			!strings.EqualFold(l, tracker.LabelTriage) && !strings.EqualFold(l, tracker.LabelNeedsInfo) {
			return triagedPrefix + "labelled " + l, ""
		}
	}
	if slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, tracker.LabelNeedsInfo) }) {
		answered := strings.HasPrefix(rec.Summary, tracker.TriageAnswerPrefix)
		if rec.State == note.InProgress || rec.State == note.Waiting && (rec.Asks() || answered) {
			return "", ""
		}
		return triagedPrefix + "waiting on the reporter (needs-info)", ""
	}
	return triagedPrefix + "no longer awaits triage", ""
}

// oneLine is title as the one line an item's title is: whitespace collapsed, and the separators
// a title may not hold (SummarySep, the field separator) replaced by a hyphen.
func oneLine(title string) string {
	t := strings.Join(strings.Fields(title), " ")
	t = strings.ReplaceAll(t, note.SummarySep, " - ")
	t = strings.ReplaceAll(t, " · ", " - ")
	if t == "" {
		return "(untitled)"
	}
	return t
}

// applyTriage applies the plan's triage changes in tx in order, each against the records as they
// then are, and returns what it applied and skipped. A change whose record moved or went since
// the read is not made.
func (p Plan) applyTriage(tx *record.Tx, date string) (applied []Applied, skipped []Skipped, err error) {
	for _, o := range p.triage {
		a, why, err := o.apply(tx, date)
		if err != nil {
			return nil, nil, err
		}
		if why != "" {
			skipped = append(skipped, Skipped{Item: record.ID(o.ref), Ref: o.ref.String(), Reason: why})
			continue
		}
		if a != nil {
			applied = append(applied, *a)
		}
	}
	return applied, skipped, nil
}

// apply makes o's change in tx. It returns no Applied when there is nothing to change, and why
// when it did not make the change it should have. err is for a failure of the mutation itself.
func (o triageOp) apply(tx *record.Tx, date string) (a *Applied, why string, err error) {
	r, err := tx.ByRef(o.ref)
	if errors.Is(err, record.ErrNotFound) {
		r, err = nil, nil
	}
	if err != nil {
		return nil, err.Error(), nil
	}
	if o.closing {
		return o.closeRecord(tx, r, date)
	}
	if r == nil {
		n := &record.Record{Kind: record.KindTriage, State: note.Todo, Title: o.title, Repo: o.repo, Ref: o.ref, Created: date}
		if err := tx.Create(n); err != nil {
			return nil, err.Error(), nil
		}
		return &Applied{Item: n.ID, Ref: o.ref.String(), To: note.Todo.String(), Summary: o.title}, "", nil
	}
	if r.Kind != record.KindTriage {
		return nil, "", nil // tracked elsewhere: an issue's own record
	}
	reopen := false
	switch r.State {
	case note.Dropped:
		return nil, "", nil
	case note.Done:
		if !strings.HasPrefix(r.Summary, triagedPrefix) {
			return nil, "", nil // the user's to reopen
		}
		reopen = true
	}
	if !reopen && r.Title == o.title {
		return nil, "", nil
	}
	from := r.State
	r.Title = o.title
	summary := "retitled: " + o.title
	if reopen {
		r.State, r.Closed = note.Todo, ""
		r.SetSummary("")
		summary = "needs triage again: " + o.title
	}
	if err := tx.Update(r); err != nil {
		return nil, err.Error(), nil
	}
	return &Applied{Item: r.ID, Ref: o.ref.String(), From: from.String(), To: r.State.String(), Summary: summary}, "", nil
}

// closeRecord moves r, the triage record of o's ref, to DONE with o's summary.
func (o triageOp) closeRecord(tx *record.Tx, r *record.Record, date string) (a *Applied, why string, err error) {
	if r == nil || r.Kind != record.KindTriage || !r.Open() {
		return nil, "", nil
	}
	from := r.State
	if err := r.Move(note.Done, o.summary, date); err != nil {
		return nil, err.Error(), nil
	}
	if err := tx.Update(r); err != nil {
		return nil, err.Error(), nil
	}
	return &Applied{Item: r.ID, Ref: o.ref.String(), From: from.String(), To: note.Done.String(), Summary: o.summary}, "", nil
}

// triaged reports whether the triage step runs: the Reconciler has a tracker to list from.
func (g *gatherer) triaged() bool {
	return g.Sources.GitHub != nil || g.Sources.Linear != nil || g.Sources.Beadwork != nil
}
