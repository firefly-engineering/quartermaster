package refresh

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// Triage keeps each configured project's triage candidates (ADR 0018) as records of kind
// `triage`, the kind `attention` lists. For every project of the configuration, Gather lists its
// shared tracker (its Linear team or Jira project when config names one, else its GitHub repo) and its private
// tracker (ADR 0017) when it has one, through [tracker.Tracker.Triage]. GitHub repos are listed
// by owner instead, with one search for all of an owner's projects (listOwners):
//
//   - a candidate whose ref no record has is added as a TODO record of kind `triage` with the
//     issue's ref and title, its id derived from the ref as every record's is (vocab.RecordID), so the
//     record keeps its place when the issue is later picked; a triage record already there is only
//     retitled when the issue was renamed, and one that refresh itself moved to DONE (its
//     `left_triage` key is set) is reopened when its issue needs triage again, as a reporter's
//     reply puts a needs-info issue back;
//   - a triage record whose ref is one of the project's trackers' and that is not DONE or
//     DROPPED is moved to DONE, the summary saying why, once its issue is no longer listed:
//     closed, labelled into a state past triage, an epic parent with no state label, or a Jira
//     ticket with none (ADR 0034), unless its triage runs. A
//     needs-info one stays while its triage runs or waits on an answer (see left);
//   - a triage record's labels are replaced by its issue's whenever the issue is listed or read;
//   - nothing else is touched: a record of another kind, one with no tracker ref, or one whose
//     ref this project's trackers do not list is left alone, and so is a candidate whose ref
//     another kind of record already tracks.
//
// Closing does not depend on the configuration naming the project: an open triage record of any
// other project (one reached by convention or an `<owner>/*` table, whose records bosun's triage
// pass or item_upsert made) has its issue read, and is moved to DONE by the same rules. No
// candidate of such a project is listed, so none is added or reopened here.
//
// A Reconciler with no Sources lists nothing. A tracker that cannot be listed is a warning naming the project; the other project's and the
// other tracker's candidates are still written, and no record of the failed tracker is closed. A project of
// Skip is not listed and none of its records changes; a candidate that its tracker shares with another
// project's waits with it.

// triageOp is one change to a project's triage records.
type triageOp struct {
	repo    string
	ref     tracker.Ref
	title   string   // upsert: the issue's title, as one line
	labels  []string // the issue's labels
	closing bool     // close the record of ref, instead of upserting it
	summary string   // closing: why
	relabel bool     // only replace the labels of the record of ref
}

// source is one tracker a project's candidates are listed from.
type source struct {
	t       tracker.Tracker
	project string // what Triage takes: owner/repo, <workspace>/<TEAM> or <site>/<KEY>
	name    string // names the tracker in a warning
	covers  func(tracker.Ref) bool
}

// key names s's listing among a refresh's.
func (s source) key() string { return s.name + " " + s.project }

// sources are the trackers repo's candidates come from: its Linear team, its Jira project or its GitHub repo, then
// its private tracker. An absent tracker is a source with a nil t, whose listing fails.
func (g *gatherer) sources(repo string) []source {
	pr := g.Projects.Project(repo)
	var out []source
	switch {
	case pr.Jira != nil:
		project := pr.Jira.Project
		out = append(out, source{t: g.Sources.Jira, project: project, name: "jira", covers: func(r tracker.Ref) bool {
			return r.Jira() && r.Site+"/"+r.Team == project
		}})
	case pr.Linear != nil:
		team := pr.Linear.Team
		out = append(out, source{t: g.Sources.Linear, project: team, name: "linear", covers: func(r tracker.Ref) bool {
			return r.Linear() && r.Workspace+"/"+r.Team == team
		}})
	default:
		out = append(out, source{t: g.Sources.GitHub, project: repo, name: "gh", covers: func(r tracker.Ref) bool {
			return r.GitHub() && strings.EqualFold(r.Repo, repo)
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

// triage plans the triage records of every configured project, and the closing of every other
// project's.
func (g *gatherer) triage(ctx context.Context, recs []*record.Record, p *Plan) {
	if !g.triaged() {
		return // no tracker to list from: a Reconciler built without Sources does not triage
	}
	listed := map[string]listing{} // one listing per tracker project, as projects may share a team
	repos := slices.Sorted(maps.Keys(g.Projects.Repos))
	// A glob names no one project.
	repos = slices.DeleteFunc(repos, func(repo string) bool { return strings.Contains(repo, "*") })
	skipped := slices.DeleteFunc(slices.Clone(repos), func(repo string) bool { return !g.Skips(repo) })
	repos = slices.DeleteFunc(repos, g.Skips)
	g.listOwners(ctx, repos, listed)
	for _, repo := range repos {
		var cands []tracker.Issue
		var failed []source
		for _, s := range g.sources(repo) {
			l, ok := listed[s.key()]
			if !ok {
				l.issues, l.err = g.list(ctx, s)
				listed[s.key()] = l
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
			if slices.ContainsFunc(skipped, func(repo string) bool { return g.covered(repo, is.Ref) }) {
				continue // of a tracker shared with a skipped project, whose record it may be
			}
			p.triage = append(p.triage, triageOp{repo: repo, ref: is.Ref, title: oneLine(is.Title), labels: is.Labels})
		}
		for _, rec := range recs {
			if !openTriage(rec) || !strings.EqualFold(rec.Repo, repo) {
				continue
			}
			ref := rec.Ref
			if !g.covered(repo, ref) || listedRefs[ref] {
				continue
			}
			if slices.ContainsFunc(failed, func(s source) bool { return s.covers(ref) }) {
				continue
			}
			g.leave(ctx, p, rec, true)
		}
	}
	for _, rec := range recs {
		named := func(repo string) bool { return strings.EqualFold(rec.Repo, repo) }
		if openTriage(rec) && !g.Skips(rec.Repo) && !slices.ContainsFunc(repos, named) && g.covered(rec.Repo, rec.Ref) {
			g.leave(ctx, p, rec, false)
		}
	}
}

// openTriage reports whether rec is a triage record with an issue, not DONE or DROPPED.
func openTriage(rec *record.Record) bool {
	return rec.Kind == record.KindTriage && rec.Ref != (tracker.Ref{}) && rec.Open()
}

// leave reads the issue of rec, an open triage record no listing returned, and plans what that
// proves: its move to DONE, else only its labels. listed is whether rec's project was listed, in
// which case an issue that still awaits triage is one the listing should have held, and is said.
func (g *gatherer) leave(ctx context.Context, p *Plan, rec *record.Record, listed bool) {
	skip := func(why string) {
		p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: rec.Ref.String(), Reason: why})
	}
	if g.Tracker == nil {
		skip("tracker: not available")
		return
	}
	is, err := g.issue(ctx, rec.Ref)
	if err != nil {
		skip(err.Error())
		return
	}
	o := triageOp{repo: rec.Repo, ref: rec.Ref, labels: is.Labels, relabel: true}
	if tracker.NeedsTriage(is) {
		if listed {
			skip(rec.Ref.String() + " still awaits triage but the listing did not reach it")
		}
	} else if summary := left(is, rec); summary != "" {
		o.relabel, o.closing, o.summary = false, true, summary
	}
	p.triage = append(p.triage, o)
}

// listing is one tracker project's candidates, or why they could not be listed.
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

// ownerLister is what listOwners needs of the GitHub tracker.
type ownerLister interface {
	tracker.OwnerTriager
	Comments(ctx context.Context, ref tracker.Ref) ([]tracker.Comment, error)
}

// listOwners puts in listed the GitHub listing of every project of repos, from one search per
// owner. It leaves out an owner whose search cannot hold every candidate (truncated or incomplete),
// a project read as another GitHub identity than its owner's, whose search may not see it, and every
// project when the GitHub tracker has no such search: those are listed one by one.
func (g *gatherer) listOwners(ctx context.Context, repos []string, listed map[string]listing) {
	gh, ok := g.Sources.GitHub.(ownerLister)
	if !ok {
		return
	}
	owners := map[string][]source{} // the gh sources, by owner in lower case
	for _, repo := range repos {
		for _, s := range g.sources(repo) {
			if s.name == "gh" {
				owner, _, _ := strings.Cut(strings.ToLower(s.project), "/")
				if !tracker.AsOwner(gh, s.project, owner) {
					continue
				}
				owners[owner] = append(owners[owner], s)
			}
		}
	}
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		issues, err := gh.TriageCandidatesInOwner(ctx, owner, time.Time{})
		if errors.Is(err, tracker.ErrTruncated) || errors.Is(err, tracker.ErrIncomplete) {
			continue
		}
		for _, s := range owners[owner] {
			l := listing{err: err}
			if err == nil {
				l.issues, l.err = needingTriage(ctx, gh, s.project, issues)
			}
			listed[s.key()] = l
		}
	}
}

// needingTriage is what [tracker.Tracker.Triage] would list of project, picked from its owner's
// candidates: those that await triage, a needs-info one's comments read to tell, under project's
// own spelling, by issue number, so that what refresh applies reads in that order whatever the
// search ranked first.
func needingTriage(ctx context.Context, gh ownerLister, project string, candidates []tracker.Issue) ([]tracker.Issue, error) {
	var issues []tracker.Issue
	for _, is := range candidates {
		if !strings.EqualFold(is.Ref.Repo, project) {
			continue
		}
		is.Ref.Repo = project
		needsInfo := slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, tracker.LabelNeedsInfo) })
		if !tracker.NeedsTriage(is) && needsInfo {
			comments, err := gh.Comments(ctx, is.Ref)
			if err != nil {
				return nil, err
			}
			is.Comments = comments
		}
		if tracker.NeedsTriage(is) {
			issues = append(issues, is)
		}
	}
	slices.SortFunc(issues, func(a, b tracker.Issue) int { return cmp.Compare(a.Ref.N, b.Ref.N) })
	return issues, nil
}

// left says why is, the issue of rec, which does not await triage, is out of triage: the summary
// of its record's move to DONE. It is empty, and the record stays, for a needs-info issue whose
// triage waits on an answer (WAITING, asking), holds an answer bosun has not acted on yet, or
// still runs (IN_PROGRESS): the record is what the developer sees of it. An epic parent with no
// state label gets no such grace, whatever its record's state: bosun triages none, even once its
// question is answered, so a record left open would wait for nothing.
func left(is tracker.Issue, rec *record.Record) string {
	switch {
	case is.State == tracker.Merged:
		return record.LeftTriagePrefix + "merged"
	case is.State == tracker.Closed && is.Reason != "":
		return record.LeftTriagePrefix + "closed as " + strings.ReplaceAll(string(is.Reason), "_", " ")
	case is.State == tracker.Closed:
		return record.LeftTriagePrefix + "closed"
	}
	for _, l := range is.Labels {
		if slices.ContainsFunc(tracker.StateLabels, func(s string) bool { return strings.EqualFold(s, l) }) &&
			!strings.EqualFold(l, tracker.LabelTriage) && !strings.EqualFold(l, tracker.LabelNeedsInfo) {
			return record.LeftTriagePrefix + "labelled " + l
		}
	}
	if slices.ContainsFunc(is.Labels, func(l string) bool { return strings.EqualFold(l, tracker.LabelNeedsInfo) }) {
		_, answered := vocab.Answer(rec.Summary)
		if rec.State == note.InProgress || rec.State == note.Waiting && (rec.Asks() || answered) {
			return ""
		}
		return record.LeftTriagePrefix + "waiting on the reporter (needs-info)"
	}
	if is.Ref.Jira() && rec.State == note.InProgress {
		return "" // its agent is between taking one label off and putting the next on
	}
	if is.SubIssues > 0 {
		return record.LeftTriagePrefix + "an epic parent"
	}
	return record.LeftTriagePrefix + "no longer awaits triage"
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
			skipped = append(skipped, Skipped{Item: vocab.RecordID(o.ref), Ref: o.ref.String(), Reason: why})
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
	if o.relabel {
		return o.relabelRecord(tx, r)
	}
	if r == nil {
		n := &record.Record{Kind: record.KindTriage, State: note.Todo, Title: o.title, Repo: o.repo, Ref: o.ref, Labels: o.labels, Created: date}
		if err := tx.Create(n); err != nil {
			return nil, err.Error(), nil
		}
		return &Applied{Applied: run.Applied{Item: n.ID, Ref: o.ref.String(), To: note.Todo.String(), Summary: o.title}}, "", nil
	}
	if r.Kind != record.KindTriage {
		return nil, "", nil // tracked elsewhere: an issue's own record
	}
	reopen := false
	switch r.State {
	case note.Dropped:
		return nil, "", nil
	case note.Done:
		if !r.LeftTriage {
			return nil, "", nil // the user's to reopen
		}
		reopen = true
	}
	if !reopen && r.Title == o.title {
		return o.relabelRecord(tx, r)
	}
	from := r.State
	r.Title, r.Labels = o.title, slices.Clone(o.labels)
	summary := "retitled: " + o.title
	if reopen {
		if err := r.Reopen(record.ByRefresh, false); err != nil {
			return nil, err.Error(), nil
		}
		summary = "needs triage again: " + o.title
	}
	if err := tx.Update(r); err != nil {
		return nil, err.Error(), nil
	}
	return &Applied{Applied: run.Applied{Item: r.ID, Ref: o.ref.String(), From: from.String(), To: r.State.String(), Summary: summary}}, "", nil
}

// closeRecord moves r, the triage record of o's ref, to DONE with o's summary.
func (o triageOp) closeRecord(tx *record.Tx, r *record.Record, date string) (a *Applied, why string, err error) {
	if r == nil || r.Kind != record.KindTriage || !r.Open() {
		return nil, "", nil
	}
	from := r.State
	r.Labels = slices.Clone(o.labels)
	if err := r.Move(note.Done, o.summary, date); err != nil {
		return nil, err.Error(), nil
	}
	r.LeftTriage = true
	if err := tx.Update(r); err != nil {
		return nil, err.Error(), nil
	}
	return &Applied{Applied: run.Applied{Item: r.ID, Ref: o.ref.String(), From: from.String(), To: note.Done.String(), Summary: o.summary}}, "", nil
}

// relabelRecord replaces the labels of r, the record of o's ref, with the issue's, when r is an
// open triage record.
func (o triageOp) relabelRecord(tx *record.Tx, r *record.Record) (a *Applied, why string, err error) {
	if r == nil || r.Kind != record.KindTriage || !r.Open() || slices.Equal(r.Labels, o.labels) {
		return nil, "", nil
	}
	r.Labels = slices.Clone(o.labels)
	if err := tx.Update(r); err != nil {
		return nil, err.Error(), nil
	}
	summary := "relabelled: " + cmp.Or(strings.Join(o.labels, ", "), "(none)")
	return &Applied{Applied: run.Applied{Item: r.ID, Ref: o.ref.String(), From: r.State.String(), To: r.State.String(), Summary: summary}}, "", nil
}

// triaged reports whether the triage step runs: the Reconciler has a tracker to list from.
func (g *gatherer) triaged() bool {
	return g.Sources.GitHub != nil || g.Sources.Linear != nil || g.Sources.Jira != nil || g.Sources.Beadwork != nil
}
