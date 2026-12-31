package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/ghstack"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
	"github.com/firefly-engineering/quartermaster/worklog/internal/signing"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// The publisher (spec §9.2, ADR 0025) publishes a sandboxed run's reported changes from outside
// the sandbox: it fetches them, judges them with publish.Next, formats them with the project's
// trunk formatter, signs them with the developer's jj config, or as the project's GitHub identity, pushes each under the name the
// worker reported and opens or updates one PR each. No model runs in it (a decision, decide.go, may
// only spare the run an agent before the gates judge it), and nothing of the
// worker's runs: jj and git read the commits as data, from the project, never from the clone,
// and never from a checkout of the worker's tree, except the formatter's scratch checkouts.

// RefusedPrefix starts the summary of a record whose run the publisher refused at a gate nothing passes
// (record.StoppedPrefix); attention lists it.
const RefusedPrefix = record.RefusedPrefix

// HeldPrefix starts the summary of a record whose run's publish was held for the signing agent.
const HeldPrefix = "publish held:"

// releasedSummary replaces the summary of a hold that ended with a publish that failed after its
// commits were signed.
const releasedSummary = "publish awaiting: its commits are signed, the next refresh tries the rest again"

// unheldSummary replaces that of a hold that ended with a step that needs no signature and failed.
const unheldSummary = "publish awaiting: not held for a signature any more, the next refresh tries again"

// The gates the publisher refuses at outside publish.Check's.
const (
	gateProject = runlog.GateProject
	gateFormat  = runlog.GateFormat
	gateSign    = runlog.GateSign
)

// publish publishes rep's changes for rec, o's record as o leaves it so far, and adds to o what
// becomes of them: IN_REVIEW with the bottom PR once published, WAITING with the refusal when a
// gate refuses. A failure that is no refusal (a fetch, a record that changed before its branches or
// a decision were recorded, a push, GitHub) leaves the record awaiting for the next refresh: the
// reason returned says why, and o.stale is set when the record changed, so nothing is written.
// A signing agent that would not sign holds the publish: the record's phase stays.
// Either way a run whose review has passed the gates leaves phase review for awaiting: its
// reviewer is done. One still in review keeps it, and with it the reviewer's slot (ADR 0028);
// a WAITING record that waits on a review (a retry that dispatches a reviewer, or one left
// WAITING in phase review) moves back to IN_PROGRESS so refresh reads the answer and the slot
// is held. members are a batch's.
func (d under) publish(ctx context.Context, o *outcome, rec *record.Record, members []*record.Record, rep publish.Report, ask Ask) (reason string) {
	fresh := o.report != ""
	// What the publish was last held for stays with the summary that says so: a later hold for the
	// same reason then leaves a summary reworded by hand. A report applied now replaces both.
	held := ""
	if !fresh && rec.AwaitsPublisher() {
		held = rec.Gate
	}
	step, gated, err := d.publishRun(ctx, o, rec, members, rep, ask)
	// A hold ends once a publish gets past the signature, or takes a step that needs none. One that
	// failed before that says nothing of the agent, and leaves the hold and its start, also when a new
	// report was applied.
	unsigned := step.Do != "" && step.Do != publish.DoPublish
	release := func(summary string) {
		if rec.HeldSince == "" {
			return
		}
		o.hold, held = &hold{}, ""
		if !fresh { // the report applied now has its own
			o.summary = summary
		}
	}
	var refusal *publish.Refusal
	var gone *notWrittenError
	switch {
	case errors.As(err, &refusal):
		summary := record.StoppedPrefix(refusal.Gate) + " " + refusal.Error()
		o.phase, o.publish, o.gate = record.PhaseRefused, PublishRefused, refusal.Gate
		if o.refusal == nil { // refused before the gates judged it, or after
			o.refusal = publish.Run{}.Refused(*refusal, publish.Facts{}, config.Publish{})
		}
		if rec.DevReview != nil && runlog.Forceable(refusal.Gate) {
			o.refusal.Reviewed = rec.DevReview.Since(o.refusal.Head)
			summary += ". " + viewmodel.Again(o.refusal.Reviewed)
		}
		o.moves(note.Waiting, summary)
		return ""
	case errors.As(err, &gone):
		o.stale = true
		return "publish: " + alreadyDone(err.Error(), o.did()) + "; retried next refresh"
	case err != nil && signing.Unavailable(err.Error()):
		// Held: the record stays as it was, or awaiting when its report is applied now, with its
		// summary naming the hold, written once for each reason.
		o.held = "signing failed: " + signing.Line(err.Error())
		o.gate, o.publish, o.phase = o.held, PublishHeld, rec.Phase
		o.hold = &hold{why: signing.Reason(err.Error()), now: d.now(), after: cmp.Or(max(d.HeldAfter, 0), config.DefaultHeldAfter)}
		if fresh || o.held != rec.Gate {
			o.summary = HeldPrefix + " " + o.held
		}
		if fresh || rec.Phase == record.PhaseReview && gated {
			o.phase = record.PhaseAwaiting
		}
		return HeldPrefix + " " + o.held + "; retried next refresh"
	case err != nil:
		if o.signed {
			release(releasedSummary)
		} else if unsigned {
			release(unheldSummary)
		}
		o.phase, o.publish, o.gate = record.PhaseAwaiting, PublishAwaiting, held
		if !fresh && rec.Phase == record.PhaseReview && !gated {
			o.phase = record.PhaseReview
		}
		if errors.As(err, &o.waits) && step.Do != publish.DoSendBack { // sendBack warned of its own
			// Only the developer ends this wait, so it is told as a warning too, which bosun prints, as
			// it does not why a refresh skipped a record.
			o.warnings = append(o.warnings, rec.ID+": waits: "+firstLine(err.Error()))
		}
		return "publish: " + err.Error() + "; retried next refresh"
	}
	switch step.Do {
	case publish.DoRework, publish.DoRespond:
		// The run is at work again: on the ticket, or on the recommendations.
		o.phase, o.publish = record.PhaseWorking, PublishRespond
		if step.Do == publish.DoRework {
			o.publish = PublishRework
		}
		o.warnings = append(o.warnings, o.agent.Warnings...)
		return ""
	case publish.DoSendBack:
		o.publish = PublishSentBack
		return ""
	case publish.DoReview, publish.DoWait:
		// On the reviewer dispatched now, or on the one the report has.
		o.phase, o.publish = record.PhaseReview, PublishReview
		release(publish.AwaitingReview)
		if o.to == note.Waiting {
			o.resumed(publish.AwaitingReview)
			o.summary = publish.AwaitingReview
			return ""
		}
		o.gate = held
		if step.Do == publish.DoWait {
			return publish.AwaitingReview
		}
		return ""
	}
	if o.to == note.Waiting {
		o.resumed("in review: " + o.pr) // a refused run the developer published: unblocked, then in review
	}
	o.moves(note.InReview, "in review: "+o.pr)
	o.phase, o.publish = record.PhasePublished, PublishDone
	return ""
}

// publishRun carries out what publish.Next says rec's run does next, and returns it: it reads the
// facts, asks, and dispatches an agent, or publishes the changes. It says in o what it pushed,
// opened, dispatched and filed. A gate's no is a *publish.Refusal. gated says that no reviewer is
// still awaited: the gates passed, or the response its review asks for could not be dispatched
// though no agent is at work. A report applied just now (o.report) has had no reviewer yet: the
// run is judged as awaiting, whatever phase an earlier report left on rec.
func (d under) publishRun(ctx context.Context, o *outcome, rec *record.Record, members []*record.Record, rep publish.Report, ask Ask) (step publish.Step, gated bool, err error) {
	p, err := d.open(ctx, rec)
	if err != nil {
		return step, false, err
	}
	facts, err := d.facts(ctx, p, rep.Changes)
	if err != nil {
		return step, false, err
	}
	if err := tampered(rec, facts); err != nil {
		return step, false, err
	}
	judged := rec // the record as publish.Next sees it
	if o.report != "" {
		judged = rec.Clone()
		judged.Reach(record.PhaseAwaiting, "", "")
	}
	atWork := o.report != "" || rec.State == note.InProgress // a report applied now moves it back there
	force := ask.Force
	if force && ask.Head != "" && facts.Top() != ask.Head {
		force = false
		o.warnings = append(o.warnings, "its changes are not the ones it was stopped for any more: the gates judged them again")
	}
	unread := facts // standing adds the review to them
	run, err := d.standing(ctx, judged, members, p, atWork, force, &facts)
	if err != nil {
		return step, false, err
	}
	if other := unconfirmed(publish.Next(run, facts, d.Publish(p.repo)).Forced, ask.Past); other != "" {
		o.warnings = append(o.warnings, "the "+other+" gate refuses it too, which was not confirmed: the gates judged it again")
		facts = unread
		if run, err = d.standing(ctx, judged, members, p, atWork, false, &facts); err != nil {
			return step, false, err
		}
	}
	asks := &asker{Deps: d.Deps, was: o.was, rec: rec, members: members, repo: p.repo, ask: ask, outcomes: rec.Decisions, warnings: &o.warnings}
	step, err = asks.next(ctx, run, &facts, d.Publish(p.repo), rep.Lessons, func() ([]publish.Conflict, error) {
		return d.conflicts(p, facts.Fork, facts.Top())
	})
	if step.Read != nil {
		o.round, o.items, o.notKept = step.Read.Round, step.Read.Items, step.Read.NotKept
	}
	if err != nil {
		return step, false, err
	}
	if step.Followups && len(rep.Followups) > 0 {
		// Those held back too: followUps leaves out what the record has.
		filed, warnings := d.followUps(ctx, judged, rep)
		o.followups = mergeFollowups(o.followups, filed)
		o.warnings = append(o.warnings, warnings...)
		judged = judged.Clone()
		judged.Followups = mergeFollowups(judged.Followups, filed)
	}

	switch step.Do {
	case publish.DoRework:
		agent, err := d.rework(ctx, judged, p.repo, *run.Stages.Rework, p.gitDir, facts.Fork, facts.Top(), rep.Lessons)
		if err != nil {
			return step, false, fmt.Errorf("dispatching the rework: %w", err)
		}
		o.agent = &agent
		if d.away(rec, rec.WS) {
			o.heads = headsOfChanges(facts)
		}
	case publish.DoRespond:
		agent, err := d.respond(ctx, judged, members, p.repo, step.Read.Items, step.Round)
		if err != nil {
			// The run is between two stages, and holds no slot, unless the reviewer still runs.
			var kept *dispatch.Kept
			return step, !errors.As(err, &kept) || !kept.Running(), fmt.Errorf("dispatching the response: %w", err)
		}
		o.agent = &agent
	case publish.DoReview:
		if o.reviewer, err = d.review(ctx, judged, members, p, *run.Stages.Review, step, rep.Changes, facts.Commits); err != nil {
			return step, false, err
		}
		o.round = step.Round
	case publish.DoSendBack:
		if err := d.sendBack(ctx, o, p, judged.ID, facts.Conflicts); err != nil {
			// As with a response, the run then holds no slot, unless the agent before still runs.
			var kept *dispatch.Kept
			return step, !errors.As(err, &kept) || !kept.Running(), fmt.Errorf("sending it back to be rebased: %w", err)
		}
		return step, true, nil
	case publish.DoRefuse:
		o.stage, o.reviewerStopped = step.Stage, step.ReviewerStopped
		o.refusal = run.Refused(*step.Refusal, facts, d.Publish(p.repo))
		return step, false, step.Refusal
	case publish.DoPublish:
		o.stage = step.Stage
		return step, true, d.deliver(ctx, o, p, judged, members, rep.Changes, facts, step.Forced, asks.outcomes, ask)
	}
	o.stage = step.Stage
	return step, false, nil
}

// unconfirmed is the first gate of forced that is not in past, "" for none, or with a nil past.
func unconfirmed(forced []publish.Refusal, past []string) string {
	if past == nil {
		return ""
	}
	for _, r := range forced {
		if !slices.Contains(past, r.Gate) {
			return r.Gate
		}
	}
	return ""
}

// project is the publisher's view of a run's project, its fetched commits in it.
type project struct {
	repo, owner, run string // owner/repo, its owner, and the name of the run's checkout
	// dir is the publisher's repository, a git project's own (publisher.go), which jj runs in, and
	// gitDir its git directory.
	dir, gitDir string
	jj          func(args ...string) (string, error)
	api         *ghstack.API
	// prefix is what the worker's names of its bookmarks have before them: a clone's are fetched
	// under qm/<run>/, a workspace's are the worker's own names.
	prefix        string
	trunk, base   string            // the default branch, and origin's head of it
	local, remote map[string]string // the bookmarks' heads, by name: the repository's, and origin's
}

// open fetches rec's run and origin into the publisher's repository of its project.
func (d under) open(ctx context.Context, rec *record.Record) (*project, error) {
	owner, name, run := dispatch.SplitCheckout(rec.WS)
	p := &project{repo: owner + "/" + name, owner: owner, run: run}
	checkout := d.Projects.Project(p.repo).Path
	switch {
	case checkout == "":
		return nil, errors.New("the project's checkout is not known")
	case d.GH == nil || d.JJ == nil || d.Git == nil:
		return nil, errors.New("jj, git and gh are needed to publish")
	}
	var err error
	if p.dir, err = d.publisherRepo(ctx, p.repo, checkout); err != nil {
		return nil, err
	}
	p.jj = func(args ...string) (string, error) {
		b, err := d.signingJJ(ctx, append([]string{"-R", p.dir, "--ignore-working-copy"}, args...)...)
		return string(b), err
	}
	from := dispatch.PlacedOf(rec, rec.WS)
	store, err := d.collect(from).Store(ctx)
	if err != nil {
		return nil, fmt.Errorf("the run's checkout: %w", err)
	}
	switch store {
	case environment.Gone:
		// Its bookmarks would be looked for among the project's own, where another's may have the name.
		return nil, fmt.Errorf("the run's checkout is gone: put %s back, or, when it was a workspace of the project, "+
			"whose repository still has the run's commits, push them by hand; a clone's went with it", rec.WS)
	case environment.Own:
		if err := d.fetchRun(ctx, checkout, p.dir, from); err != nil {
			return nil, fmt.Errorf("fetching the run's commits: %w", err)
		}
		p.prefix = "qm/" + run + "/"
	}
	p.api = ghstack.New(d.GH)
	if p.trunk, err = p.api.DefaultBranch(ctx, p.repo); err != nil {
		return nil, err
	}
	if _, err := p.jj("git", "fetch", "--remote", "origin"); err != nil {
		return nil, fmt.Errorf("fetching origin: %w", err)
	}
	// Trunk is origin's, never a local bookmark: in a workspace run the worker may have moved any.
	if p.remote, err = headsOf(p.jj, true); err != nil {
		return nil, err
	}
	if p.base = p.remote[p.trunk]; p.base == "" {
		return nil, fmt.Errorf("origin has no branch %s", p.trunk)
	}
	if p.local, err = headsOf(p.jj, false); err != nil {
		return nil, err
	}
	gitDir, err := p.jj("git", "root")
	if err != nil {
		return nil, err
	}
	p.gitDir = strings.TrimSpace(gitDir)
	return p, nil
}

// facts reads what the gates judge of changes, but for their review.
func (d under) facts(ctx context.Context, p *project, changes []publish.Change) (publish.Facts, error) {
	facts := publish.Facts{Trunk: p.trunk}
	// The fork point is the base the gates judge from: where the run's line leaves trunk's history,
	// which may be behind origin's head when trunk moved while the run worked.
	if len(changes) > 0 && p.local[p.prefix+changes[0].Bookmark] != "" {
		fork, err := p.jj("log", "--no-graph", "-r", "latest(fork_point("+p.base+" | "+p.local[p.prefix+changes[0].Bookmark]+") ~ root())", "-T", "commit_id")
		if err != nil {
			return facts, err
		}
		facts.Fork = strings.TrimSpace(fork)
	}
	below := facts.Fork
	for _, c := range changes {
		h := publish.Head{Bookmark: c.Bookmark, Commit: p.local[p.prefix+c.Bookmark]}
		if _, ok := p.remote[c.Bookmark]; ok {
			facts.Taken = append(facts.Taken, c.Bookmark)
		}
		if h.Commit != "" && below != "" { // "" with no fork point, which the gate refuses
			var err error
			if h.OnBelow, err = holds(p.jj, below+" & ::"+h.Commit); err != nil {
				return facts, err
			}
			if h.Ahead, err = holds(p.jj, h.Commit+" ~ ::"+below); err != nil {
				return facts, err
			}
			below = h.Commit
		}
		facts.Heads = append(facts.Heads, h)
	}
	if !facts.Whole() {
		return facts, nil
	}
	var err error
	if facts.Merges, err = holds(p.jj, "merges() & ("+facts.Fork+".."+facts.Top()+")"); err != nil {
		return facts, err
	}
	facts.Paths, facts.Lines, err = d.diffStat(ctx, p.gitDir, facts.Fork, facts.Top())
	return facts, err
}

// deliver publishes changes, past every gate: it rebases, formats, signs and pushes them, opens or
// updates their PRs, and sets o's. judged is the run's record with what this publishing did to it,
// forced the gates passed by force, and decisions those the run asked.
func (d under) deliver(ctx context.Context, o *outcome, p *project, judged *record.Record, members []*record.Record,
	changes []publish.Change, facts publish.Facts, forced []publish.Refusal, decisions []publish.Decision, ask Ask) error {
	jj, gitDir, prefix, base, local, remote := p.jj, p.gitDir, p.prefix, p.base, p.local, p.remote
	pol, below := d.Publish(p.repo), facts.Top()
	var err error
	for _, f := range forced {
		o.forced = append(o.forced, f.Gate)
	}

	// Only a run's first publish is rebased: an open PR's branch is never rewritten by one.
	if facts.Fork != base && len(facts.Taken) == 0 {
		if err := rebase(jj, facts.Fork, base, below, prefix+changes[len(changes)-1].Bookmark); err != nil {
			return err
		}
		if local, err = headsOf(jj, false); err != nil {
			return err
		}
	}
	if pol.Format != nil {
		if err := d.format(ctx, p.dir, judged, pol.Format, base, prefix, changes); err != nil {
			return err
		}
		if local, err = headsOf(jj, false); err != nil {
			return err
		}
	}
	refs := allowedRefs(judged, members)
	keep := publish.Keep{Refs: refs, Mentions: pol.Mentions, Coauthors: pol.Coauthors}
	// A later report is not rebased: when trunk moved, its commits still sit on the fork point.
	on := base
	if len(facts.Taken) != 0 {
		on = facts.Fork
	}
	moved, err := d.reusePublished(ctx, jj, gitDir, on, prefix, changes, local, remote, &keep)
	if err != nil {
		return err
	}
	if moved {
		if local, err = headsOf(jj, false); err != nil {
			return err
		}
	}
	// What origin has is published, signed then: rewriting or signing it again would remake it, and
	// signing the same commit again (an ed25519 signature is deterministic) jj refuses.
	unpublished := func() string {
		return base + ".." + local[prefix+changes[len(changes)-1].Bookmark] + ` ~ ::remote_bookmarks(remote=exact:"origin")`
	}
	// No conflicted commit is ever signed or pushed: a worker's, or one a rebase left.
	if conflicted, err := holds(jj, "conflicts() & ("+unpublished()+")"); err != nil {
		return err
	} else if conflicted {
		return &publish.Refusal{Gate: gateSign, Reason: "a commit to publish is conflicted"}
	}
	// A failure part way leaves some commits rewritten, unsigned and unpushed: the next try
	// rewrites the rest, and a rewritten one needs nothing more.
	if hasUnpub, err := holds(jj, unpublished()); err != nil {
		return err
	} else if hasUnpub {
		if err := d.rewrite(ctx, jj, unpublished(), &keep); err != nil {
			return err
		}
		if local, err = headsOf(jj, false); err != nil {
			return err
		}
		if _, err := jj("sign", "-r", unpublished()); err != nil {
			if signing.Unavailable(err.Error()) {
				return err // held, not refused
			}
			return &publish.Refusal{Gate: gateSign, Reason: firstLine(err.Error())}
		}
		if local, err = headsOf(jj, false); err != nil {
			return err
		}
	}

	o.signed = true

	// The last thing read before the first push, which cannot be taken back.
	if err := d.checkTickets(ctx, p.repo, judged, members); err != nil {
		return err
	}
	names := make([]string, len(changes))
	for i, c := range changes {
		names[i] = c.Bookmark
	}
	if err := d.recordBranches(ctx, o.was, ask, names); err != nil {
		return err
	}

	for _, c := range changes {
		head := local[prefix+c.Bookmark]
		if old, ok := remote[c.Bookmark]; ok && head == old {
			o.pushed = append(o.pushed, c.Bookmark)
			continue
		}
		args := []string{"--git-dir", gitDir, "push", "--porcelain", "origin"}
		if old, ok := remote[c.Bookmark]; ok {
			args = append(args, "--force-with-lease=refs/heads/"+c.Bookmark+":"+old)
		}
		if _, err := d.Git(ctx, append(args, head+":refs/heads/"+c.Bookmark)...); err != nil {
			return fmt.Errorf("pushing %s: %w", c.Bookmark, err)
		}
		o.pushed = append(o.pushed, c.Bookmark)
	}

	var numbers []int
	var prs []string
	baseBranch := p.trunk
	for i, c := range changes {
		body := publish.Body(c.Body, judged.ID, refs, forced...)
		if i == 0 { // the bottom PR is the record's
			listed, notKept := o.items, o.notKept
			if listed == nil {
				listed, notKept = judged.Recommendations, judged.AdviceNotKept
			}
			body = publish.WithRework(body, judged.Rework, private(judged, members))
			body = publish.WithDecisions(body, decisions, max(o.round, judged.ReviewRound))
			body = publish.WithRecommendations(body, judged.Earlier, listed, notKept)
			body = publish.WithFollowups(body, followupLinks(judged.Followups))
		}
		pr, err := upsertPR(ctx, p.api, p.repo, p.owner, c.Bookmark, baseBranch, publish.Title(c.Title), body)
		if err != nil {
			return err
		}
		numbers = append(numbers, pr.Number)
		prs = append(prs, pr.URL)
		baseBranch = c.Bookmark
	}
	if len(numbers) > 1 {
		if err := p.api.Stack(ctx, p.repo, numbers); err != nil {
			return err
		}
	}
	o.pr = prs[0]
	return nil
}

// checkTickets refuses to publish the run of rec, a Jira ticket's or a batch's with one among members, to
// repo when it is public: the repository was private when the run was dispatched, and may have been opened
// since (ADR 0034). One that cannot be read leaves the run awaiting. Nothing forces past it.
func (d Deps) checkTickets(ctx context.Context, repo string, rec *record.Record, members []*record.Record) error {
	for _, r := range append([]*record.Record{rec}, members...) {
		if !r.Ref.Jira() {
			continue
		}
		err := dispatch.CheckTicketRepo(ctx, d.Tracker, r.Ref, repo)
		if errors.Is(err, dispatch.ErrPublicRepo) {
			return &publish.Refusal{Gate: gateProject, Reason: err.Error()}
		}
		return err // one read answers for every ticket
	}
	return nil
}

// recordBranches adds names to the `branches` of was's record, before the first push.
func (d Deps) recordBranches(ctx context.Context, was *record.Record, ask Ask, names []string) error {
	_, _, err := d.update(ctx, was, ask, was.ID+" branches recorded", func(r *record.Record) error {
		r.Branches = mergeBranches(r.Branches, names)
		return nil
	})
	return err
}

// mergeBranches is had with every branch of pushed it lacks, in order.
func mergeBranches(had, pushed []string) []string {
	out := slices.Clone(had)
	for _, b := range pushed {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

// allowedRefs is the issues rec's run may close: its own ref and, for a batch, its members'.
func allowedRefs(rec *record.Record, members []*record.Record) publish.Refs {
	refs := publish.Refs{Own: rec.Ref}
	for _, m := range members {
		refs.Members = append(refs.Members, m.Ref)
	}
	return refs
}

// reusePublished matches a prefix of the run's commits against the branches origin already holds:
// a commit whose tree, parent's published counterpart, and message after publish.Message match
// origin's commit reuses that commit, so later reports do not re-sign or force-push unchanged
// changes. Any remaining commits are rebased onto the last matched published commit, and each
// bookmark sitting on a matched commit moves to its published counterpart. It updates keep with
// any resolved tracker.Me and reports whether any commit or bookmark moved.
func (d under) reusePublished(ctx context.Context, jj func(...string) (string, error), gitDir, base, prefix string,
	changes []publish.Change, local, remote map[string]string, keep *publish.Keep) (bool, error) {
	workerBelow, pubBelow := base, base
	var lastWorker, lastPub string
	type bookmarkMove struct{ name, to string }
	var moves []bookmarkMove

	for _, c := range changes {
		originHead := remote[c.Bookmark]
		if originHead == "" {
			break
		}
		onBelow, err := holds(jj, pubBelow+" & ::"+originHead)
		if err != nil {
			return false, err
		}
		if !onBelow {
			break
		}
		merges, err := holds(jj, "merges() & ("+pubBelow+".."+originHead+")")
		if err != nil {
			return false, err
		}
		if merges {
			break
		}
		workerHead := local[prefix+c.Bookmark]
		wCommits, err := commitsIn(jj, workerBelow, workerHead)
		if err != nil {
			return false, err
		}
		pCommits, err := commitsIn(jj, pubBelow, originHead)
		if err != nil {
			return false, err
		}
		matched := 0
		expectedParent := pubBelow
		for matched < len(wCommits) && matched < len(pCommits) {
			wID, pID := wCommits[matched], pCommits[matched]
			ok, err := d.samePublished(ctx, jj, gitDir, wID, pID, expectedParent, keep)
			if err != nil {
				return false, err
			}
			if !ok {
				break
			}
			lastWorker, lastPub = wID, pID
			expectedParent = pID
			matched++
		}
		if matched == len(wCommits) && workerHead != lastPub {
			moves = append(moves, bookmarkMove{name: prefix + c.Bookmark, to: lastPub})
		}
		if matched != len(wCommits) || len(wCommits) != len(pCommits) {
			break
		}
		workerBelow, pubBelow = workerHead, originHead
	}

	if lastWorker == "" || lastWorker == lastPub {
		return false, nil
	}
	top := local[prefix+changes[len(changes)-1].Bookmark]
	if lastWorker != top {
		if _, err := jj("rebase", "-s", "roots("+lastWorker+".."+top+")", "-o", lastPub); err != nil {
			return false, fmt.Errorf("rebasing onto published %s: %w", lastPub, err)
		}
	}
	for _, m := range moves {
		if _, err := jj("bookmark", "set", "--allow-backwards", "-r", m.to, "--", m.name); err != nil {
			return false, fmt.Errorf("moving %s to published %s: %w", m.name, m.to, err)
		}
	}
	return true, nil
}

// samePublished reports whether worker commit wID matches origin's commit pID: pID is a single-
// parent commit on expectedParent, and wID has the same commit id, or the same tree and the same
// description once filtered by publish.Message.
func (d under) samePublished(ctx context.Context, jj func(...string) (string, error), gitDir, wID, pID, expectedParent string, keep *publish.Keep) (bool, error) {
	pTree, pParents, err := d.commitTreeParents(ctx, gitDir, pID)
	if err != nil {
		return false, err
	}
	if len(pParents) != 1 || pParents[0] != expectedParent {
		return false, nil
	}
	if wID == pID {
		return true, nil
	}
	wTree, _, err := d.commitTreeParents(ctx, gitDir, wID)
	if err != nil {
		return false, err
	}
	if wTree != pTree {
		return false, nil
	}
	wDesc, err := jj("log", "--no-graph", "-r", wID, "-T", "description")
	if err != nil {
		return false, fmt.Errorf("reading commit %s: %w", wID, err)
	}
	pDesc, err := jj("log", "--no-graph", "-r", pID, "-T", "description")
	if err != nil {
		return false, fmt.Errorf("reading commit %s: %w", pID, err)
	}
	filtered, err := d.filterMessage(ctx, wDesc, keep)
	if err != nil {
		return false, err
	}
	return filtered == pDesc, nil
}

// filterMessage filters desc with publish.Message, resolving tracker.Me in keep.Mentions once
// when desc holds a mention.
func (d under) filterMessage(ctx context.Context, desc string, keep *publish.Keep) (string, error) {
	if publish.HasMention(desc) {
		var err error
		if keep.Mentions, err = d.resolveMe(ctx, keep.Mentions); err != nil {
			return "", err
		}
	}
	return publish.Message(desc, *keep), nil
}

// commitTreeParents returns commit id's git tree id and parent commit ids from gitDir.
func (d under) commitTreeParents(ctx context.Context, gitDir, id string) (string, []string, error) {
	b, err := d.Git(ctx, "--git-dir", gitDir, "log", "-n", "1", "--format=%T%n%P", id)
	if err != nil {
		return "", nil, fmt.Errorf("reading commit %s: %w", id, err)
	}
	tree, parents, _ := strings.Cut(strings.TrimRight(string(b), "\n"), "\n")
	return tree, strings.Fields(parents), nil
}

// commitsIn lists the commit ids of from..to oldest first.
func commitsIn(jj func(...string) (string, error), from, to string) ([]string, error) {
	out, err := jj("log", "--reversed", "--no-graph", "-r", from+".."+to, "-T", `commit_id ++ "\n"`)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// rewrite makes each commit of revs, the run's unpublished ones, the developer's before it is
// signed (spec §9.2): its message through publish.Message, and its author the jj config's user,
// the author date kept. A commit that needs neither keeps both. Children come first, as jj log
// lists them, so a rewrite only rebases commits already done and every id read stays valid.
// keep's mentions may name tracker.Me: it is resolved to the developer's login through gh, once,
// and only when a message holds a mention.
func (d under) rewrite(ctx context.Context, jj func(...string) (string, error), revs string, keep *publish.Keep) error {
	name, nerr := jj("config", "get", "user.name")
	email, eerr := jj("config", "get", "user.email")
	name, email = strings.TrimSpace(name), strings.TrimSpace(email)
	if nerr != nil || eerr != nil || name == "" || email == "" {
		return &publish.Refusal{Gate: gateSign, Reason: "jj's config has no user.name and user.email to author the commits"}
	}
	ids, err := jj("log", "--no-graph", "-r", revs, "-T", `commit_id ++ "\n"`)
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(ids) {
		// A name or an address holds no newline: jj refuses one in its config, and so does the
		// worker's, which wrote the commit.
		meta, err := jj("log", "--no-graph", "-r", id, "-T", `author.name() ++ "\n" ++ author.email() ++ "\n" ++ description`)
		if err != nil {
			return err
		}
		parts := strings.SplitN(meta, "\n", 3)
		if len(parts) < 3 {
			return fmt.Errorf("reading commit %s: %q", id, meta)
		}
		args := []string{"metaedit", "-r", id}
		if parts[0] != name || parts[1] != email {
			args = append(args, "--update-author")
		}
		msg, err := d.filterMessage(ctx, parts[2], keep)
		if err != nil {
			return err
		}
		if msg != parts[2] {
			args = append(args, "-m", msg)
		}
		if len(args) == 3 {
			continue
		}
		if _, err := jj(args...); err != nil {
			return fmt.Errorf("rewriting commit %s: %w", id, err)
		}
	}
	return nil
}

// resolveMe is logins with each tracker.Me, in any case, replaced by the developer's GitHub login.
func (d under) resolveMe(ctx context.Context, logins []string) ([]string, error) {
	me := func(l string) bool { return strings.EqualFold(l, tracker.Me) }
	if !slices.ContainsFunc(logins, me) {
		return logins, nil
	}
	b, err := d.GH(ctx, "api", "user", "--jq", ".login")
	if err != nil {
		return nil, fmt.Errorf("reading the developer's GitHub login: %w", err)
	}
	login := strings.TrimSpace(string(b))
	if login == "" {
		return nil, errors.New("reading the developer's GitHub login: gh returned none")
	}
	out := slices.Clone(logins)
	for i, l := range out {
		if me(l) {
			out[i] = login
		}
	}
	return out, nil
}

// headsOf maps each bookmark to its commit id: the local ones, or origin's. A conflicted one
// is left out. jj prints the names; no revset is built from them.
func headsOf(jj func(...string) (string, error), origin bool) (map[string]string, error) {
	args := []string{"bookmark", "list", "-T", `if(!remote && normal_target, name ++ "\t" ++ normal_target.commit_id() ++ "\n")`}
	if origin {
		args = []string{"bookmark", "list", "--remote", "origin", "-T",
			`if(remote == "origin" && normal_target, name ++ "\t" ++ normal_target.commit_id() ++ "\n")`}
	}
	text, err := jj(args...)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		if name, id, ok := strings.Cut(l, "\t"); ok {
			out[name] = id
		}
	}
	return out, nil
}

// holds reports whether revset, built from commit ids only, holds a commit.
func holds(jj func(...string) (string, error), revset string) (bool, error) {
	out, err := jj("log", "--no-graph", "--limit", "1", "-r", revset, "-T", `commit_id ++ "\n"`)
	return strings.TrimSpace(out) != "", err
}

// rebase moves the run's line, fork..top, onto base, origin's trunk head. The line moves whole, or, when any commit of
// it would be conflicted, is moved back onto fork, where jj's conflicts cancel out: the worker's
// trees on their old base, for bosun's unblock pass to hand the PR's conflict to a worker: a run is only
// published so when it is not to be sent back for it (conflict.go). bookmark
// is the top change's local bookmark, read again once the line moved.
func rebase(jj func(...string) (string, error), fork, base, top, bookmark string) error {
	if _, err := jj("rebase", "-s", "roots("+fork+".."+top+")", "-o", base); err != nil {
		return fmt.Errorf("rebasing onto %s: %w", base, err)
	}
	local, err := headsOf(jj, false)
	if err != nil {
		return err
	}
	line := base + ".." + local[bookmark]
	conflicted, err := holds(jj, "conflicts() & ("+line+")")
	if err != nil || !conflicted {
		return err
	}
	if _, err := jj("rebase", "-s", "roots("+line+")", "-o", fork); err != nil {
		return fmt.Errorf("moving a conflicted rebase back onto %s: %w", fork, err)
	}
	return nil
}

// diffStat reads the paths the changes touch and the lines they add and remove, from fork, their
// fork point with trunk, to top, with git's numstat on the project's store: NUL-separated and with
// renames split into a deletion and an addition, so a path moved out of a denied directory
// counts too. No external diff or textconv runs.
func (d under) diffStat(ctx context.Context, gitDir, fork, top string) ([]runlog.ChangedPath, int, error) {
	b, err := d.Git(ctx, "--git-dir", gitDir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z",
		fork, top)
	if err != nil {
		return nil, 0, err
	}
	var paths []runlog.ChangedPath
	lines := 0
	for _, rec := range strings.Split(string(b), "\x00") {
		added, rest, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		removed, path, ok := strings.Cut(rest, "\t")
		if !ok {
			continue
		}
		c := runlog.ChangedPath{Path: path, Binary: added == "-"}
		if !c.Binary {
			if c.Added, err = strconv.Atoi(added); err == nil {
				c.Removed, err = strconv.Atoi(removed)
			}
			if err != nil {
				return nil, 0, fmt.Errorf("git's numstat of %q: %w", path, err)
			}
		}
		paths = append(paths, c)
		lines += c.Added + c.Removed
	}
	return paths, lines, nil
}

// errNoPublisherDir is a run on another machine with nowhere here for its commits' working copies.
var errNoPublisherDir = errors.New("no state directory for the working copies of a run on another machine: set HOME or XDG_STATE_HOME")

// scratch adds to the jj repository project a workspace called name at rev, in dir, made anew, and
// returns a cleanup that forgets it and abandons its working-copy commit; dir is the caller's to remove.
func (d under) scratch(ctx context.Context, project, name, dir, rev string) (done func(), err error) {
	jj := func(args ...string) (string, error) {
		b, err := d.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		return string(b), err
	}
	if err := signing.Retry(ctx, func() error {
		// A crashed run's, or a first try's that half made it.
		_, _ = jj("workspace", "forget", name)
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		_, err := d.JJ(ctx, "-R", project, "workspace", "add", "--name", name, "-r", rev, dir)
		return err
	}); err != nil {
		return nil, err
	}
	return func() {
		id, err := jj("log", "--no-graph", "-r", name+"@", "-T", "commit_id")
		_, _ = jj("workspace", "forget", name)
		if err == nil && strings.TrimSpace(id) != "" {
			_, _ = jj("abandon", strings.TrimSpace(id))
		}
	}, nil
}

// format runs the project's formatter, argv, on each change, bottom first, in a scratch jj
// workspace of the change made beside rec's checkout (in PublisherDir for one on another machine), and squashes its edits into the change.
// `{trunk}` in a word is a scratch workspace of trunk, so the formatter is configured from merged
// code, never from the change. A formatter that fails is a refusal.
func (d under) format(ctx context.Context, project string, rec *record.Record, argv []string, base, prefix string, changes []publish.Change) error {
	if d.Format == nil {
		return &publish.Refusal{Gate: gateFormat, Reason: "no formatter runner"}
	}
	owner, repo, run := dispatch.SplitCheckout(rec.WS)
	beside := filepath.Dir(rec.WS)
	if d.away(rec, rec.WS) { // that is a path of the other machine's
		if d.PublisherDir == "" {
			return errNoPublisherDir
		}
		beside = filepath.Join(d.PublisherDir, ".format", owner, repo)
	}
	// The run may have no checkout on the host, nor a directory for one.
	if err := os.MkdirAll(beside, 0o755); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(beside, "."+run+"-publish-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	jj := func(args ...string) (string, error) {
		b, err := d.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		return string(b), err
	}
	checkout := func(what, rev string) (string, func(), error) {
		dir := filepath.Join(scratch, what)
		done, err := d.scratch(ctx, project, "qm-publish-"+run+"-"+what, dir, rev)
		return dir, done, err
	}
	words := argv
	for _, w := range argv {
		if strings.Contains(w, "{trunk}") {
			dir, done, err := checkout("trunk", base)
			if err != nil {
				return err
			}
			defer done()
			words = make([]string, len(argv))
			for i, a := range argv {
				words[i] = strings.ReplaceAll(a, "{trunk}", dir)
			}
			break
		}
	}
	for i, c := range changes {
		local, err := headsOf(jj, false)
		if err != nil {
			return err
		}
		dir, done, err := checkout(strconv.Itoa(i+1), local[prefix+c.Bookmark])
		if err != nil {
			return err
		}
		if err := d.Format(ctx, dir, words); err != nil {
			done()
			return &publish.Refusal{Gate: gateFormat, Reason: fmt.Sprintf("%s: %s", c.Bookmark, firstLine(err.Error()))}
		}
		_, err = d.signingJJ(ctx, "-R", dir, "squash", "--use-destination-message")
		done()
		if err != nil {
			return err
		}
	}
	return nil
}

// firstLine is s's first line, for a summary, with its last line when it has more: jj puts the
// root cause of an error last, under "Caused by:".
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	first, rest, ok := strings.Cut(s, "\n")
	if !ok {
		return clip(first, 200)
	}
	return clip(first, 200) + " (" + clip(strings.TrimSpace(rest[strings.LastIndex(rest, "\n")+1:]), 200) + ")"
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// pull is a PR as the API returns it.
type pull struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Base   struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// upsertPR opens the PR of head on base, or updates the open one head has: its title and body,
// and its base only when it differs (PATCHing an unchanged base makes GitHub start a second
// pull_request CI run alongside the push's synchronize run). Every value is passed as a raw
// field (-f), never read from a file.
func upsertPR(ctx context.Context, api *ghstack.API, repo, owner, head, base, title, body string) (pull, error) {
	open, err := ghstack.List[pull](ctx, api, "repos/"+repo+"/pulls?state=open&head="+url.QueryEscape(owner+":"+head))
	if err != nil {
		return pull{}, err
	}
	args := []string{"api", "--method", "POST", "repos/" + repo + "/pulls", "-f", "head=" + head, "-f", "base=" + base}
	if len(open) > 0 {
		args = []string{"api", "--method", "PATCH", "repos/" + repo + "/pulls/" + strconv.Itoa(open[0].Number)}
		if open[0].Base.Ref != base {
			args = append(args, "-f", "base="+base)
		}
	}
	b, err := api.Run(ctx, append(args, "-f", "title="+title, "-f", "body="+body)...)
	if err != nil {
		return pull{}, fmt.Errorf("the PR of %s: %w", head, err)
	}
	var p pull
	if err := json.Unmarshal(b, &p); err != nil || p.Number == 0 || p.URL == "" {
		return pull{}, fmt.Errorf("the PR of %s: gh returned no number and URL", head)
	}
	return p, nil
}
