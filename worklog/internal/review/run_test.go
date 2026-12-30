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
	err       error
}

func (f *runsFake) ReviewCopy(context.Context, *record.Record) (run.ReviewCopy, error) {
	return run.ReviewCopy{Dir: "/copy", Range: "12..34"}, f.err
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
