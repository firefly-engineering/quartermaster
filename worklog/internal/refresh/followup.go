package refresh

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
func (g *gatherer) followUps(ctx context.Context, p *Plan, rec *record.Record, rep Report) []record.Followup {
	owner, name, _ := dispatch.SplitCheckout(rec.WS)
	run := owner + "/" + name
	// Linear's issues are not filed, nor a private task's run's: its text may be private.
	unfiled := g.Projects.Project(run).Linear != nil || rec.Ref.Linear() || rec.Ref.Beadwork()
	var out []record.Followup
	for i, f := range rep.Followups {
		repo, meant := run, ""
		if f.Repo != "" && !strings.EqualFold(f.Repo, run) {
			if !unfiled && g.Projects.Reaches(f.Repo) && g.Projects.Project(f.Repo).Linear == nil {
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
			fu = g.fileFollowup(ctx, p, rec.ID, run, fu)
		}
		// A PR opened already is told on a later refresh, should this report publish nothing.
		fu.Pending = fu.Body != "" || rec.PR != ""
		out = append(out, fu)
	}
	return out
}

// fileFollowup files fu, unless it is filed. A failure is a warning, and leaves fu as it was.
func (g *gatherer) fileFollowup(ctx context.Context, p *Plan, id, run string, fu record.Followup) record.Followup {
	if fu.URL != "" || fu.Body == "" {
		return fu
	}
	filer := g.Filer
	if filer == nil {
		filer = tracker.NewGitHub(g.GH.tracker())
	}
	label := tracker.LabelFromAgent
	if g.Publish != nil {
		if l := g.Publish(run).FollowupLabel; l != "" {
			label = l
		}
	}
	// The marker is the body's second line (publish.FollowupBody).
	lines := strings.SplitN(fu.Body, "\n", 3)
	url, err := filer.File(ctx, fu.Repo, tracker.NewIssue{Title: fu.Title, Body: fu.Body,
		Labels: []string{tracker.LabelTriage, label}, Marker: lines[min(1, len(lines)-1)]})
	if url != "" && err == nil {
		fu.URL, fu.Body = url, ""
		return fu
	}
	if err == nil {
		err = errors.New("no issue URL")
	}
	p.warnings = append(p.warnings, fmt.Sprintf("%s: a follow-up could not be filed in %s, retried next refresh: %s", id, fu.Repo, firstLine(err.Error())))
	return fu
}

// followOp is a record's follow-ups as a retry left them.
type followOp struct {
	id        string
	followups []record.Followup
	filed     []string
}

// retryFollowups files the follow-ups records still owe, and links them in their PRs, and returns
// recs with each such record as it will read, so a publish of this refresh lists them.
func (g *gatherer) retryFollowups(ctx context.Context, p *Plan, recs []*record.Record) []*record.Record {
	out := slices.Clone(recs)
	for i, rec := range recs {
		if !slices.ContainsFunc(rec.Followups, func(f record.Followup) bool { return f.Pending }) {
			continue
		}
		op := followOp{id: rec.ID}
		list := slices.Clone(rec.Followups)
		run := rec.Repo
		if owner, name, _ := dispatch.SplitCheckout(rec.WS); rec.WS != "" {
			run = owner + "/" + name
		}
		for k, f := range list {
			if f.Pending {
				list[k] = g.fileFollowup(ctx, p, rec.ID, run, f)
				if list[k].URL != f.URL {
					op.filed = append(op.filed, list[k].URL)
				}
			}
		}
		linked := true
		if rec.PR != "" {
			if err := g.linkFollowups(ctx, rec.PR, list); err != nil {
				linked = false
				p.warnings = append(p.warnings, fmt.Sprintf("%s: its PR could not be given its follow-ups, retried next refresh: %s", rec.ID, firstLine(err.Error())))
			}
		}
		for k := range list {
			list[k].Pending = list[k].Pending && (list[k].Body != "" || !linked)
		}
		if slices.Equal(list, rec.Followups) {
			continue
		}
		op.followups = list
		p.followed = append(p.followed, op)
		with := rec.Clone()
		with.Followups = list
		out[i] = with
	}
	return out
}

// linkFollowups rewrites the "Follow-ups" section of the PR at pr.
func (g *gatherer) linkFollowups(ctx context.Context, pr string, list []record.Followup) error {
	ref, ok := tracker.RefFromURL(pr)
	if !ok {
		var err error
		if ref, err = tracker.ParseRef(pr, ""); err != nil {
			return err
		}
	}
	if g.GH == nil {
		return errors.New("gh is not available")
	}
	path := "repos/" + ref.Repo + "/pulls/" + strconv.Itoa(ref.N)
	b, err := g.GH(ctx, "api", path)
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
	_, err = g.GH(ctx, "api", "--method", "PATCH", path, "-f", "body="+body)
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

// applyFollowups records what the retries did.
func (p Plan) applyFollowups(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, op := range p.followed {
		r, err := tx.Get(op.id)
		if errors.Is(err, record.ErrNotFound) {
			skipped = append(skipped, Skipped{Item: op.id, Reason: "it is gone since refresh read it"})
			continue
		}
		if err != nil {
			return applied, skipped, err
		}
		r.Followups = mergeFollowups(r.Followups, op.followups)
		if err := tx.Update(r); err != nil {
			return applied, skipped, err
		}
		a := Applied{Item: r.ID, From: r.State.String(), To: r.State.String(), Followups: op.filed}
		applied = append(applied, a)
	}
	return applied, skipped, nil
}
