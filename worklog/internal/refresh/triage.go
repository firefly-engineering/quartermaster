package refresh

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Triage keeps each project's triage candidates (ADR 0018) as items of its *Triage* bucket, the
// bucket `attention` lists. For every project with a section in the note, Gather lists its
// shared tracker (its Linear team when config names one, else its GitHub repo) and its private
// tracker (ADR 0017) when it has one, through [tracker.Tracker.Triage]:
//
//   - a candidate with no item of its ref in the project's note is added as a TODO item with
//     the issue's ref and title, its id derived from the ref (tracker.ItemID, as dispatch derives
//     item ids) behind [TriageItemPrefix]; an item already there is only retitled when the issue was renamed,
//     and one that refresh itself moved to DONE (its summary starts [triagedPrefix]) is
//     reopened when its issue needs triage again, as a reporter's reply puts a needs-info issue
//     back;
//   - an item of *Triage* whose ref is one of the project's trackers' and that is not DONE or
//     DROPPED is moved to DONE, the summary saying why, once its issue is no longer listed:
//     closed, or labelled into a state past triage;
//   - nothing else is touched: an item outside *Triage*, one with no tracker ref, or one whose
//     ref this project's trackers do not list is left alone, and so is a candidate whose ref
//     another item already tracks elsewhere in the note.
//
// A Reconciler with no Sources lists nothing. A tracker that cannot be listed is a warning naming the project; the other project's and the
// other tracker's candidates are still written, and no item of the failed tracker is closed.

// TriageItemPrefix starts every Triage item's id, so it never shares an id with the
// Agent queue item bosun makes for the same ref once it is ready-for-agent.
const TriageItemPrefix = "triage-"

// triagedPrefix starts the summary of an item refresh moved to DONE, and so marks it as refresh's
// to reopen.
const triagedPrefix = "left triage: "

// Inserter writes the new work item u at the end of bucket of project repo in src, which n is
// parsed from, creating the bucket when the project lacks it. tools supplies it, as the one place
// that knows the note's layout (item_upsert's).
type Inserter func(n *note.Note, src []byte, repo, bucket string, u note.ItemUnit) ([]byte, error)

// triageOp is one change to a project's *Triage* bucket.
type triageOp struct {
	repo    string
	ref     tracker.Ref
	id      string // the id a new item takes; an existing item of the ref keeps its own
	title   string // upsert: the issue's title, as one line
	closing bool   // close the item of ref, instead of upserting it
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
	pr := g.Projects.Repos[repo]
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

// triage plans the *Triage* bucket of every project of n.
func (g *gatherer) triage(ctx context.Context, n *note.Note, p *Plan) {
	if !g.triaged() {
		return // no tracker to list from: a Reconciler built without Sources does not triage
	}
	listed := map[string]listing{} // one listing per tracker project, as projects may share a team
	for _, pr := range n.Projects {
		var cands []tracker.Issue
		var failed []source
		for _, s := range g.sources(pr.Repo) {
			key := s.name + " " + s.project
			l, ok := listed[key]
			if !ok {
				l.issues, l.err = g.list(ctx, s)
				listed[key] = l
			}
			if l.err != nil {
				failed = append(failed, s)
				p.warnings = append(p.warnings, fmt.Sprintf("%s: triage candidates from %s: %v", pr.Repo, s.name, l.err))
				continue
			}
			cands = append(cands, l.issues...)
		}
		listedRefs := map[tracker.Ref]bool{}
		for _, is := range cands {
			listedRefs[is.Ref] = true
			p.triage = append(p.triage, triageOp{repo: pr.Repo, ref: is.Ref, id: TriageItemPrefix + tracker.ItemID(is.Ref), title: oneLine(is.Title)})
		}
		if pr.Remains == nil {
			continue
		}
		for _, b := range pr.Remains.Buckets {
			if b.Name != note.TriageBucket {
				continue
			}
			for _, it := range b.Items {
				ref := parseLine(it).ref
				from, _ := note.StateOf(it.Icon)
				if !g.covered(pr.Repo, ref) || listedRefs[ref] || from == note.Done || from == note.Dropped {
					continue
				}
				if slices.ContainsFunc(failed, func(s source) bool { return s.covers(ref) }) {
					continue
				}
				summary, why := g.left(ctx, ref)
				if why != "" {
					p.skipped = append(p.skipped, Skipped{Item: it.ID, Ref: ref.String(), Reason: why})
					continue
				}
				p.triage = append(p.triage, triageOp{repo: pr.Repo, ref: ref, closing: true, summary: summary})
			}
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

// left says why the issue of ref, not listed as awaiting triage, is out of triage: the summary of
// its item's move to DONE. why is set instead when the issue cannot be read, or reads as one that
// still awaits triage (a listing that did not reach it), which leaves the item as it is.
func (g *gatherer) left(ctx context.Context, ref tracker.Ref) (summary, why string) {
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

// where is the project and bucket holding it, "" for an item in a Part.
func where(n *note.Note, it *note.Item) (repo, bucket string) {
	for _, pr := range n.Projects {
		if pr.Remains == nil {
			continue
		}
		for _, b := range pr.Remains.Buckets {
			if slices.Contains(b.Items, it) {
				return pr.Repo, b.Name
			}
		}
	}
	return "", ""
}

// ours is the item of ref in project repo's *Triage* bucket, nil for none.
func ours(n *note.Note, repo string, ref tracker.Ref) *note.Item {
	for _, it := range n.ItemsByRef(ref) {
		if r, b := where(n, it); r == repo && b == note.TriageBucket {
			return it
		}
	}
	return nil
}

// applyTriage applies the plan's *Triage* changes to src in order, each against the note as it
// then is, and returns what it applied and skipped. A change whose item moved or went since the
// read is not made.
func (p Plan) applyTriage(src []byte) (out []byte, applied []Applied, skipped []Skipped) {
	out = src
	for _, o := range p.triage {
		n, err := note.Parse(out)
		if err != nil {
			skipped = append(skipped, Skipped{Ref: o.ref.String(), Reason: err.Error()})
			continue
		}
		next, a, why := o.apply(n, out, p.insert)
		if why != "" {
			skipped = append(skipped, Skipped{Item: o.id, Ref: o.ref.String(), Reason: why})
			continue
		}
		if a != nil {
			applied = append(applied, *a)
			out = next
		}
	}
	return out, applied, skipped
}

// apply makes o's change to src, which n is parsed from. It returns no Applied when there is
// nothing to change, and why when it did not make the change it should have.
func (o triageOp) apply(n *note.Note, src []byte, insert Inserter) (out []byte, a *Applied, why string) {
	it := ours(n, o.repo, o.ref)
	if o.closing {
		return o.closeItem(n, src, it)
	}
	if it == nil {
		if len(n.ItemsByRef(o.ref)) > 0 {
			return src, nil, "" // tracked elsewhere in the note
		}
		if n.Item(o.id) != nil || n.Action(o.id) != nil || !note.ValidID(o.id) {
			return src, nil, fmt.Sprintf("^%s already names another item", o.id)
		}
		if insert == nil {
			return src, nil, "no way to write a new item"
		}
		u := note.ItemUnit{ID: o.id, Icon: note.Todo.Icon(), Title: o.title, Ref: o.ref}
		out, err := insert(n, src, o.repo, note.TriageBucket, u)
		if err != nil {
			return src, nil, err.Error()
		}
		return out, &Applied{Item: o.id, Ref: o.ref.String(), To: note.Todo.String(), Summary: o.title}, ""
	}
	from, _ := note.StateOf(it.Icon)
	_, summary := note.SplitSummary(it.Title)
	reopen := false
	switch from {
	case note.Dropped:
		return src, nil, ""
	case note.Done:
		if !strings.HasPrefix(summary, triagedPrefix) {
			return src, nil, "" // the user's to reopen
		}
		reopen = true
	}
	if !reopen && (it.Bare == o.title || it.Heading) {
		return src, nil, ""
	}
	if it.Heading {
		return src, nil, "it is a ##### item, which a reopen would rewrite"
	}
	u := it.TitleUnit()
	u.Title, u.Ref = o.title, o.ref
	to := from
	if reopen {
		u.Icon, u.Summary, to = note.Todo.Icon(), "", note.Todo
	}
	line, err := note.Renderer{}.ItemTitle(u)
	if err != nil {
		return src, nil, err.Error()
	}
	out = note.Replace(src, note.Span{Start: it.IconSpan.Start, End: it.Head.End}, line)
	a = &Applied{Item: it.ID, Ref: o.ref.String(), From: from.String(), To: to.String(), Summary: "retitled: " + o.title}
	if reopen {
		a.Summary = "needs triage again: " + o.title
	}
	return out, a, ""
}

// closeItem moves it, the item of o's ref in *Triage*, to DONE with o's summary.
func (o triageOp) closeItem(n *note.Note, src []byte, it *note.Item) (out []byte, a *Applied, why string) {
	if it == nil {
		return src, nil, ""
	}
	from, _ := note.StateOf(it.Icon)
	if from == note.Done || from == note.Dropped {
		return src, nil, ""
	}
	out, err := note.TransitionItem(n, src, it.ID, note.Done, o.summary)
	if err != nil {
		return src, nil, err.Error()
	}
	return out, &Applied{Item: it.ID, Ref: o.ref.String(), From: from.String(), To: note.Done.String(), Summary: o.summary}, ""
}

// triaged reports whether the triage step runs: the Reconciler has a tracker to list from.
func (g *gatherer) triaged() bool {
	return g.Sources.GitHub != nil || g.Sources.Linear != nil || g.Sources.Beadwork != nil
}
