package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Reviews is what the unblock step reads of GitHub; *automerge.GitHub is one.
type Reviews interface {
	OpenPRs(ctx context.Context, repo string) ([]automerge.Open, error)
	Checks(ctx context.Context, repo, sha string) ([]automerge.Check, error)
	Comments(ctx context.Context, repo string, n int) ([]automerge.Comment, error)
	// Mergeable is false when PR n conflicts with its base, nil while GitHub has not computed it.
	Mergeable(ctx context.Context, repo string, n int) (*bool, error)
}

// Agents is what the unblock step reads of rex.
type Agents interface {
	// Statuses maps the pane of every agent rex runs to its status: working, blocked, idle, done.
	Statuses(ctx context.Context) (map[string]string, error)
}

// The Part that records what each unblock acted on. It is the note's own memory of the evidence
// already handled, so a pass needs nothing outside the note, the trackers and rex (ADR 0003).
const (
	PartKind  = "Agent batch"
	PartTitle = "Unblocked"
	PartIcon  = "🔄"
)

// partHeader opens the Part. The list under it is read back: one line per piece of evidence.
const partHeader = "bosun re-dispatched these items to fix what their PRs lack, once per piece of evidence. " +
	"Each line below is one it has handled: delete it to have bosun act on it again."

// MaxUnblocksPerDay caps how often one item is unblocked in a day: past it the evidence is not
// being fixed by more rounds, and the developer should look.
const MaxUnblocksPerDay = 3

// stuckSummary is the summary of the transition to WAITING that an item over the cap gets.
var stuckSummary = fmt.Sprintf("%s unblocked %d times today", vocab.StuckPrefix, MaxUnblocksPerDay)

// evidence is what a PR lacks that bosun has not yet acted on.
type evidence struct {
	sha      string // the head the checks ran on
	checks   []string
	comments []automerge.Comment
	conflict string // the base the PR conflicts with, "" for none
}

func (e evidence) none() bool { return len(e.checks) == 0 && len(e.comments) == 0 && e.conflict == "" }

// checkKey and commentKey name a piece of evidence, as the Part records it. A red check is the
// check's name on one head: the same check red again on the same head is the same evidence, and
// a new head (a push) makes it new. A comment is its permalink.
func checkKey(name, sha string) string { return "check `" + name + "` @ " + sha }
func commentKey(url string) string     { return "comment " + url }

// conflictKey names a PR's conflict with its base on one head: the same head still conflicting is
// the same evidence, and a push makes it new.
func conflictKey(sha string) string { return "conflict @ " + sha }

// below is the chain of open PRs under pr in its stack, nearest first: the PR whose head is pr's
// base, then the one under it, and so on. A fork's PR is no one's base.
func below(opens []automerge.Open, pr automerge.Open) []automerge.Open {
	var out []automerge.Open
	for cur, seen := pr, map[int]bool{pr.Number: true}; ; {
		i := slices.IndexFunc(opens, func(o automerge.Open) bool { return o.Head == cur.Base && !o.Fork })
		if i < 0 || seen[opens[i].Number] {
			return out
		}
		cur = opens[i]
		seen[cur.Number] = true
		out = append(out, cur)
	}
}

// conflicts reports whether pr's conflict with its base is evidence, from the mergeability of pr
// and of the PRs under it (under, from below): GitHub's mergeable, nil while not computed. A draft
// is none; nor is a PR with a conflicting one under it, since the lowest conflicting PR of a stack
// is the one to fix. wait reports a mergeability not yet computed that would decide it: the next
// tick reads it again.
func conflicts(pr automerge.Open, under []automerge.Open, mergeable map[int]*bool) (yes, wait bool) {
	if pr.Draft {
		return false, false
	}
	m := mergeable[pr.Number]
	if m == nil {
		return false, true
	}
	if *m {
		return false, false
	}
	for _, o := range under {
		switch m := mergeable[o.Number]; {
		case m == nil:
			return false, true
		case !*m:
			return false, false
		}
	}
	return true, false
}

// recordLine is the line of the Part that records key as handled for item id.
func recordLine(id, key string) string { return "- " + id + " " + key }

// dispatchLine is the line that opens the record of the nth unblock dispatch of item id, ahead of
// the evidence lines of that dispatch. A dispatch may handle several pieces of evidence, so the
// evidence lines alone cannot count dispatches. Parts written before this line existed have
// none, and read as no dispatches counted.
func dispatchLine(id string, n int) string { return "- " + id + " unblock " + strconv.Itoa(n) }

// unblocksToday is how many times item id was unblocked, by the dispatch lines of handled.
func unblocksToday(handled map[string]bool, id string) int { return countLines(handled, id, "unblock") }

// countLines is how many dispatch lines of verb handled holds for item id.
func countLines(handled map[string]bool, id, verb string) int {
	prefix := "- " + id + " " + verb + " "
	n := 0
	for l := range handled {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			if _, err := strconv.Atoi(rest); err == nil {
				n++
			}
		}
	}
	return n
}

// handledLines is the set of record lines in the bodies of the Parts titled title that hold what
// was handled for repo.
func handledLines(parts []worklog.Part, repo, title string) map[string]bool {
	h := map[string]bool{}
	for _, p := range parts {
		if p.Repo != repo || p.Kind != PartKind || p.Title != title {
			continue
		}
		for _, l := range strings.Split(p.Body, "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "- ") {
				h[l] = true
			}
		}
	}
	return h
}

// newEvidence is what is red on a PR's head sha, or said on it, that the record of item id
// (handled, from handledLines) does not hold. A red check run twice, or both a run and a status,
// of one name is one piece.
//
// conflict is the base the PR conflicts with, "" for none: evidence once per head.
func newEvidence(id, sha string, checks []automerge.Check, comments []automerge.Comment, conflict string, handled map[string]bool) evidence {
	e := evidence{sha: sha}
	if conflict != "" && !handled[recordLine(id, conflictKey(sha))] {
		e.conflict = conflict
	}
	for _, c := range checks {
		if c.Red() && !slices.Contains(e.checks, c.Name) && !handled[recordLine(id, checkKey(c.Name, sha))] {
			e.checks = append(e.checks, c.Name)
		}
	}
	for _, c := range comments {
		if !handled[recordLine(id, commentKey(c.URL))] {
			e.comments = append(e.comments, c)
		}
	}
	return e
}

// lines are the record lines of e for item id.
func (e evidence) lines(id string) []string {
	var out []string
	for _, n := range e.checks {
		out = append(out, recordLine(id, checkKey(n, e.sha)))
	}
	for _, c := range e.comments {
		out = append(out, recordLine(id, commentKey(c.URL)))
	}
	if e.conflict != "" {
		out = append(out, recordLine(id, conflictKey(e.sha)))
	}
	return out
}

// prWork is one of a record's PRs that lacks something: the evidence, and the branches of the
// record's PRs stacked on it, lowest first.
type prWork struct {
	pr      automerge.Open
	ev      evidence
	stacked []string
}

// instruction is what the re-dispatched agent is told, after the item's own prompt: the PR, then
// what to fix.
func (e evidence) instruction(prURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your pull request %s needs more work, in this checkout, on its branch.", prURL)
	e.needs(&b)
	if e.conflict != "" {
		e.rebase(&b, "its branch", "the rewritten branch", "this PR's branch")
	}
	b.WriteString("\n\nWhen the PR is green, merges cleanly and the comments are answered, move the item back to IN_REVIEW.")
	return b.String()
}

// stackInstruction is instruction for a record with several open PRs: each PR that needs work
// with what it needs, in the order of works, bottom of the stack first.
func stackInstruction(works []prWork) string {
	var b strings.Builder
	b.WriteString("Your pull requests below need more work, in this checkout, each on its own branch. They are listed bottom of the stack first.")
	for _, w := range works {
		fmt.Fprintf(&b, "\n\n## %s (branch `%s`)", w.pr.URL, w.pr.Head)
		w.ev.needs(&b)
		if w.ev.conflict == "" {
			continue
		}
		branch := "its branch `" + w.pr.Head + "`"
		approved := "the branch `" + w.pr.Head + "`"
		if len(w.stacked) > 0 {
			above := "`" + strings.Join(w.stacked, "`, `") + "`"
			branch += ", and every branch stacked on it (" + above + "),"
			approved = "these branches (`" + w.pr.Head + "`, " + above + ")"
		}
		w.ev.rebase(&b, branch, "what you rewrote", approved)
	}
	b.WriteString("\n\nWhen every PR is green, merges cleanly, has its comments answered and is published again, " +
		"move the item back to IN_REVIEW. In a run told below to write a report, list one change for each of " +
		"your branches, bottom of the stack first, not only the ones named here.")
	return b.String()
}

// needs writes the failing checks and the new comments of e.
func (e evidence) needs(b *strings.Builder) {
	if len(e.checks) > 0 {
		b.WriteString("\n\nThese checks are failing on its head " + e.sha + ": ")
		for i, n := range e.checks {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("`" + n + "`")
		}
		b.WriteString(". Read why they failed (`gh pr checks`, `gh run view --log-failed`), fix the cause and push.")
	}
	if len(e.comments) > 0 {
		b.WriteString("\n\nThese review comments are new:\n")
		for _, c := range e.comments {
			fmt.Fprintf(b, "\n- %s (%s, by %s)", c.URL, c.Kind, c.By)
		}
		b.WriteString("\n\nAddress each one and push. Answer in its thread: do not leave a new comment of your own on the PR's conversation.")
	}
}

// rebase writes what to do about e's conflict: branch names what to rebase, rewritten what to
// push, and approved what the developer's approval to rewrite covers.
func (e evidence) rebase(b *strings.Builder, branch, rewritten, approved string) {
	fmt.Fprintf(b, "\n\nIt conflicts with its base `%s`. Rebase %s onto the base's current head "+
		"(jj: `jj rebase` onto `%s@origin`), never a merge of the base into the branch. "+
		"Resolve each conflict keeping both sides' intent, and say in the PR when two intents contradict. "+
		"Then run the project's gates and push %s, or, in a run told below to write a report, commit it: the publisher pushes. "+
		"This is the developer's approval to rewrite %s, for this rebase only.", e.conflict, branch, e.conflict, rewritten, approved)
}

// recorder keeps one project's Part of handled evidence, as the note has it and as this pass
// has grown it.
type recorder struct {
	title   string
	n       int // the Part's number
	body    string
	written bool // the note has the Part: a write rewrites it
}

// recorderFor is repo's Part titled title: the note's when it has one, else one opening with
// header under the first number no Part of the project takes.
func recorderFor(parts []worklog.Part, repo, title, header string) *recorder {
	rec := &recorder{title: title, n: 1}
	for _, p := range parts {
		if p.Repo != repo {
			continue
		}
		if p.Kind == PartKind && p.Title == title {
			return &recorder{title: title, n: p.N, body: p.Body, written: true}
		}
		rec.n = max(rec.n, p.N+1)
	}
	rec.body = header + "\n"
	return rec
}

// add appends lines to the Part and writes it whole.
func (rec *recorder) add(ctx context.Context, notes Notes, repo string, lines []string) error {
	body := strings.TrimRight(rec.body, "\n")
	if !rec.written {
		body += "\n"
	}
	body += "\n" + strings.Join(lines, "\n")
	next := *rec
	next.body, next.written = body, true
	if err := notes.WritePart(ctx, next.part(repo)); err != nil {
		return err
	}
	*rec = next
	return nil
}

// part is the Part as rec holds it, in repo's section.
func (rec *recorder) part(repo string) worklog.Part {
	return worklog.Part{Repo: repo, N: rec.n, Kind: PartKind, Title: rec.title, Icon: PartIcon, Body: rec.body}
}

// running reports whether the agent in the pane of at is working or blocked: the states spec §9.2 never
// dispatches over. The worklog refuses such a dispatch too; knowing here keeps the pass from
// calling GitHub for it, or reporting it as an attempt. The agents are this machine's: of a pane on another,
// whose id may be another pane's here, nothing is known, and the worklog's refusal alone holds.
func (r *run) running(ctx context.Context, at vocab.Marker) (bool, error) {
	if !r.sees(at) {
		return false, nil
	}
	if r.statuses == nil {
		s, err := r.Agents.Statuses(ctx)
		if err != nil {
			return false, fmt.Errorf("rex: %w", err)
		}
		r.statuses = s
	}
	st := r.statuses[at.Pane]
	return st == rex.Working || st == rex.Blocked, nil
}

// sees reports whether bosun can ask rex about the pane of at.
func (r *run) sees(at vocab.Marker) bool {
	return at.Pane != "" && at.PaneMachine == "" && r.Agents != nil
}

// unblock is step 2 of ADR 0015, before any pick: it re-dispatches `fresh`, into its own
// checkout, each `IN_REVIEW` item of the opted-in projects with a PR that has a red check, a
// review comment or a conflict the Part of handled evidence does not hold. It takes and returns the slots, so what it
// leaves is what the picks share.
//
// An `IN_REVIEW` item holds no slot: its idle agent is not running. An unblock moves it to
// `IN_PROGRESS`, so each takes one slot of the global cap and one of its project's, and is held
// back, to be tried next pass, when either is full, or its environment is, or is not prepared for the
// project. A dispatch that fails
// still takes its slot, unless that environment, or a worker still running, is what refused it. It never starts a second agent in a checkout: the worklog closes the
// first one's tab, and refuses while that agent is working or blocked.
func (r *run) unblock(ctx context.Context, repos []string, left slots) slots {
	r.pruneWatched()
	for _, repo := range repos {
		var items []worklog.Item
		for _, it := range r.day.Items {
			if it.Repo == repo && it.State == vocab.InReview && it.Marker().Ws != "" {
				if rit, held := r.gate.holds(repo, it.Tier); held {
					r.sayHeldItem(repo, it, rit)
					r.reach(repo, freshWanted)
					continue // a due ritual covers its agent's login
				}
				if why, held := r.quotaHolds(repo, it.Tier); held {
					r.sayQuotaItem(repo, it, why)
					r.reach(repo, freshWanted)
					continue // no channel that may run its tier has headroom
				}
				if r.runPreflightHolds(repo, it.Tier, it.Marker()) {
					r.reach(repo, freshWanted)
					continue // its agent could not be launched
				}
				items = append(items, it)
			}
		}
		if len(items) == 0 {
			continue
		}
		r.unblockProject(ctx, repo, items, &left)
	}
	return left
}

// watchKey names an item's PR in the backoff state.
func watchKey(repo, id string) string { return watchPrefix + repo + " ^" + id }

const watchPrefix = "unblock "

// pruneWatched drops from the backoff state the unblock refs no longer watched: those of an item
// that is not IN_REVIEW with a checkout, or of a project that has no dispatch table. A ref held
// back by a cap, a ritual or its project being Held is still watched.
func (r *run) pruneWatched() {
	watched := map[string]bool{}
	for _, it := range r.day.Items {
		if it.State == vocab.InReview && it.Marker().Ws != "" && slices.Contains(r.opted, it.Repo) {
			watched[watchKey(it.Repo, it.ID)] = true
		}
	}
	r.Backoff.Prune(func(k string) bool { return !strings.HasPrefix(k, watchPrefix) || watched[k] })
}

// readFingerprint is what a check of a PR read: its head, labels, check states, and its comments'
// count and latest one. Any difference is a change.
func readFingerprint(pr automerge.Open, checks []automerge.Check, comments []automerge.Comment, mergeable *bool) string {
	m := "unknown"
	if mergeable != nil {
		m = strconv.FormatBool(*mergeable)
	}
	parts := []string{pr.HeadSHA, strings.Join(pr.Labels, "\n"), m}
	for _, c := range checks {
		parts = append(parts, c.Name+"="+c.Why+"/"+strconv.FormatBool(c.Green))
	}
	parts = append(parts, strconv.Itoa(len(comments)))
	if n := len(comments); n > 0 {
		parts = append(parts, comments[n-1].URL)
	}
	return backoff.Fingerprint(parts...)
}

func (r *run) unblockProject(ctx context.Context, repo string, items []worklog.Item, left *slots) {
	if r.Reviews == nil {
		r.reach(repo, freshWanted)
		return // gh is not available: the picks report it for the project's issues
	}
	var opens []automerge.Open
	var loaded bool
	merge := map[int]*bool{} // by PR number, as read this pass
	handled := handledLines(r.day.Parts, repo, PartTitle)
	rec := recorderFor(r.day.Parts, repo, PartTitle, partHeader)
	for _, it := range items {
		key := watchKey(repo, it.ID)
		if !r.Backoff.Due(key) {
			continue // unchanged at its last check: not due, and no call is made for it
		}
		busy, err := r.running(ctx, it.Marker())
		if err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: unblock: %w", repo, err))
			return
		}
		if busy {
			r.reach(repo, freshWanted) // what its PRs lack is not read
			continue                   // its worker is still on it
		}
		if !loaded {
			var err error
			if opens, err = r.Reviews.OpenPRs(ctx, repo); err != nil {
				r.fail(repo, fmt.Errorf("dispatch: %s: unblock: %w", repo, err))
				return
			}
			loaded = true
		}
		prs := recordPRs(r.day.Items, repo, it, opens)
		if len(prs) == 0 {
			r.Backoff.Observe(key, backoff.Fingerprint("no open PR"))
			continue // no open PR yet, or they are merged or closed
		}
		works, fingerprint, wait, err := r.lacking(ctx, repo, it.ID, opens, prs, merge, handled)
		if err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: unblock ^%s: %w", repo, it.ID, err))
			continue
		}
		if len(works) == 0 {
			if wait { // a mergeability not computed yet is read again next tick
				r.reach(repo, freshWanted)
			} else {
				r.Backoff.Observe(key, fingerprint)
			}
			continue
		}
		// What follows acts on the evidence, or fails and leaves the item due next tick.
		r.Backoff.Observe(key, fingerprint)
		r.Backoff.Forget(key)
		done := unblocksToday(handled, it.ID)
		if done >= MaxUnblocksPerDay {
			waiting, err := r.Notes.Transition(ctx, it.ID, vocab.Waiting, stuckSummary)
			if err != nil {
				r.fail(repo, fmt.Errorf("dispatch: %s: unblock ^%s: moving it to WAITING: %w", repo, it.ID, err))
				continue
			}
			r.byID[it.ID] = waiting
			if err := r.say(fmt.Sprintf("dispatch: %s: ^%s %s: moved to WAITING", repo, it.ID, stuckSummary)); err != nil {
				r.report(err)
			}
			continue
		}
		r.reach(repo, freshWanted)
		if left.global <= 0 || left.project[repo] <= 0 {
			continue // a cap is full: the evidence waits for a slot, and the item is due next pass
		}
		if waits := r.awaits(repo, ""); waits != nil {
			waits.add("^" + it.ID)
			continue // its environment is not prepared for the project
		}
		if r.environmentFull(repo, "") {
			continue
		}
		r.takeSlot(left, repo, it.ID)
		var instruction string
		if len(prs) == 1 {
			instruction = works[0].ev.instruction(works[0].pr.URL)
		} else {
			instruction = stackInstruction(works)
		}
		if err := r.Notes.DispatchWith(ctx, it.ID, worklog.Fresh, instruction); err != nil {
			if errors.Is(err, worklog.ErrClaimed) {
				// The record moved since the read (merged, dropped, taken): not bosun's to unblock.
				if err := r.say(fmt.Sprintf("dispatch: %s: unblock ^%s skipped: it was claimed or finished meanwhile", repo, it.ID)); err != nil {
					r.report(err)
				}
				continue
			}
			if errors.Is(err, worklog.ErrRunning) {
				// Its pane is where bosun does not look (sees): skipped without a word, as a busy one here is.
				r.giveSlot(left, repo)
				continue
			}
			if errors.Is(err, worklog.ErrFull) {
				r.giveSlot(left, repo)
				r.waitsOnEnvironment(repo, "", err)
				continue
			}
			if errors.Is(err, worklog.ErrNotReady) {
				r.giveSlot(left, repo)
				if !r.waitsOnItsMachine(repo, it.ID, err) {
					r.waitsOnTemplate(repo, err, "^"+it.ID)
				}
				continue
			}
			if errors.Is(err, worklog.ErrBusy) {
				// Its checkout ties it to one machine, so it says nothing of where the picks may go.
				r.giveSlot(left, repo)
				r.waitsOnMachines(repo, err)
				continue
			}
			r.fail(repo, fmt.Errorf("dispatch: %s: unblock ^%s stays IN_REVIEW: %w", repo, it.ID, err))
			continue
		}
		// A dispatch answers with no record, so it is read back, for what the picks say of it. The
		// unblock itself succeeded, so a failed read is reported without failing the project.
		if rec, ok, err := r.Notes.Record(ctx, worklog.RecordBy{ID: it.ID}); err != nil {
			r.report(fmt.Errorf("dispatch: %s: ^%s was unblocked but its record could not be read back: %w", repo, it.ID, err))
		} else if ok {
			r.byID[it.ID] = rec
		}
		r.changed()
		r.reach(repo, freshStarts)
		lines := []string{dispatchLine(it.ID, done+1)}
		said := make([]string, len(works))
		for i, w := range works {
			lines = append(lines, w.ev.lines(it.ID)...)
			said[i] = w.ev.describe(w.pr.URL)
		}
		if err := r.say(fmt.Sprintf("dispatch: %s: unblocked ^%s: %s", repo, it.ID, strings.Join(said, " | "))); err != nil {
			r.report(err)
		}
		if err := rec.add(ctx, r.Notes, repo, lines); err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: ^%s was unblocked but the note has no record of it, so the next pass may unblock it again: %w", repo, it.ID, err))
			continue
		}
		r.keepPart(rec.part(repo))
		for _, l := range lines {
			handled[l] = true
		}
	}
}

// recordPRs are the open PRs, of the repo itself, of item it: those on the branches its record
// holds (the publisher's), bottom of the stack first. With none recorded, a batch's are on its
// members' branches, and any other item's on the branch its checkout is named for (spec §9.2).
func recordPRs(items []worklog.Item, repo string, it worklog.Item, opens []automerge.Open) []automerge.Open {
	branches := it.Branches
	if len(branches) == 0 && it.Kind == vocab.KindBatch {
		for _, m := range items {
			if m.Batch == it.ID && m.Repo == repo {
				if b := worklog.RefBranch(m.Ref, repo); b != "" {
					branches = append(branches, b)
				}
			}
		}
	}
	if len(branches) == 0 {
		branches = []string{vocab.CheckoutBranch(it.Marker().Ws)}
	}
	var prs []automerge.Open
	for _, b := range branches {
		if i := slices.IndexFunc(opens, func(o automerge.Open) bool { return o.Head == b && !o.Fork }); i >= 0 {
			prs = append(prs, opens[i])
		}
	}
	slices.SortStableFunc(prs, func(a, b automerge.Open) int { return len(below(opens, a)) - len(below(opens, b)) })
	return prs
}

// lacking reads each of prs, the open PRs of item id. It returns those with evidence not handled,
// what was read of all of them as one backoff fingerprint, and whether a mergeability not
// computed yet would decide one of them.
func (r *run) lacking(ctx context.Context, repo, id string, opens, prs []automerge.Open, merge map[int]*bool, handled map[string]bool) (works []prWork, fingerprint string, wait bool, err error) {
	var read []string
	for _, pr := range prs {
		checks, err := r.Reviews.Checks(ctx, repo, pr.HeadSHA)
		if err != nil {
			return nil, "", false, err
		}
		comments, err := r.Reviews.Comments(ctx, repo, pr.Number)
		if err != nil {
			return nil, "", false, err
		}
		under, err := r.mergeability(ctx, repo, opens, pr, merge)
		if err != nil {
			return nil, "", false, err
		}
		conflict, waiting := conflicts(pr, under, merge)
		wait = wait || waiting
		base := ""
		if conflict {
			base = pr.Base
		}
		read = append(read, readFingerprint(pr, checks, comments, merge[pr.Number]))
		ev := newEvidence(id, pr.HeadSHA, checks, comments, base, handled)
		if ev.none() {
			continue
		}
		w := prWork{pr: pr, ev: ev}
		for _, o := range prs {
			if slices.ContainsFunc(below(opens, o), func(u automerge.Open) bool { return u.Number == pr.Number }) {
				w.stacked = append(w.stacked, o.Head)
			}
		}
		works = append(works, w)
	}
	return works, backoff.Fingerprint(read...), wait, nil
}

// mergeability reads into merge the mergeability of pr and, when pr conflicts, of the PRs under
// it in its stack, which it returns. A PR read already this pass is not read again.
func (r *run) mergeability(ctx context.Context, repo string, opens []automerge.Open, pr automerge.Open, merge map[int]*bool) ([]automerge.Open, error) {
	read := func(o automerge.Open) error {
		if _, ok := merge[o.Number]; ok {
			return nil
		}
		m, err := r.Reviews.Mergeable(ctx, repo, o.Number)
		if err == nil {
			merge[o.Number] = m
		}
		return err
	}
	if pr.Draft {
		return nil, nil
	}
	if err := read(pr); err != nil {
		return nil, err
	}
	if m := merge[pr.Number]; m == nil || *m {
		return nil, nil
	}
	under := below(opens, pr)
	for _, o := range under {
		if err := read(o); err != nil {
			return nil, err
		}
		if m := merge[o.Number]; m == nil || !*m {
			break // the rest cannot change the verdict
		}
	}
	return under, nil
}

// describe is the pass's line about what e is: "<pr>: failing lint, test; 2 new comments".
func (e evidence) describe(prURL string) string {
	var parts []string
	if len(e.checks) > 0 {
		parts = append(parts, "failing "+strings.Join(e.checks, ", "))
	}
	if n := len(e.comments); n > 0 {
		parts = append(parts, fmt.Sprintf("%d new review comment(s)", n))
	}
	if e.conflict != "" {
		parts = append(parts, "conflicts with "+e.conflict)
	}
	return prURL + ": " + strings.Join(parts, "; ")
}
