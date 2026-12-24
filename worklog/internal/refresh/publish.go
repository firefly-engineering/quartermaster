package refresh

import (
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
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/signing"
)

// The publisher (spec §9.2, ADR 0025) publishes a sandboxed run's reported changes from outside
// the sandbox: it fetches them, judges them with publish.Check, formats them with the project's
// trunk formatter, signs them with the developer's jj config, pushes each under the name the
// worker reported and opens or updates one PR each. No model runs in it, and nothing of the
// worker's runs: jj and git read the commits as data, from the project, never from the clone,
// and never from a checkout of the worker's tree, except the formatter's scratch checkouts.

// RefusedPrefix starts the summary of a record whose run the publisher refused; attention lists it.
const RefusedPrefix = "publish refused:"

// HeldPrefix starts the summary of a record whose run's publish was held for the signing agent.
const HeldPrefix = "publish held:"

// The gates the publisher refuses at outside publish.Check's.
const (
	gateProject = "project"
	gateFormat  = "format"
	gateSign    = "sign"
)

// published is what one publishing pushed and opened, bottom of the stack first.
type published struct {
	branches []string // pushed; set as each push succeeds, so a later failure still records them
	prs      []string // the PRs' URLs
	forced   []string // gate names passed by `--force`, in gate order; nil when none
	reviewer string   // the pane of the reviewer dispatched as the verdict gate waits (publish.review)
}

// publishApply is a publishing's part of a move: the branches it pushed, the bottom PR, and the
// record's publish value after it ("" published, awaiting or refused).
type publishApply struct {
	was      string // the record's publish value when read
	report   string // the record's report hash when read
	branches []string
	pr       string
	publish  string
	held     string   // why the publish was held (the signing agent's failure); "" when not held
	summary  string   // the summary to write without a transition (a held publish); "" for none
	ok       bool     // true when this publish succeeded, so forced replaces r.Forced (nil clears it)
	forced   []string // gates passed by `--force`; nil when none
	stale    bool     // the record changed before its branch names were recorded; skip Apply
	pane     string   // a reviewer dispatched: its pane, the record's from then
}

// recordChangedError is returned when the record changed before the publisher could record its
// branch names: nothing was pushed, and the run is skipped for the next refresh to retry.
type recordChangedError struct{ reason string }

func (e *recordChangedError) Error() string { return e.reason }

// publishMove publishes changes, a report's, for rec and plans the record's change: IN_REVIEW
// with the bottom PR once published, WAITING with the refusal when a gate refuses. A failure
// that is no refusal (a fetch, a record that changed before its branches were recorded, a push,
// GitHub) leaves the record awaiting for the next refresh; reason says why, and m.pub.stale is
// true when the record changed before recording so Apply skips it without touching the record.
// A signing agent that would not sign holds the publish: the record's publish value stays.
// m is the move so far: the report's, or none.
// A report applied in this move (m.rep) has had no reviewer yet: publishRun judges its run as
// awaiting whatever publish state an earlier report left.
func (g *gatherer) publishMove(ctx context.Context, m move, rec *record.Record, changes []Change, tool string, force bool) (move, string) {
	res, err := g.publishRun(ctx, rec, m.rep != nil, changes, tool, force)
	m.pub = &publishApply{was: rec.Publish, report: rec.Report, branches: res.branches}
	var refusal *publish.Refusal
	var changed *recordChangedError
	switch {
	case errors.As(err, &refusal) && refusal.Pending:
		// The verdict gate waits: on the reviewer dispatched now, or on the one the report has.
		m.pub.publish, m.Publish = record.PublishReview, record.PublishReview
		if res.reviewer == "" {
			return m, refusal.Reason
		}
		m.pub.pane = res.reviewer
		return m, ""
	case errors.As(err, &refusal):
		m = m.transition(note.Waiting, RefusedPrefix+" "+refusal.Error())
		m.pub.publish, m.Publish = record.PublishRefused, record.PublishRefused
		return m, ""
	case errors.As(err, &changed):
		m.pub.stale = true
		return m, "publish: " + changed.Error() + "; retried next refresh"
	case err != nil && signing.Unavailable(err.Error()):
		// Held: the record stays as it was, or awaiting when this move applies its report,
		// with its summary naming the hold.
		held := "signing failed: " + signing.Line(err.Error())
		summary := HeldPrefix + " " + held
		m.To, m.state = m.from.String(), m.from
		m.Summary, m.Publish = summary, "held"
		m.pub.publish = rec.Publish
		if m.rep != nil {
			m.pub.publish = record.PublishAwaiting
		}
		m.pub.held, m.pub.summary = held, summary
		return m, summary + "; retried next refresh"
	case err != nil:
		m.pub.publish, m.Publish = record.PublishAwaiting, record.PublishAwaiting
		return m, "publish: " + err.Error() + "; retried next refresh"
	}
	m = m.transition(note.InReview, "in review: "+res.prs[0])
	m.PR, m.pub.pr = res.prs[0], res.prs[0]
	m.Publish = "published"
	m.Branches = res.branches
	m.Forced = res.forced
	m.pub.ok = true
	m.pub.forced = res.forced
	return m, ""
}

// mergeBranches is had with every branch of pushed it lacks, in order.
func mergeBranches(had, pushed []string) []string {
	out := append([]string(nil), had...)
	for _, b := range pushed {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

// publishRun publishes changes of rec's run, rec as stored. A gate's no is a *publish.Refusal.
// fresh says the report was applied in this move: the verdict gate then judges the run as
// awaiting, whatever publish state an earlier report left on rec.
func (g *gatherer) publishRun(ctx context.Context, rec *record.Record, fresh bool, changes []Change, tool string, force bool) (published, error) {
	var out published
	owner, name, run := dispatch.SplitCheckout(rec.WS)
	repo := owner + "/" + name
	project := g.Projects.Project(repo).Path
	switch {
	case project == "":
		return out, errors.New("the project's checkout is not known")
	case g.GH == nil || g.JJ == nil || g.Git == nil:
		return out, errors.New("jj, git and gh are needed to publish")
	case g.Store == nil || g.Date == "":
		return out, errors.New("a record store and date are needed to publish")
	}
	// Every jj command below runs in the publisher's repository: a git project's own (publisher.go).
	checkout := project
	project, err := g.publisherRepo(ctx, repo, checkout)
	if err != nil {
		return out, err
	}
	jj := func(args ...string) (string, error) {
		b, err := g.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		return string(b), err
	}
	// A clone's bookmarks are fetched under qm/<run>/; a workspace's are the worker's own names.
	prefix := ""
	if dispatch.IsClone(rec.WS) {
		if err := g.fetchRun(ctx, checkout, project, rec.WS, run); err != nil {
			return out, fmt.Errorf("fetching the run's commits: %w", err)
		}
		prefix = "qm/" + run + "/"
	}
	api := ghstack.New(g.GH)
	trunk, err := api.DefaultBranch(ctx, repo)
	if err != nil {
		return out, err
	}
	if _, err := jj("git", "fetch", "--remote", "origin"); err != nil {
		return out, fmt.Errorf("fetching origin: %w", err)
	}
	// Trunk is origin's, never a local bookmark: in a workspace run the worker may have moved any.
	remote, err := headsOf(jj, true)
	if err != nil {
		return out, err
	}
	base := remote[trunk]
	if base == "" {
		return out, fmt.Errorf("origin has no branch %s", trunk)
	}
	local, err := headsOf(jj, false)
	if err != nil {
		return out, err
	}

	facts := publish.Facts{Trunk: trunk}
	// The fork point is the base the gates judge from: where the run's line leaves trunk's history,
	// which may be behind origin's head when trunk moved while the run worked.
	if len(changes) > 0 && local[prefix+changes[0].Bookmark] != "" {
		fork, err := jj("log", "--no-graph", "-r", "latest(fork_point("+base+" | "+local[prefix+changes[0].Bookmark]+") ~ root())", "-T", "commit_id")
		if err != nil {
			return out, err
		}
		facts.Fork = strings.TrimSpace(fork)
	}
	below, complete := facts.Fork, facts.Fork != ""
	for _, c := range changes {
		h := publish.Head{Bookmark: c.Bookmark, Commit: local[prefix+c.Bookmark]}
		if _, ok := remote[c.Bookmark]; ok {
			facts.Taken = append(facts.Taken, c.Bookmark)
		}
		if h.Commit == "" {
			complete = false
		} else if below != "" { // "" with no fork point, which the gate refuses
			if h.OnBelow, err = holds(jj, below+" & ::"+h.Commit); err != nil {
				return out, err
			}
			if h.Ahead, err = holds(jj, h.Commit+" ~ ::"+below); err != nil {
				return out, err
			}
			below = h.Commit
		}
		facts.Heads = append(facts.Heads, h)
	}
	gitDir, err := jj("git", "root")
	if err != nil {
		return out, err
	}
	gitDir = strings.TrimSpace(gitDir)
	if complete {
		if facts.Merges, err = holds(jj, "merges() & ("+facts.Fork+".."+below+")"); err != nil {
			return out, err
		}
		if facts.Paths, facts.Lines, err = g.diffStat(ctx, gitDir, facts.Fork, below); err != nil {
			return out, err
		}
	}
	pol := g.Publish(repo)
	judged := rec // the record as the verdict gate sees it
	if fresh {
		r := *rec
		r.Publish = record.PublishAwaiting
		judged = &r
	}
	if pol.Review && complete {
		if err := g.verdictFacts(ctx, &facts, judged, repo, run); err != nil {
			return out, err
		}
	}
	r, forced := publish.Check(facts, publish.Policy{Publish: pol, Published: rec.Branches, Force: force})
	if r != nil {
		if r.Pending {
			if out.reviewer, err = g.review(ctx, judged, repo, jj, gitDir, base, below, changes, facts.Commits); err != nil {
				return out, err
			}
		}
		return out, r
	}
	for _, f := range forced {
		out.forced = append(out.forced, f.Gate)
	}

	// Only a run's first publish is rebased: an open PR's branch is never rewritten by one.
	if facts.Fork != base && len(facts.Taken) == 0 {
		if err := rebase(jj, facts.Fork, base, below, prefix+changes[len(changes)-1].Bookmark); err != nil {
			return out, err
		}
		if local, err = headsOf(jj, false); err != nil {
			return out, err
		}
	}
	if pol.Format != nil {
		if err := g.format(ctx, project, rec.WS, pol.Format, base, prefix, changes); err != nil {
			return out, err
		}
		if local, err = headsOf(jj, false); err != nil {
			return out, err
		}
	}
	refs := g.allowedRefs(rec)
	keep := publish.Keep{Refs: refs, Mentions: pol.Mentions, Coauthors: pol.Coauthors}
	// A later report is not rebased: when trunk moved, its commits still sit on the fork point.
	on := base
	if len(facts.Taken) != 0 {
		on = facts.Fork
	}
	moved, err := g.reusePublished(ctx, jj, gitDir, on, prefix, changes, local, remote, &keep)
	if err != nil {
		return out, err
	}
	if moved {
		if local, err = headsOf(jj, false); err != nil {
			return out, err
		}
	}
	// What origin has is published, signed then: rewriting or signing it again would remake it, and
	// signing the same commit again (an ed25519 signature is deterministic) jj refuses.
	unpublished := func() string {
		return base + ".." + local[prefix+changes[len(changes)-1].Bookmark] + ` ~ ::remote_bookmarks(remote=exact:"origin")`
	}
	// No conflicted commit is ever signed or pushed: a worker's, or one a rebase left.
	if conflicted, err := holds(jj, "conflicts() & ("+unpublished()+")"); err != nil {
		return out, err
	} else if conflicted {
		return out, &publish.Refusal{Gate: gateSign, Reason: "a commit to publish is conflicted"}
	}
	// A failure part way leaves some commits rewritten, unsigned and unpushed: the next try
	// rewrites the rest, and a rewritten one needs nothing more.
	if hasUnpub, err := holds(jj, unpublished()); err != nil {
		return out, err
	} else if hasUnpub {
		if err := g.rewrite(ctx, jj, unpublished(), &keep); err != nil {
			return out, err
		}
		if local, err = headsOf(jj, false); err != nil {
			return out, err
		}
		if _, err := jj("sign", "-r", unpublished()); err != nil {
			if signing.Unavailable(err.Error()) {
				return out, err // held, not refused
			}
			return out, &publish.Refusal{Gate: gateSign, Reason: firstLine(err.Error())}
		}
		if local, err = headsOf(jj, false); err != nil {
			return out, err
		}
	}

	names := make([]string, len(changes))
	for i, c := range changes {
		names[i] = c.Bookmark
	}
	if err := g.recordBranches(ctx, rec, tool, names); err != nil {
		return out, err
	}

	for _, c := range changes {
		head := local[prefix+c.Bookmark]
		if old, ok := remote[c.Bookmark]; ok && head == old {
			out.branches = append(out.branches, c.Bookmark)
			continue
		}
		args := []string{"--git-dir", gitDir, "push", "--porcelain", "origin"}
		if old, ok := remote[c.Bookmark]; ok {
			args = append(args, "--force-with-lease=refs/heads/"+c.Bookmark+":"+old)
		}
		if _, err := g.Git(ctx, append(args, head+":refs/heads/"+c.Bookmark)...); err != nil {
			return out, fmt.Errorf("pushing %s: %w", c.Bookmark, err)
		}
		out.branches = append(out.branches, c.Bookmark)
	}

	var numbers []int
	baseBranch := trunk
	for i, c := range changes {
		body := publish.Body(c.Body, rec.ID, refs, forced...)
		if i == 0 { // the bottom PR is the record's
			body = publish.WithFollowups(body, followupLinks(rec.Followups))
		}
		p, err := upsertPR(ctx, api, repo, owner, c.Bookmark, baseBranch, publish.Title(c.Title), body)
		if err != nil {
			return out, err
		}
		numbers = append(numbers, p.Number)
		out.prs = append(out.prs, p.URL)
		baseBranch = c.Bookmark
	}
	if len(numbers) > 1 {
		if err := api.Stack(ctx, repo, numbers); err != nil {
			return out, err
		}
	}
	return out, nil
}

// recordBranches adds names to rec's `branches` (merged with those it has) in one engine
// mutation before the first push, only while the record still matches what was read: same state,
// ref, marker, report hash, publish state, and (when WAITING) summary. If the record changed
// meanwhile, nothing is written and a *recordChangedError says why.
func (g *gatherer) recordBranches(ctx context.Context, rec *record.Record, tool string, names []string) error {
	_, err := g.Store.Mutate(ctx, g.Date, tool, func(tx *record.Tx) (string, error) {
		r, err := tx.Get(rec.ID)
		if errors.Is(err, record.ErrNotFound) {
			return "", &recordChangedError{"it is gone since refresh read it"}
		}
		if err != nil {
			return "", err
		}
		if r.State != rec.State {
			return "", &recordChangedError{fmt.Sprintf("it moved from %s to %s since refresh read it", rec.State, r.State)}
		}
		if rec.State == note.Waiting && r.Summary != rec.Summary {
			return "", &recordChangedError{"its summary changed since refresh read it"}
		}
		if rec.Ref != (note.Ref{}) && r.Ref.String() != rec.Ref.String() {
			return "", &recordChangedError{fmt.Sprintf("its ref changed from %s since refresh read it", rec.Ref)}
		}
		if r.WS != rec.WS || r.Pane != rec.Pane {
			return "", &recordChangedError{"its marker changed since refresh read it"}
		}
		if r.Report != rec.Report {
			return "", &recordChangedError{"its report changed since refresh read it"}
		}
		if r.Publish != rec.Publish {
			return "", &recordChangedError{"its publish state changed since refresh read it"}
		}
		merged := mergeBranches(r.Branches, names)
		if !slices.Equal(merged, r.Branches) {
			r.Branches = merged
			if err := tx.Update(r); err != nil {
				return "", err
			}
		}
		return rec.ID + " branches recorded", nil
	})
	return err
}

// allowedRefs is the issues rec's run may close: its own ref and, for a batch, its members'.
func (g *gatherer) allowedRefs(rec *record.Record) publish.Refs {
	refs := publish.Refs{Own: rec.Ref}
	for _, m := range g.members[rec.ID] {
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
func (g *gatherer) reusePublished(ctx context.Context, jj func(...string) (string, error), gitDir, base, prefix string,
	changes []Change, local, remote map[string]string, keep *publish.Keep) (bool, error) {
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
			ok, err := g.samePublished(ctx, jj, gitDir, wID, pID, expectedParent, keep)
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
func (g *gatherer) samePublished(ctx context.Context, jj func(...string) (string, error), gitDir, wID, pID, expectedParent string, keep *publish.Keep) (bool, error) {
	pTree, pParents, err := g.commitTreeParents(ctx, gitDir, pID)
	if err != nil {
		return false, err
	}
	if len(pParents) != 1 || pParents[0] != expectedParent {
		return false, nil
	}
	if wID == pID {
		return true, nil
	}
	wTree, _, err := g.commitTreeParents(ctx, gitDir, wID)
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
	filtered, err := g.filterMessage(ctx, wDesc, keep)
	if err != nil {
		return false, err
	}
	return filtered == pDesc, nil
}

// filterMessage filters desc with publish.Message, resolving tracker.Me in keep.Mentions once
// when desc holds a mention.
func (g *gatherer) filterMessage(ctx context.Context, desc string, keep *publish.Keep) (string, error) {
	if publish.HasMention(desc) {
		var err error
		if keep.Mentions, err = g.resolveMe(ctx, keep.Mentions); err != nil {
			return "", err
		}
	}
	return publish.Message(desc, *keep), nil
}

// commitTreeParents returns commit id's git tree id and parent commit ids from gitDir.
func (g *gatherer) commitTreeParents(ctx context.Context, gitDir, id string) (string, []string, error) {
	b, err := g.Git(ctx, "--git-dir", gitDir, "log", "-n", "1", "--format=%T%n%P", id)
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
func (g *gatherer) rewrite(ctx context.Context, jj func(...string) (string, error), revs string, keep *publish.Keep) error {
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
		msg, err := g.filterMessage(ctx, parts[2], keep)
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
func (g *gatherer) resolveMe(ctx context.Context, logins []string) ([]string, error) {
	me := func(l string) bool { return strings.EqualFold(l, tracker.Me) }
	if !slices.ContainsFunc(logins, me) {
		return logins, nil
	}
	b, err := g.GH(ctx, "api", "user", "--jq", ".login")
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
// trees on their old base, for bosun's unblock pass to hand the PR's conflict to a worker. bookmark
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
func (g *gatherer) diffStat(ctx context.Context, gitDir, fork, top string) ([]string, int, error) {
	b, err := g.Git(ctx, "--git-dir", gitDir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z",
		fork, top)
	if err != nil {
		return nil, 0, err
	}
	var paths []string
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
		paths = append(paths, path)
		for _, n := range []string{added, removed} {
			if v, err := strconv.Atoi(n); err == nil { // "-" for a binary file
				lines += v
			}
		}
	}
	return paths, lines, nil
}

// format runs the project's formatter, argv, on each change, bottom first, in a scratch jj
// workspace of the change made beside the run's checkout, and squashes its edits into the change.
// `{trunk}` in a word is a scratch workspace of trunk, so the formatter is configured from merged
// code, never from the change. A formatter that fails is a refusal.
func (g *gatherer) format(ctx context.Context, project, ws string, argv []string, base, prefix string, changes []Change) error {
	if g.Format == nil {
		return &publish.Refusal{Gate: gateFormat, Reason: "no formatter runner"}
	}
	_, _, run := dispatch.SplitCheckout(ws)
	scratch, err := os.MkdirTemp(filepath.Dir(ws), "."+run+"-publish-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	jj := func(args ...string) (string, error) {
		b, err := g.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		return string(b), err
	}
	// checkout adds a workspace named qm-publish-<run>-<what> at rev, and returns its directory
	// and a cleanup that forgets it and abandons its working-copy commit.
	checkout := func(what, rev string) (string, func(), error) {
		wsName := "qm-publish-" + run + "-" + what
		dir := filepath.Join(scratch, what)
		if err := signing.Retry(ctx, func() error {
			// A crashed run's, or a first try's that half made it.
			_, _ = jj("workspace", "forget", wsName)
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			_, err := g.JJ(ctx, "-R", project, "workspace", "add", "--name", wsName, "-r", rev, dir)
			return err
		}); err != nil {
			return "", nil, err
		}
		return dir, func() {
			id, err := jj("log", "--no-graph", "-r", wsName+"@", "-T", "commit_id")
			_, _ = jj("workspace", "forget", wsName)
			if err == nil && strings.TrimSpace(id) != "" {
				_, _ = jj("abandon", strings.TrimSpace(id))
			}
		}, nil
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
		if err := g.Format(ctx, dir, words); err != nil {
			done()
			return &publish.Refusal{Gate: gateFormat, Reason: fmt.Sprintf("%s: %s", c.Bookmark, firstLine(err.Error()))}
		}
		_, err = g.signingJJ(ctx, "-R", dir, "squash", "--use-destination-message")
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

// PublishOne publishes the run of rec, awaiting publication, a review or refused, as refresh
// would, and past the deny, size and verdict gates when force is set: `worklog publish` (spec
// §9.2). Its report is read again from the checkout and must be the one applied. members are a
// batch's, whose refs its text may close too. The plan holds the record's change; a failure that
// is no refusal is an error, and changes nothing but what it pushed.
func (r Reconciler) PublishOne(ctx context.Context, rec *record.Record, members []*record.Record, force bool) (Plan, error) {
	switch {
	case r.Publish == nil:
		return Plan{}, errors.New("publishing is not configured")
	case !rec.AwaitsPublisher() && rec.Publish != record.PublishRefused:
		return Plan{}, fmt.Errorf("%s is not awaiting publication", rec.ID)
	case rec.WS == "":
		return Plan{}, fmt.Errorf("%s has no checkout", rec.ID)
	}
	g := &gatherer{Reconciler: r, members: map[string][]*record.Record{rec.ID: members}}
	read := g.readReport(ctx, rec.WS, "")
	switch {
	case read.reason != "":
		return Plan{}, errors.New(read.reason)
	case read.rep.Hash != rec.Report || read.rep.State != ReportInReview:
		return Plan{}, errors.New("the report changed since refresh applied it")
	}
	m := move{Applied: Applied{Item: rec.ID, From: rec.State.String(), To: rec.State.String()}, from: rec.State, state: rec.State,
		kind: rec.Kind, summary: rec.Summary, pane: rec.Pane, ws: rec.WS}
	if rec.Ref != (note.Ref{}) {
		m.Ref = rec.Ref.String()
	}
	m, reason := g.publishMove(ctx, m, rec, read.rep.Changes, "publish", force)
	if reason != "" {
		return Plan{skipped: []Skipped{{Item: rec.ID, Ref: m.Ref, Reason: reason}}}, errors.New(reason)
	}
	return Plan{moves: []move{m}}, nil
}
