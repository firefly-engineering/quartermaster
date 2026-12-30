package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A sandboxed worker's follow-ups (spec §9.2) are filed as issues when its report is applied,
// whatever becomes of its changes. A filing that fails is kept on the record with its text and
// retried by later refreshes, and fails nothing else.

// followUps files rep's follow-ups for rec's run and returns them as the record keeps them. One
// the record holds already, by title and repository, is left out: a later report of the run may
// say it again.
func (d Deps) followUps(ctx context.Context, rec *record.Record, rep publish.Report) (out []record.Followup, warnings []string) {
	owner, name, _ := dispatch.SplitCheckout(rec.WS)
	run := owner + "/" + name
	// Linear's and Jira's issues are not filed, nor a private task's run's: its text may be private.
	elsewhere := func(repo string) bool { pr := d.Projects.Project(repo); return pr.Linear != nil || pr.Jira != nil }
	unfiled := elsewhere(run) || rec.Ref != (tracker.Ref{}) && !rec.Ref.GitHub()
	for i, f := range rep.Followups {
		repo, meant := run, ""
		if f.Repo != "" && !strings.EqualFold(f.Repo, run) {
			if !unfiled && d.Projects.Reaches(f.Repo) && !elsewhere(f.Repo) {
				repo = f.Repo
			} else {
				meant = f.Repo
			}
		}
		fu := record.Followup{Key: rep.Hash + "/" + strconv.Itoa(i+1), Repo: repo, Title: publish.FollowupTitle(f.Title)}
		if slices.ContainsFunc(rec.Followups, func(h record.Followup) bool { return h.Repo == fu.Repo && h.Title == fu.Title }) {
			continue
		}
		if !unfiled {
			fu.Body = publish.FollowupBody(f.Body, rec.ID, rec.Ref, publish.FollowupMarker(rep.Hash, i+1), meant)
			var warning string
			fu, warning = d.fileFollowup(ctx, rec.ID, run, fu)
			warnings = appendWarning(warnings, warning)
		}
		// A PR opened already is told on a later refresh, should this report publish nothing.
		fu.Pending = fu.Body != "" || rec.PR != ""
		out = append(out, fu)
	}
	return out, warnings
}

func appendWarning(warnings []string, w string) []string {
	if w == "" {
		return warnings
	}
	return append(warnings, w)
}

// fileFollowup files fu, unless it is filed. A failure is a warning, and leaves fu as it was.
func (d Deps) fileFollowup(ctx context.Context, id, run string, fu record.Followup) (record.Followup, string) {
	if fu.URL != "" || fu.Body == "" {
		return fu, ""
	}
	filer := d.Filer
	if filer == nil {
		filer = tracker.NewGitHub(d.as(fu.Repo).GH.tracker())
	}
	label := tracker.LabelFromAgent
	if d.Publish != nil {
		if l := d.Publish(run).FollowupLabel; l != "" {
			label = l
		}
	}
	// The marker is the body's second line (publish.FollowupBody).
	lines := strings.SplitN(fu.Body, "\n", 3)
	url, err := filer.File(ctx, fu.Repo, tracker.NewIssue{Title: fu.Title, Body: fu.Body,
		Labels: []string{tracker.LabelTriage, label}, Marker: lines[min(1, len(lines)-1)]})
	if url != "" && err == nil {
		fu.URL, fu.Body = url, ""
		return fu, ""
	}
	if err == nil {
		err = errors.New("no issue URL")
	}
	return fu, fmt.Sprintf("%s: a follow-up could not be filed in %s, retried next refresh: %s", id, fu.Repo, firstLine(err.Error()))
}

// owesFollowups reports whether rec has a follow-up to file, or to link in its PR.
func owesFollowups(rec *record.Record) bool {
	return slices.ContainsFunc(rec.Followups, func(f record.Followup) bool { return f.Pending })
}

// RetryFollowups files the follow-ups records still owe, and links them in their PRs. It writes
// each such record as Settle does, under the run lock, and returns recs with them as written: a
// reconciler calls it before it settles any run, so a publish of the same refresh lists them.
func (d Deps) RetryFollowups(ctx context.Context, recs []*record.Record) (out []*record.Record, results []Result, err error) {
	out = slices.Clone(recs)
	for i, rec := range recs {
		if !owesFollowups(rec) || d.Store == nil {
			continue
		}
		res, err := d.retryLocked(ctx, rec.ID)
		if err != nil {
			return out, results, err
		}
		if res.Record != nil {
			out[i] = res.Record
		}
		results = append(results, res)
	}
	return out, results, nil
}

// retryLocked is retryFollowups on the record id as it is under the run lock, which it takes.
func (d Deps) retryLocked(ctx context.Context, id string) (Result, error) {
	unlock, err := d.lockRun(ctx)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	rec, err := d.Store.Get(id)
	switch {
	case errors.Is(err, record.ErrNotFound):
		return Result{}, nil
	case err != nil:
		return Result{Warnings: []string{fmt.Sprintf("%s: its follow-ups could not be retried: %s", id, err)}}, nil
	}
	return d.retryFollowups(ctx, rec, Ask{})
}

// retryFollowups files the follow-ups rec still owes and links them in its PR, then writes on the
// record what that did. rec was read under the run lock, which the caller holds.
func (d Deps) retryFollowups(ctx context.Context, rec *record.Record, ask Ask) (Result, error) {
	res := Result{Record: rec}
	if !owesFollowups(rec) {
		return res, nil
	}
	var filed []string // the URLs of the issues filed now
	list := slices.Clone(rec.Followups)
	run := rec.Repo
	if owner, name, _ := dispatch.SplitCheckout(rec.WS); rec.WS != "" {
		run = owner + "/" + name
	}
	for k, f := range list {
		if f.Pending {
			var warning string
			list[k], warning = d.fileFollowup(ctx, rec.ID, run, f)
			res.Warnings = appendWarning(res.Warnings, warning)
			if list[k].URL != f.URL {
				filed = append(filed, list[k].URL)
			}
		}
	}
	linked := true
	if rec.PR != "" {
		if err := d.linkFollowups(ctx, rec.PR, list); err != nil {
			linked = false
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: its PR could not be given its follow-ups, retried next refresh: %s", rec.ID, firstLine(err.Error())))
		}
	}
	for k := range list {
		list[k].Pending = list[k].Pending && (list[k].Body != "" || !linked)
	}
	if slices.Equal(list, rec.Followups) {
		return res, nil
	}
	// Merged into whatever the record is by now: an issue filed is filed.
	state := rec.State.String()
	a := Applied{Item: rec.ID, From: state, To: state, Followups: filed}
	now, files, err := d.mutate(ctx, rec.ID, ask, a.Headline(), func(r *record.Record) error {
		r.Followups = mergeFollowups(r.Followups, list)
		return nil
	})
	if gone := (*notWrittenError)(nil); errors.As(err, &gone) {
		res.Why = alreadyDone(gone.Error(), a.did())
		return res, nil
	}
	if err != nil {
		return res, a.unwritten(a.did(), err)
	}
	res.Record, res.Applied, res.Files = now, &a, files
	return res, nil
}

// linkFollowups rewrites the "Follow-ups" section of the PR at pr.
func (all Deps) linkFollowups(ctx context.Context, pr string, list []record.Followup) error {
	ref, ok := tracker.RefFromURL(pr)
	if !ok {
		var err error
		if ref, err = tracker.ParseRef(pr, ""); err != nil {
			return err
		}
	}
	d := all.as(ref.Repo)
	if d.GH == nil {
		return errors.New("gh is not available")
	}
	path := "repos/" + ref.Repo + "/pulls/" + strconv.Itoa(ref.N)
	b, err := d.GH(ctx, "api", path)
	if err != nil {
		return err
	}
	var x struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	body := publish.WithFollowups(x.Body, followupLinks(list))
	if body == x.Body {
		return nil
	}
	_, err = d.GH(ctx, "api", "--method", "PATCH", path, "-f", "body="+body)
	return err
}

func followupLinks(list []record.Followup) []publish.Followup {
	var out []publish.Followup
	for _, f := range list {
		out = append(out, publish.Followup{Title: f.Title, URL: f.URL})
	}
	return out
}

// mergeFollowups is had with each of more in place of the one of its key, or added.
func mergeFollowups(had, more []record.Followup) []record.Followup {
	out := slices.Clone(had)
	for _, f := range more {
		if i := slices.IndexFunc(out, func(h record.Followup) bool { return h.Key == f.Key }); i >= 0 {
			out[i] = f
		} else {
			out = append(out, f)
		}
	}
	return out
}
