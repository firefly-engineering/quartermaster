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
	// Linear's issues are not filed, nor a private task's run's: its text may be private.
	unfiled := d.Projects.Project(run).Linear != nil || rec.Ref.Linear() || rec.Ref.Beadwork()
	for i, f := range rep.Followups {
		repo, meant := run, ""
		if f.Repo != "" && !strings.EqualFold(f.Repo, run) {
			if !unfiled && d.Projects.Reaches(f.Repo) && d.Projects.Project(f.Repo).Linear == nil {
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
		filer = tracker.NewGitHub(d.GH.tracker())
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

// FollowupRetry is a record's follow-ups as a retry left them.
type FollowupRetry struct {
	ID    string
	Filed []string // the URLs of the issues this retry filed

	followups []record.Followup
}

// Apply records in tx what the retry did, and returns the record as written. A record that is
// gone is record.ErrNotFound.
func (f FollowupRetry) Apply(tx *record.Tx) (*record.Record, error) {
	r, err := tx.Get(f.ID)
	if err != nil {
		return nil, err
	}
	r.Followups = mergeFollowups(r.Followups, f.followups)
	return r, tx.Update(r)
}

// RetryFollowups files the follow-ups records still owe, and links them in their PRs, and returns
// recs with each such record as it will read, so a publish of the same refresh lists them. It
// files under hold, reading each record again there.
func (d Deps) RetryFollowups(ctx context.Context, hold *Hold, recs []*record.Record) (out []*record.Record, retries []FollowupRetry, warnings []string) {
	out = slices.Clone(recs)
	for i, rec := range recs {
		if !slices.ContainsFunc(rec.Followups, func(f record.Followup) bool { return f.Pending }) {
			continue
		}
		rec, err := hold.enter(ctx, d.Store, rec)
		switch {
		case hold.Err() != nil:
			return out, retries, warnings
		case errors.Is(err, record.ErrNotFound):
			continue
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("%s: its follow-ups could not be retried: %s", out[i].ID, err))
			continue
		}
		out[i] = rec
		op := FollowupRetry{ID: rec.ID}
		list := slices.Clone(rec.Followups)
		run := rec.Repo
		if owner, name, _ := dispatch.SplitCheckout(rec.WS); rec.WS != "" {
			run = owner + "/" + name
		}
		for k, f := range list {
			if f.Pending {
				var warning string
				list[k], warning = d.fileFollowup(ctx, rec.ID, run, f)
				warnings = appendWarning(warnings, warning)
				if list[k].URL != f.URL {
					op.Filed = append(op.Filed, list[k].URL)
				}
			}
		}
		linked := true
		if rec.PR != "" {
			if err := d.linkFollowups(ctx, rec.PR, list); err != nil {
				linked = false
				warnings = append(warnings, fmt.Sprintf("%s: its PR could not be given its follow-ups, retried next refresh: %s", rec.ID, firstLine(err.Error())))
			}
		}
		for k := range list {
			list[k].Pending = list[k].Pending && (list[k].Body != "" || !linked)
		}
		if slices.Equal(list, rec.Followups) {
			continue
		}
		op.followups = list
		retries = append(retries, op)
		with := rec.Clone()
		with.Followups = list
		out[i] = with
		if hold.retried == nil {
			hold.retried = map[string][]record.Followup{}
		}
		hold.retried[rec.ID] = list
	}
	return out, retries, warnings
}

// linkFollowups rewrites the "Follow-ups" section of the PR at pr.
func (d Deps) linkFollowups(ctx context.Context, pr string, list []record.Followup) error {
	ref, ok := tracker.RefFromURL(pr)
	if !ok {
		var err error
		if ref, err = tracker.ParseRef(pr, ""); err != nil {
			return err
		}
	}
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
