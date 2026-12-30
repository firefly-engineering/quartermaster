package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// batchPrefix starts the id of a batch bosun made, `bosun-batch-<its first member's id>`, which
// tells it from one the developer planned.
const batchPrefix = "bosun-batch-"

// mixedTier is the tier of a batch whose members' tiers differ (ADR 0023).
const mixedTier = "complex-implementation"

// grouped are the candidates of the members ms of project repo (ADR 0023): a batch for each group
// of two or more, the issue alone for a group of one. The ones that wait are said to.
func (r *run) grouped(ctx context.Context, repo string, ms []member) []candidate {
	slices.SortStableFunc(ms, func(a, b member) int { return byRank(a.candidate, b.candidate) })
	in := map[string]bool{}
	for _, m := range ms {
		in[refKey(m.issue.Ref)] = true
	}
	soloLabel := r.cfg.Dispatch.Solo()
	noBatch := !r.cfg.Projects[repo].Dispatch.Batches()
	var nodes []node
	var kept []member
	var on [][]tracker.Ref // each kept one's open blockers
	for _, m := range ms {
		if !m.running && r.skipBackedOff(repo, m.issue.Ref) {
			continue
		}
		n := node{
			key:     refKey(m.issue.Ref),
			parent:  refKey(m.issue.Parent),
			running: m.running,
			solo:    noBatch || hasLabel(m.issue.Labels, soloLabel) || (!m.running && r.Backoff.Has(pickKey(repo, m.issue.Ref))),
		}
		var open []tracker.Ref
		if !m.running {
			var err error
			if open, err = r.openBlockers(ctx, m.issue, in); err != nil {
				r.fail(repo, err) // it is held, and what depends on it with it
				r.skipped(m.issue.Ref, repo, "its blockers could not be read")
				continue
			}
		}
		for _, b := range open {
			n.blockers = append(n.blockers, refKey(b))
		}
		nodes, kept, on = append(nodes, n), append(kept, m), append(on, open)
	}
	limit := 0
	if d := r.cfg.Dispatch; d != nil && d.BatchMax != nil {
		limit = *d.BatchMax
	}
	groups, waiting := groupNodes(nodes, limit)
	waits := make(map[int]string, len(waiting))
	for _, w := range waiting {
		waits[w.node] = w.blocker
	}
	for i, m := range kept {
		if blocker, ok := waits[i]; ok {
			if !m.running {
				r.Backoff.Forget(pickKey(repo, m.issue.Ref))
			}
			j := slices.IndexFunc(on[i], func(b tracker.Ref) bool { return refKey(b) == blocker })
			r.sayWaits(m.issue, on[i][j])
		} else {
			r.release(m.issue)
		}
	}
	var cs []candidate
	for _, g := range groups {
		var c candidate
		var ok bool
		if len(g.members) == 1 {
			c, ok = r.implement(kept[g.members[0]])
		} else {
			members := make([]member, len(g.members))
			for i, j := range g.members {
				members[i] = kept[j]
			}
			c, ok = r.batch(kept[g.best].candidate, members)
		}
		if ok {
			cs = append(cs, c)
		}
	}
	return cs
}

// batch is the candidate that starts ms, in dependency order, as one batch, ranked as best. It
// takes one slot, and is held back by what holds its own tier.
func (r *run) batch(best candidate, ms []member) (candidate, bool) {
	repo, tier := best.repo, ms[0].tier
	r.reach(repo, freshWanted)
	if slices.ContainsFunc(ms, func(m member) bool { return m.tier != tier }) {
		tier = mixedTier
	}
	names := make([]string, len(ms))
	for i, m := range ms {
		names[i] = m.issue.Ref.String()
		if m.issue.Ref.GitHub() {
			names[i] = "#" + strconv.Itoa(m.issue.Ref.N)
		}
	}
	list := strings.Join(names, " ")
	what := repo + " " + list
	if r.holds(repo, tier, what) || r.runPreflightHolds(repo, tier, vocab.Marker{}) {
		return candidate{}, false
	}
	c := best
	c.tier = tier
	for _, m := range ms {
		c.members = append(c.members, m.issue)
	}
	c.run = func(ctx context.Context) error {
		b := worklog.NewBatch{Repo: repo, Title: fmt.Sprintf("Batch of %d: %s", len(ms), list), Tier: tier, Prompt: batchPrompt(repo, list, ms)}
		for _, m := range ms {
			id, err := r.ensureRecord(ctx, m)
			if err != nil {
				return err
			}
			if id == "" {
				r.Backoff.Forget(pickKey(repo, m.issue.Ref))
				return nil // claimed meanwhile: the next pass groups what is left
			}
			b.Members = append(b.Members, id)
		}
		var err error
		if b.ID, err = r.batchID(ctx, b.Members[0]); err != nil {
			return fmt.Errorf("dispatch: %s: %w", what, err)
		}
		for _, m := range ms {
			if m.batch == b.ID {
				continue // rewritten below
			}
			if err := r.dropBatch(ctx, m.batch); err != nil {
				return fmt.Errorf("dispatch: %s: %w", what, err)
			}
		}
		if _, err = r.Notes.UpsertBatch(ctx, b); err == nil {
			err = r.Notes.Dispatch(ctx, b.ID, worklog.Fresh)
		}
		switch {
		case errors.Is(err, worklog.ErrClaimed):
			return r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s or a member was claimed meanwhile", what, b.ID))
		case err != nil:
			return fmt.Errorf("dispatch: %s: ^%s is not started: %w", what, b.ID, err)
		}
		r.changed()
		r.reach(repo, freshStarts)
		for _, m := range ms {
			r.Backoff.Forget(pickKey(repo, m.issue.Ref))
		}
		r.Backoff.Forget(pickProjectKey(repo))
		return r.say(fmt.Sprintf("dispatch: %s: dispatched ^%s in %s", what, b.ID, repo))
	}
	return c, true
}

// batchPrompt is the prompt of the batch of ms in repo, named by list: the skill, then each
// distinct parent epic as the global context.
func batchPrompt(repo, list string, ms []member) string {
	var epics []string
	for _, m := range ms {
		if p := m.issue.Parent; p != (tracker.Ref{}) && !slices.Contains(epics, p.URL()) {
			epics = append(epics, p.URL())
		}
	}
	prompt := "/mass-implement " + repo + " " + list
	if len(epics) > 0 {
		prompt += "\n\nGlobal context: " + strings.Join(epics, " ")
	}
	return prompt
}

// batchID is the id of the batch whose first member is the record first: the one of a batch not
// started yet, which is rewritten, else one no batch has had.
func (r *run) batchID(ctx context.Context, first string) (string, error) {
	base := batchPrefix + first
	for id, n := base, 2; ; n++ {
		used, err := r.recordOf(ctx, worklog.RecordBy{ID: id})
		if err != nil || used == nil {
			return id, err
		}
		id = base + "-again-" + strconv.Itoa(n)
	}
}

// hasLabel reports whether labels contains want, compared without case. Empty want matches nothing.
func hasLabel(labels []string, want string) bool {
	return want != "" && slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, want) })
}

// dropBatch drops the batch id, "" for none, which an earlier pass wrote and could not start, as
// its issues are now grouped otherwise. It is read again: one started meanwhile is left alone.
func (r *run) dropBatch(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	it, ok, err := r.Notes.Record(ctx, worklog.RecordBy{ID: id})
	if err != nil || !ok || it.Claimed() {
		return err
	}
	_, err = r.Notes.Transition(ctx, id, vocab.Dropped, "never started: its issues were grouped anew")
	return err
}
