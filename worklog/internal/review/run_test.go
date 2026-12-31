package review

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// runsFake stands in for the runs a review reads and publishes.
type runsFake struct {
	published []string
	outcome   string // run.PublishDone when ""
	since     string // run.ReviewCopy's
	sinceErr  error
	err       error
}

func (f *runsFake) ReviewCopy(context.Context, *record.Record) (run.ReviewCopy, error) {
	return run.ReviewCopy{Dir: "/copy", Range: "12..34", Since: f.since, SinceErr: f.sinceErr}, f.err
}

func (f *runsFake) PublishReviewed(_ context.Context, _ string, r *record.Record, past []string) (run.Applied, []string, error) {
	f.published = append(f.published, r.ID+" "+r.Refusal.Head+" "+strings.Join(past, "+"))
	return run.Applied{Item: r.ID, To: "IN_REVIEW", Publish: cmp.Or(f.outcome, run.PublishDone)}, nil, nil
}

const oneSession = `[{"slug":"c@main/commits/3..1","path":"/s/1.json","comment_count":1}]`

// setupRun is setup for rv as a run stopped at gate, whose tuicr sessions are sessions.
func setupRun(t *testing.T, gate, sessions, comments, answer string) (*fixture, *runsFake) {
	t.Helper()
	f := setup(t, comments, loneStack, lonePulls, answer)
	src := "---\nstate: WAITING\nkind: issue\ntitle: \"T\\e[2J\"\nrepo: o/r\nref: o/r#3\nws: /ws/o/r/x\nphase: refused\ngate: " + gate +
		"\nreport: abc\nrefusal: {count: 1, paths: [{path: ci.yml, added: 6, removed: 0}], oversize: true, base: \"12\", head: \"34\"}\n" +
		"summary: 'review before publishing: deny: ci.yml'\n---\n"
	if err := os.WriteFile(filepath.Join(f.vault, record.Dir, "rv.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	runs := &runsFake{}
	f.v.Runs = runs
	f.v.Attach = func(_ context.Context, dir string, argv []string) error {
		if out := f.out.String(); !strings.Contains(out, "ci.yml (+6 -0)") || strings.Contains(out, "[y/N]") || strings.Contains(out, "\x1b") {
			t.Errorf("before the viewer: %q", out)
		}
		f.attached = append(f.attached, append([]string{dir}, argv...))
		return nil
	}
	f.v.Capture = func(_ context.Context, argv []string) ([]byte, error) {
		f.captured = append(f.captured, argv)
		if slices.Contains(argv, "list") {
			return []byte(sessions), nil
		}
		return []byte(comments), nil
	}
	return f, runs
}

func (f *fixture) source(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.vault, record.Dir, "rv.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Comments send the run back with them, with no question, and tuicr forgets them once they went.
func TestRunCommentsSendItBack(t *testing.T) {
	t.Parallel()
	f, runs := setupRun(t, "deny", oneSession, twoComments, "y\n")
	res, err := f.v.Run(t.Context(), date, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Sent || res.Comments != 2 || res.Pane != "wZ/p50" || len(res.Warnings) != 0 || res.String() != "review: 2 comments sent to wZ/p50" {
		t.Errorf("%+v", res)
	}
	if want := []string{"/copy", "tuicr", "--theme", "x", "--revisions", "12..34"}; len(f.attached) != 1 || !slices.Equal(f.attached[0], want) {
		t.Errorf("opened %q", f.attached)
	}
	if strings.Contains(f.out.String(), "[y/N]") || len(runs.published) != 0 {
		t.Errorf("asked, or published: %q", f.out)
	}
	if i := f.fresh.instruction; !strings.Contains(i, "a.go:12: Handle nil.") || !strings.Contains(i, "Split the file.") || strings.Contains(i, "Nice.") {
		t.Errorf("told %q", i)
	}
	if want := []runlog.DevComment{{At: "a.go:12", Text: "Handle nil."}, {Text: "Split the file."}}; !slices.Equal(f.fresh.comments, want) {
		t.Errorf("keeps %+v", f.fresh.comments)
	}
	if last := f.captured[len(f.captured)-1]; !slices.Equal(last[3:], []string{"review", "clear", "--session", "/s/1.json"}) {
		t.Errorf("ran %q last", last)
	}
	if r := f.record(t); r.State != note.InProgress || r.Summary != "review: 2 comments sent" {
		t.Errorf("%s, %q", r.State, r.Summary)
	}
}

// With no comment one question is asked, and `y` alone publishes; anything else changes nothing.
func TestRunWithNoCommentAsksOnce(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"y\n", " Y \n", "n\n", "\n", "", "yes please\n"} {
		f, runs := setupRun(t, "deny", `[]`, `[]`, answer)
		before := f.source(t)
		res, err := f.v.Run(t.Context(), date, "rv")
		if err != nil {
			t.Fatal(err)
		}
		yes := strings.ToLower(strings.TrimSpace(answer)) == "y"
		if out := f.out.String(); strings.Count(out, "?") != 1 || !strings.HasSuffix(out, "publish rv as it is, past the gates it was stopped for (deny, size)? [y/N] ") {
			t.Errorf("%q: asked %q", answer, out)
		}
		if (res.Outcome == Published) != yes || slices.Equal(runs.published, []string{"rv 34 deny+size"}) != yes || len(runs.published) > 1 {
			t.Errorf("%q: %+v, published %q", answer, res, runs.published)
		}
		if !yes && (f.source(t) != before || !f.record(t).ToReview() || res.String() != "left rv as it is") {
			t.Errorf("%q: %s\n%s", answer, res, f.source(t))
		}
		if f.fresh.calls != 0 || f.merged(t) {
			t.Errorf("%q: sent back or merged", answer)
		}
	}
}

// A yes to changes the publisher then stops again is no publish, and says so.
func TestRunStoppedAgain(t *testing.T) {
	t.Parallel()
	f, runs := setupRun(t, "deny", `[]`, `[]`, "y\n")
	runs.outcome = run.PublishRefused
	if res, err := f.v.Run(t.Context(), date, "rv"); err != nil || res.Outcome != Judged || !slices.Equal(res.Warnings, []string{"rv is not published"}) {
		t.Errorf("%+v, %v", res, err)
	}
}

// A run stopped at a gate --force does not pass opens nothing.
func TestRunAtAHardGate(t *testing.T) {
	t.Parallel()
	f, runs := setupRun(t, "branch", `[]`, `[]`, "y\n")
	if _, err := f.v.Run(t.Context(), date, "rv"); err == nil || len(f.attached)+len(runs.published) != 0 {
		t.Errorf("%v, opened %q, published %q", err, f.attached, runs.published)
	}
}

// What was said of a run that is no longer the one read is not acted on, and a failure publishes nothing.
func TestRunThatChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, comments := range map[string]string{"comments": twoComments, "none": `[]`} {
		f, runs := setupRun(t, "deny", oneSession, comments, "y\n")
		f.v.Attach = func(ctx context.Context, _ string, _ []string) error {
			_, err := (&record.Store{Engine: f.v.Engine}).Update(ctx, date, "test", "rv", func(r *record.Record) error {
				r.Refusal = &runlog.Refusal{Count: 1, Base: "12", Head: "56"}
				return nil
			})
			return err
		}
		if _, err := f.v.Run(t.Context(), date, "rv"); err == nil || !strings.Contains(err.Error(), "changed meanwhile") || f.fresh.calls+len(runs.published) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	f, runs := setupRun(t, "deny", `[]`, `[]`, "y\n")
	f.v.Attach = func(context.Context, string, []string) error { return errors.New("exit status 1") }
	if _, err := f.v.Run(t.Context(), date, "rv"); err == nil || strings.Contains(f.out.String(), "[y/N]") || len(runs.published) != 0 {
		t.Errorf("a viewer that failed: %v, %q", err, f.out)
	}
}

// Comments that did not get through stay in tuicr for the next review.
func TestRunNotSentBackKeepsItsComments(t *testing.T) {
	t.Parallel()
	f, _ := setupRun(t, "deny", oneSession, twoComments, "")
	f.fresh.err = errors.New("no channel")
	before := f.source(t)
	if _, err := f.v.Run(t.Context(), date, "rv"); err == nil || !strings.Contains(err.Error(), "no channel") {
		t.Errorf("%v", err)
	}
	if f.source(t) != before || slices.ContainsFunc(f.captured, func(a []string) bool { return slices.Contains(a, "clear") }) {
		t.Errorf("ran %q\n%s", f.captured, f.source(t))
	}
}

// A missing review is told once: by what stopped the run, or on a line of its own.
func TestStoppedTellsOfNoReviewOnce(t *testing.T) {
	t.Parallel()
	const line = "no review of these changes is on record"
	for name, c := range map[string]struct {
		gate    string
		refusal runlog.Refusal
		own     bool
	}{
		"unreviewed":       {"size", runlog.Refusal{Count: 9, Limit: 5, Of: "files", Also: runlog.Also{Unreviewed: true}}, false},
		"reviewer stopped": {"review", runlog.Refusal{Reason: "the reviewer stopped"}, false},
		"no review stage":  {"size", runlog.Refusal{Count: 9, Limit: 5, Of: "files"}, true},
		"summary alone":    {"size", runlog.Refusal{Also: runlog.Also{Unreviewed: true}}, true},
	} {
		r := &record.Record{Title: "T", Summary: "s", AgentRun: record.AgentRun{Gate: c.gate, Refusal: &c.refusal}}
		if got := stopped(r); strings.Contains(got, line) != c.own {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// setupAgain is setupRun for a run reviewed before at commit head, whose worker answered one comment of two.
func setupAgain(t *testing.T, head, comments, answer string) (*fixture, *runsFake) {
	t.Helper()
	f, runs := setupRun(t, "deny", oneSession, comments, answer)
	if _, err := (&record.Store{Engine: f.v.Engine}).Update(t.Context(), date, "test", "rv", func(r *record.Record) error {
		r.DevReview = &runlog.DevReview{Base: "12", Head: head, Comments: []runlog.DevComment{{At: "a.go:3", Text: "Why?", Answer: "It is\x1b[2J needed."}, {Text: "Split it."}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, runs
}

// ranges are those the viewer was opened on.
func (f *fixture) ranges() (out []string) {
	for _, a := range f.attached {
		out = append(out, a[len(a)-1])
	}
	return out
}

// A run reviewed before shows the answers and opens on what changed since: on nothing when nothing did.
// One `y` publishes, and `w` opens the whole change first.
func TestRunReviewedAgain(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		head, since string
		sinceErr    error
		answer      string
		opened      []string
		says        string
		asked       int
		published   bool
	}{
		"unchanged":             {head: "34", answer: "y\n", says: "Nothing changed since your last review.", asked: 1, published: true},
		"unchanged, left":       {head: "34", answer: "\n", says: "Nothing changed", asked: 1},
		"unchanged, read whole": {head: "34", answer: "w\ny\n", opened: []string{"12..34"}, says: "Nothing changed", asked: 2, published: true},
		"rewritten":             {head: "33", answer: "y\n", says: "with the same content", asked: 1, published: true},
		"changed":               {head: "33", since: "33..56", answer: "y\n", opened: []string{"33..56"}, says: "What changed since your last review opens.", asked: 1, published: true},
		"changed, read whole":   {head: "33", since: "33..56", answer: "W\nw\n", opened: []string{"33..56", "12..34"}, says: "What changed", asked: 2},
		"not to be told":        {head: "33", sinceErr: errors.New("gone"), answer: "y\n", opened: []string{"12..34"}, says: "the whole change opens: gone", asked: 1, published: true},
	} {
		f, runs := setupAgain(t, c.head, `[]`, c.answer)
		runs.since, runs.sinceErr = c.since, c.sinceErr
		f.v.Attach = func(_ context.Context, dir string, argv []string) error {
			f.attached = append(f.attached, append([]string{dir}, argv...))
			return nil
		}
		if _, err := f.v.Run(t.Context(), date, "rv"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out := f.out.String()
		if !strings.Contains(out, "1. a.go:3: Why? [answer: It is\uFFFD[2J needed.]\n2. Split it. [not answered]\n") || !strings.Contains(out, c.says) {
			t.Errorf("%s: says %q", name, out)
		}
		if n := strings.Count(out, "[y/N"); n != c.asked || !slices.Equal(f.ranges(), c.opened) || (len(runs.published) == 1) != c.published {
			t.Errorf("%s: asked %d times, opened %q, published %q", name, n, f.ranges(), runs.published)
		}
	}
}

// Comments tuicr kept from a review that did not get through are not published over, nor sent unseen: they
// are said, and every view opens, as tuicr shows a comment only on the commits it was left on.
func TestRunReviewedAgainWithCommentsKept(t *testing.T) {
	t.Parallel()
	for head, c := range map[string]struct {
		since  string
		opened []string
	}{"34": {"", []string{"12..34"}}, "33": {"33..56", []string{"33..56", "12..34"}}} {
		for _, deleted := range []bool{false, true} {
			f, runs := setupAgain(t, head, twoComments, "y\n")
			runs.since = c.since
			capture, gone := f.v.Capture, false
			f.v.Capture = func(ctx context.Context, argv []string) ([]byte, error) {
				if gone && slices.Contains(argv, "comments") {
					return []byte(`[]`), nil
				}
				return capture(ctx, argv)
			}
			f.v.Attach = func(_ context.Context, dir string, argv []string) error {
				if out := f.out.String(); !strings.Contains(out, "- a.go:12: Handle nil.") || !strings.Contains(out, "- Split the file.") {
					t.Errorf("%s: before the viewer: %q", head, out)
				}
				f.attached = append(f.attached, append([]string{dir}, argv...))
				gone = deleted // in the first view, whichever holds them
				return nil
			}
			res, err := f.v.Run(t.Context(), date, "rv")
			if err != nil || (res.Outcome == Sent) == deleted || !slices.Equal(f.ranges(), c.opened) || (len(runs.published) == 1) != deleted {
				t.Errorf("%s, deleted %v: %+v, %v, opened %q", head, deleted, res, err, f.ranges())
			}
		}
	}
}

// A comment with no answer goes back with the new ones and stays on the record; an answered one does not.
func TestRunCarriesUnansweredComments(t *testing.T) {
	t.Parallel()
	f, runs := setupAgain(t, "33", twoComments, "")
	runs.since = "33..56"
	res, err := f.v.Run(t.Context(), date, "rv")
	if err != nil || res.Outcome != Sent || res.Comments != 3 {
		t.Fatalf("%+v, %v", res, err)
	}
	if want := []runlog.DevComment{{At: "a.go:12", Text: "Handle nil."}, {Text: "Split the file."}, {Text: "Split it."}}; !slices.Equal(f.fresh.comments, want) {
		t.Errorf("keeps %+v", f.fresh.comments)
	}
	if i := f.fresh.instruction; !strings.Contains(i, "did not answer them") || !strings.Contains(i, "\n3. Split it.\n") || strings.Contains(i, "Why?") {
		t.Errorf("told %q", i)
	}
	if !strings.Contains(f.out.String(), "those not answered go back to the worker with any new comment") {
		t.Errorf("says %q", f.out)
	}
}
