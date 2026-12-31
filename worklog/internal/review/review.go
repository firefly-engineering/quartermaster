// Package review is the program of a review tab, `worklog review <id>` (spec §9.1, ADR 0022): it
// runs tuicr on an IN_REVIEW record's PR in the terminal it was started in, then acts on what
// the developer left. Comments go back to the worker, in its pane while an unsandboxed agent is
// alive, else by a fresh dispatch on the record's checkout (always for a sandboxed fresh worker),
// and the record returns to IN_PROGRESS. With none, the developer is asked `merge <pr>? [y/N]`,
// and only `y` merges: the PR, or with merge-async the top PR of the native stack it is in.
// Anything else leaves the record as it is.
//
// A run the publisher stopped at a gate the developer may pass (record.ToReview) is reviewed the same
// way before it is published, on its commits, as it has no PR yet: see run.go.
//
// Nothing here reads the environment or the cwd: main injects how tuicr runs, the answer's
// reader and the streams.
package review

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/ghstack"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// tool names the record's update in the commit message.
const tool = "review"

// Redispatcher starts a fresh agent on a record: dispatch.Dispatcher.
type Redispatcher interface {
	DispatchTold(ctx context.Context, date, id string, instruction func(sandboxed bool) string) (dispatch.Result, error)
	// SendBackTold dispatches a stopped run again, with what the developer asks of it, and keeps the
	// comments told lists on its record.
	SendBackTold(ctx context.Context, date, id, told string, comments []runlog.DevComment) (dispatch.Result, error)
}

// Reviewer runs one review. The caller resolves every field.
type Reviewer struct {
	Config       config.Config
	Engine       *engine.Engine  // the records' only writer
	Host         hosttools.Tools // rex
	Exe          string          // this worklog executable's path, for a closing line's note command; "" falls back to "worklog"
	ClosingFlags config.Flags    // when non-zero, the --config and --vault flags a closing line tells an unsandboxed worker to pass to `worklog note` instead of the MCP tools
	// Attach runs argv in the terminal this process holds, with its standard streams, in dir, this
	// process's own when "": tuicr.
	// Capture runs argv and returns its standard output: tuicr's comments.
	Attach  func(ctx context.Context, dir string, argv []string) error
	Capture func(ctx context.Context, argv []string) ([]byte, error)
	GH      *ghstack.API // merges a PR; nil when gh was not found
	Fresh   Redispatcher // re-dispatches a worker that is gone
	Runs    Runs         // reads and publishes the run of a record that has no PR yet
	In      io.Reader    // the developer's answer to the one question, a merge or a publish
	Out     io.Writer    // the question, and what was done
}

// Outcome is what a review did.
type Outcome int

// The outcomes: comments sent back, a PR merged, a run published or judged again, or nothing changed.
const (
	Sent Outcome = iota
	Merged
	Published
	Judged // a run the publisher stopped again, or holds, after a yes
	Unchanged
)

// Result is a finished review.
type Result struct {
	Outcome  Outcome
	Comments int    // the comments sent
	Pane     string // Sent: the worker's pane, or its fresh agent's
	Subject  string // what was reviewed: the PR's URL, or the id of a run that has none
	Did      string // Published and Judged: what became of the run
	Warnings []string
}

func (r Result) String() string {
	switch r.Outcome {
	case Sent:
		return fmt.Sprintf("review: %d comments sent to %s", r.Comments, r.Pane)
	case Merged:
		return "merged " + r.Subject
	case Published, Judged:
		return r.Did
	}
	return "left " + r.Subject + " as it is"
}

// Comment is one comment of a tuicr session, as `tuicr review comments` prints it.
type Comment struct {
	Location  string `json:"location"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Type      string `json:"comment_type"`
	Content   string `json:"content"`
}

// praise is the comment type that asks for nothing.
const praise = "praise"

// PR is a record's pull request: its repo and number.
type PR struct{ Ref tracker.Ref }

// ParsePR reads a record's pr, a GitHub PR's URL or `owner/repo#N`.
func ParsePR(s string) (PR, error) {
	var ref tracker.Ref
	var err error
	if strings.Contains(s, "://") {
		var ok bool
		if ref, ok = tracker.RefFromURL(s); !ok {
			err = fmt.Errorf("pr %q: not a GitHub pull request URL", s)
		}
	} else {
		ref, err = tracker.ParseRef(s, "")
	}
	if err == nil && (!ref.GitHub() || ref.N <= 0 || !tracker.ValidRepo(ref.Repo)) {
		err = fmt.Errorf("pr %q: want a GitHub pull request, as a URL or owner/repo#N", s)
	}
	return PR{Ref: ref}, err
}

// URL is the PR's page, which tuicr is given and a worker is pointed at.
func (p PR) URL() string {
	return "https://github.com/" + p.Ref.Repo + "/pull/" + strconv.Itoa(p.Ref.N)
}

// Session is the slug of the PR's tuicr session.
func (p PR) Session() string { return "gh:" + p.Ref.Repo + "/pr/" + strconv.Itoa(p.Ref.N) }

// Run reviews record id, which must be IN_REVIEW and carry a pr, or be a run to review. date, YYYY-MM-DD, names the
// commit of the record's update.
func (v Reviewer) Run(ctx context.Context, date, id string) (Result, error) {
	if !note.IsDate(date) {
		return Result{}, fmt.Errorf("not a date: %q", date)
	}
	if err := record.CheckID(id); err != nil {
		return Result{}, fmt.Errorf("not a record id: %q", id)
	}
	if len(v.Config.Review.Command) == 0 {
		return Result{}, errors.New("review.command is not set: name tuicr in worklog.toml, [review] command = [\"tuicr\"]")
	}
	store := &record.Store{Engine: v.Engine}
	r, err := store.Get(id)
	if err != nil {
		return Result{}, err
	}
	if r.ToReview() {
		return v.reviewRun(ctx, date, store, r)
	}
	if r.State != note.InReview {
		return Result{}, fmt.Errorf("%s is %s, not IN_REVIEW, nor a run to review before it is published: nothing to review", id, r.State)
	}
	if r.PR == "" {
		return Result{}, fmt.Errorf("%s has no pr to review", id)
	}
	pr, err := ParsePR(r.PR)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", id, err)
	}
	if err := v.Attach(ctx, "", v.tuicr("pr", pr.URL())); err != nil {
		return Result{}, fmt.Errorf("review.command %q on %s: %w", v.Config.Review.Command[0], pr.URL(), err)
	}
	comments, err := v.comments(ctx, pr.Session())
	if err != nil {
		return Result{}, err
	}
	// The review took as long as the developer needed: the record may have moved meanwhile.
	if r, err = store.Get(id); err != nil {
		return Result{}, err
	}
	if r.State != note.InReview {
		return Result{}, fmt.Errorf("%s is %s now, not IN_REVIEW: its review is left alone", id, r.State)
	}
	if len(comments) > 0 {
		return v.sendBack(ctx, date, r, pr, comments)
	}
	return v.merge(ctx, pr)
}

// tuicr is review.command with args after it.
func (v Reviewer) tuicr(args ...string) []string {
	return append(slices.Clone(v.Config.Review.Command), args...)
}

// ask runs tuicr's `review` with args, and reads its answer, JSON, into out.
func (v Reviewer) ask(ctx context.Context, out any, args ...string) error {
	b, err := v.Capture(ctx, v.tuicr(append([]string{"review"}, args...)...))
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		return fmt.Errorf("%s review %s: %w", v.Config.Review.Command[0], strings.Join(args, " "), err)
	}
	return nil
}

// comments are the comments of a session that ask for something: every one but praise.
func (v Reviewer) comments(ctx context.Context, session string) ([]Comment, error) {
	var all []Comment
	if err := v.ask(ctx, &all, "comments", "--session", session); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(c Comment) bool { return c.Type == praise || strings.TrimSpace(c.Content) == "" }), nil
}

// Instruction is what the worker is told: pr's link and the comments, each with where it is. A
// sandboxed worker is told to commit and write its report, never to push or move the item.
func Instruction(pr PR, comments []Comment, sandboxed bool) string {
	var b strings.Builder
	if sandboxed {
		fmt.Fprintf(&b, "I reviewed %s and left %d comments. Address them, commit, and write your report.\n", pr.URL(), len(comments))
	} else {
		fmt.Fprintf(&b, "I reviewed %s and left %d comments. Address them, push, and move the work item back to IN_REVIEW.\n", pr.URL(), len(comments))
	}
	list(&b, comments)
	return b.String()
}

// list writes the comments to b, each with where it is.
func list(b *strings.Builder, comments []Comment) {
	for i, c := range comments {
		fmt.Fprintf(b, "\n%d. ", i+1)
		if c.Type != "" && c.Type != "none" {
			b.WriteString("[" + c.Type + "] ")
		}
		if at := c.at(); at != "" {
			b.WriteString(at + ": ")
		}
		b.WriteString(strings.TrimSpace(c.Content) + "\n")
	}
}

// at is where c is, `file:line` or `file:first-last`, "" for one on the whole change.
func (c Comment) at() string {
	path := publish.Printable(c.Path) // a name the worker chose
	switch {
	case c.Path != "" && c.StartLine > 0 && c.EndLine > c.StartLine:
		return fmt.Sprintf("%s:%d-%d", path, c.StartLine, c.EndLine)
	case c.Path != "" && c.StartLine > 0:
		return fmt.Sprintf("%s:%d", path, c.StartLine)
	}
	return path
}

// kept is c as the record keeps it.
func (c Comment) kept() runlog.DevComment {
	return runlog.DevComment{At: c.at(), Text: strings.TrimSpace(c.Content)}
}

// sendBack hands the comments to r's worker, and returns r to IN_PROGRESS. An unsandboxed worker
// gets them in r's pane while its agent is alive; a sandboxed fresh worker, or one whose pane is
// gone, gets them through a fresh re-dispatch on r's checkout, which clears any previous report
// and uses the sandboxed closing line. Nothing is sent or dispatched to an agent that is working
// or blocked: its turn would swallow it, or answer an approval with it, and the comments stay in
// tuicr's session for the next review.
func (v Reviewer) sendBack(ctx context.Context, date string, r *record.Record, pr PR, comments []Comment) (Result, error) {
	res := Result{Outcome: Sent, Comments: len(comments), Subject: pr.URL()}
	summary := fmt.Sprintf("review: %d comments sent", len(comments))
	c := v.Host.Rex
	alive, status := false, ""
	if r.Pane != "" && !dispatch.PaneAway(v.Config, r) { // the dispatch asks the rex of a worker elsewhere
		p, err := c.PaneGet(ctx, r.Pane)
		switch {
		case err == nil:
			alive, status = p.Kind != "", p.Status
		case rex.Code(err) != rex.PaneNotFound:
			return Result{}, err
		}
	}
	if alive && !slices.Contains([]string{rex.Idle, rex.Done}, status) {
		return Result{}, fmt.Errorf("the worker in pane %s is %s: its comments are kept in tuicr's session, review again once it is idle", r.Pane, status)
	}
	store := &record.Store{Engine: v.Engine}
	if alive && !v.sandboxed(r) {
		h := v.workerHarness(r)
		text := Instruction(pr, comments, false)
		closing := send.Closing(send.Item(r.ID), store.Path(r.ID), v.Exe, v.ClosingFlags)
		if err := c.AgentPrompt(ctx, r.Pane, h.Prompt(text)+"\n\n"+closing); err != nil {
			return Result{}, err
		}
		res.Pane = r.Pane
		if _, err := store.Update(ctx, date, tool, r.ID, func(r *record.Record) error {
			r.Unattended = false
			return r.Move(note.InProgress, summary, date)
		}); err != nil {
			return res, fmt.Errorf("sent the comments to pane %s, but %s is not moved to IN_PROGRESS: %w", r.Pane, r.ID, err)
		}
		return res, nil
	}
	d, err := v.Fresh.DispatchTold(ctx, date, r.ID, func(sandboxed bool) string { return Instruction(pr, comments, sandboxed) })
	if err != nil {
		if alive {
			return Result{}, fmt.Errorf("a fresh agent did not start: %w", err)
		}
		return Result{}, fmt.Errorf("its worker is gone, and a fresh one did not start: %w", err)
	}
	res.Pane = d.Pane
	if _, err := store.Update(ctx, date, tool, r.ID, func(r *record.Record) error {
		r.SetSummary(summary)
		return nil
	}); err != nil {
		return res, fmt.Errorf("a fresh agent has the comments in pane %s, but the summary of %s is not updated: %w", d.Pane, r.ID, err)
	}
	return res, nil
}

// workerHarness is the harness of r's worker in its pane, which shapes how the comments are
// typed: the one r records (ADR 0024), else the first channel of r's tier's minimum model, as a
// record from before models had none. It reads no quota: the agent is running already.
func (v Reviewer) workerHarness(r *record.Record) config.Harness {
	if h, ok := v.Config.Harness[r.Harness]; ok {
		return h
	}
	if c, ok := (channel.Resolver{Config: v.Config}).Nominal(r.Repo, r.Tier); ok {
		return c.Harness
	}
	return config.Harness{}
}

// sandboxed reports whether r's live worker runs inside a sandbox (ADR 0025): only a fresh
// dispatch does, as refresh's report reader has it. A session agent (r.WS empty) is never
// wrapped, whatever its project's environment or its harness's sandbox.
func (v Reviewer) sandboxed(r *record.Record) bool {
	return dispatch.Published(v.Config, r)
}

// merge asks whether to merge pr, and does only on `y`. The PR is merged alone with
// `gh pr merge --merge`, or, when it is in a chain of PRs, through merge-async on the top PR of
// the native stack it is in, which merges every PR beneath it too: the question names them.
func (v Reviewer) merge(ctx context.Context, pr PR) (Result, error) {
	res := Result{Outcome: Unchanged, Subject: pr.URL()}
	if v.GH == nil {
		return res, errors.New("gh not found on PATH: a merge needs it")
	}
	repo := pr.Ref.Repo
	// Looked up before the question, so that it says what a yes merges, and a PR that cannot be
	// merged is not offered.
	stack, err := v.stackOf(ctx, repo, pr.Ref.N)
	if err != nil {
		return res, err
	}
	question := "merge " + pr.URL() + "?"
	if len(stack) > 1 {
		question = fmt.Sprintf("merge %s? it is in a stack: merging its top, #%d, merges %s", pr.URL(), stack.Top().Number, numbers(stack))
	}
	if yes, err := v.yes(question); err != nil || !yes {
		return res, err
	}
	if len(stack) > 1 {
		err = v.GH.Merge(ctx, repo, stack.Top().Number)
	} else {
		_, err = v.GH.Run(ctx, "pr", "merge", strconv.Itoa(pr.Ref.N), "-R", repo, "--merge")
	}
	if err != nil {
		return res, fmt.Errorf("merge %s: %w", pr.URL(), err)
	}
	res.Outcome = Merged
	return res, nil
}

// yes asks question, and reports whether the answer is `y`.
func (v Reviewer) yes(question string) (bool, error) {
	answer, err := v.answer(question + " [y/N] ")
	return answer == "y", err
}

// answer prints prompt and is the line typed after it, in lower case, "" with no one to answer. What is
// typed past the line is lost, unless In is a *bufio.Reader.
func (v Reviewer) answer(prompt string) (string, error) {
	if _, err := fmt.Fprint(v.Out, prompt); err != nil {
		return "", err
	}
	if v.In == nil {
		return "", nil
	}
	line, err := bufio.NewReader(v.In).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(line)), nil
}

// numbers lists the PRs of s, bottom first, as #1, #2.
func numbers(s ghstack.Stack) string {
	ns := make([]string, len(s))
	for i, p := range s {
		ns[i] = "#" + strconv.Itoa(p.Number)
	}
	return strings.Join(ns, ", ")
}

// stackOf is the stack of open PRs that holds PR n, bottom first. A stack of several must be one
// native stack, which merge-async on its top merges onto the default branch; a PR that is in no
// stack, or in a chain that is not a native one, is an error.
func (v Reviewer) stackOf(ctx context.Context, repo string, n int) (ghstack.Stack, error) {
	def, err := v.GH.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	opens, err := v.GH.OpenPRs(ctx, repo)
	if err != nil {
		return nil, err
	}
	stacks, skipped := ghstack.Stacks(opens, def)
	for _, s := range stacks {
		if !slices.ContainsFunc(s, func(o ghstack.Open) bool { return o.Number == n }) {
			continue
		}
		if len(s) == 1 {
			return s, nil
		}
		nums := make([]int, len(s))
		for i, o := range s {
			nums[i] = o.Number
		}
		native, err := v.GH.NativeStack(ctx, repo, nums)
		if err != nil {
			return nil, err
		}
		if !native {
			return nil, fmt.Errorf("#%d is in a chain of PRs (%s) that is not a GitHub native stack: merging any of them would not reach %s", n, numbers(s), def)
		}
		return s, nil
	}
	why := fmt.Sprintf("#%d is not an open PR on %s, or its base chain does not lead to it", n, def)
	if len(skipped) > 0 {
		why += " (" + strings.Join(skipped, "; ") + ")"
	}
	return nil, errors.New(why)
}
