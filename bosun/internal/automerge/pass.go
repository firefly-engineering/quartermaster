package automerge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Notes is the worklog as the pass uses it, through its CLI: the project's records, and where
// a merge is written, the journal's Part when it has one for the project, else the records.
type Notes interface {
	Project(ctx context.Context, repo string) (worklog.Project, error)
	WritePart(ctx context.Context, p worklog.Part) error
	// Transition moves a record to state with summary; to its own state, it rewrites only the
	// summary.
	Transition(ctx context.Context, id, to, summary string) (worklog.Item, error)
}

// Part is how a merge is written to the note.
const (
	partKind  = "Land"
	partTitle = "Auto-merged"
	partIcon  = "✅"
)

// Pass is one merge pass over the configured projects.
type Pass struct {
	GitHub *GitHub
	// GitHubFor, when set, gives the GitHub that reads and merges each project, in place of GitHub.
	GitHubFor ByProject
	// Linear reads the issue of a Linear-dispatched branch; nil when no Linear workspace is
	// configured, which leaves such a PR's issue unread and its stack held.
	Linear tracker.Tracker
	// Jira reads the ticket of a Jira-dispatched branch; nil when no Jira site is configured.
	Jira tracker.Tracker
	// Beadwork reads the task of a branch named like a private task, in a project with a private
	// tracker; nil when bw is not available, which leaves such a PR's task unread and its stack
	// held.
	Beadwork tracker.Tracker
	Notes    Notes
	Out      io.Writer // one line per decision
	// Events is where the pass reports a project's failure (package events); nil keeps none.
	Events events.Sink
	// Held is the projects this pass leaves alone, as their GitHub identity's rate-limit budget is low:
	// nothing of them is read or merged, their stacks stay watched and their events stay as they are.
	Held map[string]bool
	// Backoff spaces out re-reading a stack that stayed unchanged (package backoff); nil reads
	// every stack every pass.
	Backoff *backoff.Store
	// Changed, when set, is told of a merge, which keeps bosun active (docs/bosun.md, "Pace").
	Changed func()
}

// watchPrefix starts the key of a stack in the backoff state, followed by its repo and name.
const watchPrefix = "merge "

func watchKey(repo string, s Stack) string { return watchPrefix + repo + " " + stackName(s) }

// Run merges, for each project with an auto_merge policy, the stack that qualifies; a project
// without one is never touched. At most one stack is merged per project and pass: a merge
// changes what the others sit on, so they wait for the next pass and its fresh reads. An
// error on one project is returned, joined with the others', after every project has run.
func (p Pass) Run(ctx context.Context, projects map[string]config.Project) error {
	if p.Events == nil {
		p.Events = events.Discard
	}
	// A project that has no policy no longer watches its stacks.
	p.Backoff.Prune(func(k string) bool {
		repo, ok := strings.CutPrefix(k, watchPrefix)
		if !ok {
			return true
		}
		repo, _, _ = strings.Cut(repo, " ")
		return projects[repo].AutoMerge != nil
	})
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(projects)) {
		pol := projects[repo].AutoMerge
		if pol == nil || p.Held[repo] {
			continue
		}
		err := p.project(ctx, repo, *pol, projects[repo])
		if err == nil {
			p.Events.Clear(events.Error, repo)
			continue
		}
		p.Events.Raise(events.PassFailed("auto-merge", repo, err))
		errs = append(errs, fmt.Errorf("auto-merge %s: %w", repo, err))
	}
	return errors.Join(errs...)
}

func (p Pass) say(format string, args ...any) { _, _ = fmt.Fprintf(p.Out, format+"\n", args...) }

func (p Pass) project(ctx context.Context, repo string, pol config.AutoMerge, proj config.Project) error {
	if p.GitHubFor != nil {
		p.GitHub = p.GitHubFor(repo)
	}
	note, err := p.Notes.Project(ctx, repo)
	if err != nil {
		return err
	}
	def, err := p.GitHub.DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	opens, err := p.GitHub.OpenPRs(ctx, repo)
	if err != nil {
		return err
	}
	stacks, skipped := Stacks(opens, def)
	for _, s := range skipped {
		p.say("%s: %s", repo, s)
	}
	// A stack that is gone (merged, closed, or changed in membership) is no longer watched.
	watched := map[string]bool{}
	for _, s := range stacks {
		watched[watchKey(repo, s)] = true
	}
	p.Backoff.Prune(func(k string) bool {
		return !strings.HasPrefix(k, watchPrefix+repo+" ") || watched[k]
	})
	var errs []error
	for _, s := range stacks {
		key := watchKey(repo, s)
		if !p.Backoff.Due(key) {
			continue // unchanged at its last read: not due, and no call is made for it
		}
		vs, err := p.evaluate(ctx, repo, pol, proj, note, s)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stackName(s), err))
			continue
		}
		if !Qualifies(vs) {
			p.Backoff.Observe(key, fingerprint(s, vs))
			p.say("%s: %s held: %s", repo, stackName(s), strings.Join(Held(vs), "; "))
			continue
		}
		p.Backoff.Observe(key, fingerprint(s, vs))
		p.Backoff.Forget(key)
		if err := p.merge(ctx, repo, note, s, vs); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stackName(s), err))
		}
		break
	}
	return errors.Join(errs...)
}

// evaluate gates every PR of s. A stack with a PR that is not bosun's is judged on that gate
// alone: no call is spent reading the rest of a stack that is no concern of ours.
func (p Pass) evaluate(ctx context.Context, repo string, pol config.AutoMerge, proj config.Project, note worklog.Project, s Stack) ([]Verdict, error) {
	// A PR of an IN_REVIEW record, or a branch from a batch's checkout, is watched as a
	// dispatch's branch is: its head counts as one.
	branches, refs := maps.Clone(note.Branches), maps.Clone(note.Refs)
	if branches == nil {
		branches = map[string]bool{}
	}
	if refs == nil {
		refs = map[string]string{}
	}
	for _, o := range s {
		if ref, ok := note.PRs[o.Number]; ok {
			branches[o.Head] = true
			if ref != "" && refs[o.Head] == "" {
				refs[o.Head] = ref
			}
		}
		if _, _, ok := matchBatch(note.Batches, o.Head); ok {
			branches[o.Head] = true
		}
	}
	foreign := false
	vs := make([]Verdict, len(s))
	for i, o := range s {
		pr := PR{Number: o.Number, Head: o.Head, Fork: o.Fork}
		vs[i] = Verdict{PR: pr}
		if why := fail(GateDispatched, pol, branches, pr); why != "" {
			vs[i].Failed = []Failure{{Gate: GateDispatched, Reason: why}}
			foreign = true
		}
	}
	if foreign {
		return vs, nil
	}
	notNative := ""
	if len(s) > 1 {
		numbers := make([]int, len(s))
		for i, o := range s {
			numbers[i] = o.Number
		}
		native, err := p.GitHub.NativeStack(ctx, repo, numbers)
		if err != nil {
			return nil, err
		}
		if !native {
			notNative = "not an open GitHub native stack of exactly " + stackName(s) + ": merging the top would not merge into the default branch"
		}
	}
	for i, o := range s {
		pr, err := p.GitHub.Load(ctx, repo, o)
		if err != nil {
			return nil, fmt.Errorf("#%d: %w", o.Number, err)
		}
		pr.NotNative = notNative
		if _, ok := IssueOf(o.Head); !ok {
			p.readIssue(ctx, repo, proj, &pr, refs[o.Head], note.Batches)
		}
		vs[i] = Evaluate(pol, branches, pr)
	}
	return vs, nil
}

// merge merges s through its top PR and records it: as the "Auto-merged" Part when today's
// journal has a section for the project, else on each PR's record, as its summary (the journal
// is optional, and bosun never makes one). A record that fails to say so is an error that says
// the merge happened.
func (p Pass) merge(ctx context.Context, repo string, note worklog.Project, s Stack, vs []Verdict) error {
	top := s.Top()
	if err := p.GitHub.Merge(ctx, repo, top.Number); err != nil {
		return err
	}
	p.say("%s: merged %s", repo, stackName(s))
	if p.Changed != nil {
		p.Changed()
	}
	where := "the note has no Part"
	if !note.Section {
		where = "the records say nothing of it"
	}
	var body strings.Builder
	fmt.Fprintf(&body, "bosun merged %s with merge-async on #%d; to undo, revert the merge commits, top first.\n", stackName(s), top.Number)
	shas := map[int]string{}
	for i := len(vs) - 1; i >= 0; i-- {
		pr := vs[i].PR
		sha, err := p.GitHub.MergeCommit(ctx, repo, pr.Number)
		if err != nil {
			return fmt.Errorf("merged, but %s: %w", where, err)
		}
		shas[pr.Number] = sha
		gates := make([]string, len(vs[i].Passed))
		for j, g := range vs[i].Passed {
			gates[j] = string(g)
		}
		fmt.Fprintf(&body, "- [%s#%d](%s) — passed %s; revert `%s`\n", repo, pr.Number, pr.URL, strings.Join(gates, ", "), sha)
	}
	if note.Section {
		err := p.Notes.WritePart(ctx, worklog.Part{Repo: repo, N: note.NextPart, Kind: partKind, Title: partTitle, Icon: partIcon, Body: strings.TrimSuffix(body.String(), "\n")})
		if err != nil {
			return fmt.Errorf("merged, but %s: %w", where, err)
		}
		return nil
	}
	var errs []error
	done := map[string]bool{}
	record := func(w worklog.Watch, summary string) {
		done[w.ID] = true
		if _, err := p.Notes.Transition(ctx, w.ID, w.State, summary); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", w.ID, err))
		}
	}
	for _, o := range s {
		for _, w := range note.Watched {
			if w.PR != o.Number && (w.Branch == "" || w.Branch != o.Head) {
				continue
			}
			record(w, fmt.Sprintf("bosun merged #%d with merge-async on #%d; revert `%s`", o.Number, top.Number, shas[o.Number]))
		}
	}
	var revs []string
	for i := len(s) - 1; i >= 0; i-- {
		revs = append(revs, fmt.Sprintf("#%d `%s`", s[i].Number, shas[s[i].Number]))
	}
	for _, w := range note.Watched {
		if done[w.ID] || w.Branch == "" {
			continue
		}
		if _, isBatch := note.Batches[w.Branch]; !isBatch {
			continue
		}
		owns := slices.ContainsFunc(s, func(o Open) bool {
			b, _, ok := matchBatch(note.Batches, o.Head)
			return ok && b == w.Branch
		})
		if !owns {
			continue
		}
		record(w, fmt.Sprintf("bosun merged %s with merge-async on #%d; revert %s", stackName(s), top.Number, strings.Join(revs, ", ")))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("merged, but %s: %w", where, err)
	}
	return nil
}

// stackName names a stack: "#12" or "#12, #13".
func stackName(s Stack) string {
	nums := make([]string, len(s))
	for i, o := range s {
		nums[i] = "#" + strconv.Itoa(o.Number)
	}
	return strings.Join(nums, ", ")
}

// fingerprint is what a read of s found: the open PRs as listed (heads, base, labels, draft) and
// what the gates loaded of each (checks, mergeability, size, issue labels) with their verdicts.
// Any difference is a change.
func fingerprint(s Stack, vs []Verdict) string {
	a, _ := json.Marshal(s)
	b, _ := json.Marshal(vs)
	return backoff.Fingerprint(string(a), string(b))
}
