// Package trackertest is a fake tracker for the tests of the packages that call one: issues
// held in memory, answered as a tracker.Tracker, with every write logged. JiraServer is a fake of
// Jira's own API, for the tests that run the real client. A call about an issue
// the test never added fails the read with tracker.ErrNotFound, as a tracker does.
package trackertest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Fake is an in-memory tracker.Tracker, safe for parallel use.
type Fake struct {
	mu        sync.Mutex
	issues    map[tracker.Ref]*tracker.Issue
	order     []tracker.Ref
	fail      map[tracker.Ref]error
	reads     []tracker.Ref
	log       []string
	me        string
	ready     []tracker.Filter
	owners    []tracker.OwnerReadyQuery
	failOwner map[string]error
	reopened  map[tracker.Ref]time.Time

	updated   map[tracker.Ref]time.Time
	failReady map[string]error

	failTriage map[string]error
	triages    []string

	filed    []Filed
	failFile map[string]error
	public   map[string]bool
}

var _ tracker.Tracker = (*Fake)(nil)
var _ tracker.OwnerReader = (*Fake)(nil)
var _ tracker.OwnerTriager = (*Fake)(nil)
var _ tracker.Triager = (*Fake)(nil)
var _ tracker.Filer = (*Fake)(nil)
var _ tracker.PrivacyReader = (*Fake)(nil)

// SetPublic makes repo a public repository: every other is private.
func (f *Fake) SetPublic(repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.public == nil {
		f.public = map[string]bool{}
	}
	f.public[repo] = true
}

// Private implements [tracker.PrivacyReader].
func (f *Fake) Private(_ context.Context, repo string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.public[repo], nil
}

// New is an empty fake.
func New(t *testing.T) *Fake {
	t.Helper()
	return &Fake{issues: map[tracker.Ref]*tracker.Issue{}, fail: map[tracker.Ref]error{}, failTriage: map[string]error{},
		updated: map[tracker.Ref]time.Time{}, failFile: map[string]error{}, failReady: map[string]error{}}
}

// Add puts is in the fake, replacing the issue with its Ref. An issue with no State is Open.
func (f *Fake) Add(is tracker.Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if is.State == 0 {
		is.State = tracker.Open
	}
	if _, ok := f.issues[is.Ref]; !ok {
		f.order = append(f.order, is.Ref)
	}
	f.issues[is.Ref] = &is
}

// Touch records that ref was updated at at, which Ready's Filter.Since reads. An issue never
// touched was updated at the zero time, so no Since lists it.
func (f *Fake) Touch(ref tracker.Ref, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated[ref] = at
}

// FailReady makes every Ready call about project return err; nil lifts it.
func (f *Fake) FailReady(project string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failReady, project)
		return
	}
	f.failReady[project] = err
}

// SetMe makes login the key's own user, the one tracker.Me names in a Filter. Until it is set,
// Me matches no one.
func (f *Fake) SetMe(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.me = login
}

// Fail makes every call about ref return err; nil lifts it.
func (f *Fake) Fail(ref tracker.Ref, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.fail, ref)
		return
	}
	f.fail[ref] = err
}

// Reads is the refs Issue was asked about, in order.
func (f *Fake) Reads() []tracker.Ref {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reads)
}

// Log is every write, in order, as `comment o/r#1: text`, `label o/r#1 +name`, `label o/r#1
// -name` and `state o/r#1 closed completed`.
func (f *Fake) Log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// SetReopened says the issue ref was last reopened at at.
func (f *Fake) SetReopened(ref tracker.Ref, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reopened == nil {
		f.reopened = map[tracker.Ref]time.Time{}
	}
	f.reopened[ref] = at
}

// ReopenedAt is what SetReopened said, zero for none.
func (f *Fake) ReopenedAt(_ context.Context, ref tracker.Ref) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reopened[ref], f.fail[ref]
}

// Issue answers from the issues added.
func (f *Fake) Issue(_ context.Context, ref tracker.Ref) (tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, ref)
	if err := f.fail[ref]; err != nil {
		return tracker.Issue{}, err
	}
	is, ok := f.issues[ref]
	if !ok {
		return tracker.Issue{}, fmt.Errorf("%s: %w", ref, tracker.ErrNotFound)
	}
	return clone(*is), nil
}

// Filters is the filter of each Ready call, in order, so a test can assert what was passed.
func (f *Fake) Filters() []tracker.Filter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ready)
}

// Ready lists the project's open issues (a GitHub `owner/repo`, or a Linear team) carrying tracker.Label and passing filter, in the
// order they were added. An issue passes an assignee filter when one of its Assignees is listed,
// tracker.Me standing for the login SetMe gave. The fake applies only Assignees: the native
// filters (GitHub, Linear) are tracker syntax it does not evaluate, so it records them for
// Filters and lists as if they were empty. With Filter.Since set it lists the changes, as GitHub
// does: every issue of the project, in any state and labelled or not, whose Touch time is at or
// after Since.
func (f *Fake) Ready(ctx context.Context, project string, filter tracker.Filter) ([]tracker.Issue, error) {
	f.mu.Lock()
	f.ready = append(f.ready, filter)
	f.mu.Unlock()
	return f.readyNoRecord(ctx, project, filter)
}

func (f *Fake) readyNoRecord(_ context.Context, project string, filter tracker.Filter) ([]tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failReady[project]; err != nil {
		return nil, err
	}
	logins := make([]string, 0, len(filter.Assignees))
	for _, login := range filter.Assignees {
		if login == tracker.Me {
			login = f.me
		}
		if login != "" {
			logins = append(logins, login)
		}
	}
	passes := func(is *tracker.Issue) bool {
		return len(filter.Assignees) == 0 ||
			slices.ContainsFunc(is.Assignees, func(a string) bool { return slices.Contains(logins, a) })
	}
	var out []tracker.Issue
	for _, ref := range f.order {
		is := f.issues[ref]
		if !filter.Since.IsZero() {
			if inProject(ref, project) && passes(is) && !f.updated[ref].Before(filter.Since) && !f.updated[ref].IsZero() {
				out = append(out, clone(*is))
			}
			continue
		}
		if inProject(ref, project) && is.State == tracker.Open && slices.Contains(is.Labels, tracker.Label) && passes(is) {
			out = append(out, clone(*is))
		}
	}
	return out, nil
}

// Triage lists the project's issues that tracker.NeedsTriage passes, in the order they were
// added, as the real trackers do. A project whose Fail was set through FailTriage fails.
func (f *Fake) Triage(_ context.Context, project string) ([]tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triages = append(f.triages, project)
	if err := f.failTriage[project]; err != nil {
		return nil, err
	}
	var out []tracker.Issue
	for _, ref := range f.order {
		is := f.issues[ref]
		if inProject(ref, project) && tracker.NeedsTriage(*is) {
			out = append(out, clone(*is))
		}
	}
	return out, nil
}

// FailTriage makes every Triage call about project return err; nil lifts it.
func (f *Fake) FailTriage(project string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failTriage, project)
		return
	}
	f.failTriage[project] = err
}

// Triages is the project of each Triage call, in order.
func (f *Fake) Triages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.triages)
}

// Login is the login SetMe gave.
func (f *Fake) Login(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.me, nil
}

// TriageCandidates lists the project's open issues without tracker.Label, LabelHuman or LabelWontfix, in
// the order they were added. A project whose Fail was set through FailTriage fails.
func (f *Fake) TriageCandidates(_ context.Context, project string) ([]tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failTriage[project]; err != nil {
		return nil, err
	}
	var out []tracker.Issue
	for _, ref := range f.order {
		is := f.issues[ref]
		if inProject(ref, project) && is.State == tracker.Open && !is.PullRequest && !slices.ContainsFunc(is.Labels, func(l string) bool {
			return l == tracker.Label || l == tracker.LabelHuman || l == tracker.LabelWontfix
		}) {
			c := clone(*is)
			c.Comments = nil
			out = append(out, c)
		}
	}
	return out, nil
}

// Comments are the comments of the issue added with ref.
func (f *Fake) Comments(_ context.Context, ref tracker.Ref) ([]tracker.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail[ref]; err != nil {
		return nil, err
	}
	is, ok := f.issues[ref]
	if !ok {
		return nil, fmt.Errorf("%s: %w", ref, tracker.ErrNotFound)
	}
	return slices.Clone(is.Comments), nil
}

// inProject reports whether ref is in project: a GitHub or beadwork ref's `owner/repo`, or a
// Linear ref's team, `<workspace>/<TEAM>`, or a Jira ref's project, `<site>/<KEY>`.
func inProject(ref tracker.Ref, project string) bool {
	if ref.Jira() {
		return ref.Site+"/"+ref.Team == project
	}
	if ref.Linear() {
		return ref.Workspace+"/"+ref.Team == project
	}
	return ref.Repo == project
}

// Comment logs the comment.
func (f *Fake) Comment(_ context.Context, ref tracker.Ref, body string) error {
	return f.write(ref, fmt.Sprintf("comment %s: %s", ref, body), nil)
}

// SetLabel adds or removes the label.
func (f *Fake) SetLabel(_ context.Context, ref tracker.Ref, label string, on bool) error {
	sign := "-"
	if on {
		sign = "+"
	}
	return f.write(ref, fmt.Sprintf("label %s %s%s", ref, sign, label), func(is *tracker.Issue) {
		is.Labels = slices.DeleteFunc(is.Labels, func(l string) bool { return l == label })
		if on {
			is.Labels = append(is.Labels, label)
		}
	})
}

// SetState opens or closes the issue; Merged is refused, as the GitHub implementation does.
func (f *Fake) SetState(_ context.Context, ref tracker.Ref, state tracker.State, reason tracker.Reason) error {
	if state != tracker.Open && state != tracker.Closed {
		return fmt.Errorf("%s: cannot set state %s", ref, state)
	}
	return f.write(ref, fmt.Sprintf("state %s %s %s", ref, state, reason), func(is *tracker.Issue) {
		is.State, is.Reason, is.ClosedBy = state, "", ""
		if state == tracker.Closed {
			is.Reason = reason
		}
	})
}

func (f *Fake) write(ref tracker.Ref, entry string, apply func(*tracker.Issue)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail[ref]; err != nil {
		return err
	}
	is, ok := f.issues[ref]
	if !ok {
		return fmt.Errorf("%s: %w", ref, tracker.ErrNotFound)
	}
	if apply != nil {
		apply(is)
	}
	f.log = append(f.log, entry)
	return nil
}

func clone(is tracker.Issue) tracker.Issue {
	is.Labels = slices.Clone(is.Labels)
	is.Assignees = slices.Clone(is.Assignees)
	is.Comments = slices.Clone(is.Comments)
	is.BlockedBy = slices.Clone(is.BlockedBy)
	return is
}

// OwnerQueries is each ReadyInOwner call's query, in order.
func (f *Fake) OwnerQueries() []tracker.OwnerReadyQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.owners)
}

// FailOwner makes every ReadyInOwner and TriageCandidatesInOwner call about owner return err; nil lifts it.
func (f *Fake) FailOwner(owner string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOwner == nil {
		f.failOwner = map[string]error{}
	}
	if err == nil {
		delete(f.failOwner, owner)
		return
	}
	f.failOwner[owner] = err
}

// ReadyInOwner lists the open issues of every repo of q.Owner (a GitHub `owner/repo` ref)
// carrying tracker.Label and passing q.Filter, in the order they were added, with Ready's
// filtering rules, and with q.Since set it lists the changes as Ready does. It lists an issue of
// an archived repo too: the fake knows no archive, and the caller keeps the repos it opted in.
func (f *Fake) ReadyInOwner(ctx context.Context, q tracker.OwnerReadyQuery) ([]tracker.Issue, error) {
	f.mu.Lock()
	f.owners = append(f.owners, q)
	err := f.failOwner[q.Owner]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	var projects []string
	for _, ref := range f.order {
		if o, _, _ := strings.Cut(ref.Repo, "/"); ref.GitHub() && strings.EqualFold(o, q.Owner) && !slices.Contains(projects, ref.Repo) {
			projects = append(projects, ref.Repo)
		}
	}
	f.mu.Unlock()
	// readyNoRecord leaves Filters to the per-repo Ready calls.
	var out []tracker.Issue
	for _, repo := range projects {
		filter := q.Filter
		filter.Since = q.Since
		some, err := f.readyNoRecord(ctx, repo, filter)
		if err != nil {
			return nil, err
		}
		out = append(out, some...)
	}
	return out, nil
}

// TriageCandidatesInOwner lists as TriageCandidates does, for every repo of owner, and with since
// set the changes: every issue Touched at or after it. FailOwner fails it, and each call is
// logged with the owner queries, without a Filter.
func (f *Fake) TriageCandidatesInOwner(_ context.Context, owner string, since time.Time) ([]tracker.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owners = append(f.owners, tracker.OwnerReadyQuery{Owner: owner, Since: since})
	if err := f.failOwner[owner]; err != nil {
		return nil, err
	}
	var out []tracker.Issue
	for _, ref := range f.order {
		is := f.issues[ref]
		o, _, _ := strings.Cut(ref.Repo, "/")
		changed := !f.updated[ref].IsZero() && !f.updated[ref].Before(since)
		if !ref.GitHub() || !strings.EqualFold(o, owner) || since.IsZero() && !tracker.ListedForTriage(*is) || !since.IsZero() && !changed {
			continue
		}
		c := clone(*is)
		c.Comments = nil
		out = append(out, c)
	}
	return out, nil
}

// Filed is one issue File opened.
type Filed struct {
	Project string
	tracker.NewIssue
	URL string
}

// File records is as filed in project, numbering it from 1 per project, or returns the URL of
// the one filed there with its marker.
func (f *Fake) File(_ context.Context, project string, is tracker.NewIssue) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failFile[project]; err != nil {
		return "", err
	}
	n := 1
	for _, x := range f.filed {
		if x.Project != project {
			continue
		}
		if x.Marker == is.Marker {
			return x.URL, nil
		}
		n++
	}
	url := tracker.Ref{Repo: project, N: n}.URL()
	f.filed = append(f.filed, Filed{Project: project, NewIssue: is, URL: url})
	return url, nil
}

// Filed is the issues File opened, in order.
func (f *Fake) Filed() []Filed {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.filed)
}

// FailFile makes every File call about project return err; nil lifts it.
func (f *Fake) FailFile(project string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.failFile, project)
		return
	}
	f.failFile[project] = err
}
