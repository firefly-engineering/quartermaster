package automerge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Notes is the worklog as the pass uses it: today's note, through its CLI.
type Notes interface {
	Project(ctx context.Context, repo string) (worklog.Project, error)
	WritePart(ctx context.Context, p worklog.Part) error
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
	// Linear reads the issue of a Linear-dispatched branch; nil when no Linear workspace is
	// configured, which leaves such a PR's issue unread and its stack held.
	Linear tracker.Tracker
	// Beadwork reads the task of a branch named like a private task, in a project with a private
	// tracker; nil when bw is not available, which leaves such a PR's task unread and its stack
	// held.
	Beadwork tracker.Tracker
	Notes    Notes
	Out      io.Writer // one line per decision
	// Events is where the pass reports a project's failure (package events); nil keeps none.
	Events events.Sink
}

// Run merges, for each project with an auto_merge policy, the stack that qualifies; a project
// without one is never touched. At most one stack is merged per project and pass: a merge
// changes what the others sit on, so they wait for the next pass and its fresh reads. An
// error on one project is returned, joined with the others', after every project has run.
func (p Pass) Run(ctx context.Context, projects map[string]config.Project) error {
	if p.Events == nil {
		p.Events = events.Discard
	}
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(projects)) {
		pol := projects[repo].AutoMerge
		if pol == nil {
			continue
		}
		err := p.project(ctx, repo, *pol, projects[repo])
		switch {
		case err == nil:
			p.Events.Clear(events.Error, repo)
		case errors.Is(err, worklog.ErrNoSection):
			// Nothing of the project's is in today's note: no event, which would add its section.
		default:
			p.Events.Raise(events.PassFailed("auto-merge", repo, err))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("auto-merge %s: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

func (p Pass) say(format string, args ...any) { _, _ = fmt.Fprintf(p.Out, format+"\n", args...) }

func (p Pass) project(ctx context.Context, repo string, pol config.AutoMerge, proj config.Project) error {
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
	var errs []error
	for _, s := range stacks {
		vs, err := p.evaluate(ctx, repo, pol, proj, note, s)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stackName(s), err))
			continue
		}
		if !Qualifies(vs) {
			p.say("%s: %s held: %s", repo, stackName(s), strings.Join(Held(vs), "; "))
			continue
		}
		if err := p.merge(ctx, repo, note.NextPart, s, vs); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stackName(s), err))
		}
		break
	}
	return errors.Join(errs...)
}

// evaluate gates every PR of s. A stack with a PR that is not bosun's is judged on that gate
// alone: no call is spent reading the rest of a stack that is no concern of ours.
func (p Pass) evaluate(ctx context.Context, repo string, pol config.AutoMerge, proj config.Project, note worklog.Project, s Stack) ([]Verdict, error) {
	foreign := false
	vs := make([]Verdict, len(s))
	for i, o := range s {
		pr := PR{Number: o.Number, Head: o.Head, Fork: o.Fork}
		vs[i] = Verdict{PR: pr}
		if why := fail(GateDispatched, pol, note.Branches, pr); why != "" {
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
			p.readIssue(ctx, repo, proj, &pr, note.Refs[o.Head])
		}
		vs[i] = Evaluate(pol, note.Branches, pr)
	}
	return vs, nil
}

// merge merges s through its top PR and writes the Part. A Part that fails to write is an
// error that says the merge happened.
func (p Pass) merge(ctx context.Context, repo string, n int, s Stack, vs []Verdict) error {
	top := s.Top()
	if err := p.GitHub.Merge(ctx, repo, top.Number); err != nil {
		return err
	}
	p.say("%s: merged %s", repo, stackName(s))
	var body strings.Builder
	fmt.Fprintf(&body, "bosun merged %s with merge-async on #%d; to undo, revert the merge commits, top first.\n", stackName(s), top.Number)
	for i := len(vs) - 1; i >= 0; i-- {
		pr := vs[i].PR
		sha, err := p.GitHub.MergeCommit(ctx, repo, pr.Number)
		if err != nil {
			return fmt.Errorf("merged, but the note has no Part: %w", err)
		}
		gates := make([]string, len(vs[i].Passed))
		for j, g := range vs[i].Passed {
			gates[j] = string(g)
		}
		fmt.Fprintf(&body, "- [%s#%d](%s) — passed %s; revert `%s`\n", repo, pr.Number, pr.URL, strings.Join(gates, ", "), sha)
	}
	err := p.Notes.WritePart(ctx, worklog.Part{Repo: repo, N: n, Kind: partKind, Title: partTitle, Icon: partIcon, Body: strings.TrimSuffix(body.String(), "\n")})
	if err != nil {
		return fmt.Errorf("merged, but the note has no Part: %w", err)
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
