package run

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A refused run published again and refused by another gate says so on its record.
func TestPublishRefusedAgainSaysWhy(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})
	e.pol.Deny = []string{"a.txt"}
	e.v.run(e.rec)
	if r := e.v.get("r-7"); r.Gate != publish.GateDeny || !strings.Contains(r.Summary, "deny") {
		t.Fatalf("record %+v", r)
	}
	e.pol.Deny, e.pol.MaxFiles = nil, 1
	if applied, err := e.v.publish(e.rec, false); err != nil || len(applied) != 1 {
		t.Fatalf("applied %+v, %v", applied, err)
	}
	if r := e.v.get("r-7"); r.Phase != record.PhaseRefused || r.Gate != publish.GateSize || !strings.Contains(r.Summary, "size") || strings.Contains(r.Summary, "deny") {
		t.Errorf("record %+v", r)
	}
}

// A run's commit says what it did, and which gates it was forced past.
func TestHeadlineForced(t *testing.T) {
	t.Parallel()
	base := Applied{Item: "quartermaster-485", From: "WAITING", To: "IN_REVIEW", PR: "https://github.com/o/r/pull/1", Publish: "published"}
	if got, want := base.Headline(), "quartermaster-485 WAITING to IN_REVIEW pr set published"; got != want {
		t.Errorf("plain: got %q, want %q", got, want)
	}
	one := base
	one.Forced = []string{"deny"}
	if got, want := one.Headline(), "quartermaster-485 WAITING to IN_REVIEW pr set published forced past deny"; got != want {
		t.Errorf("one gate: got %q, want %q", got, want)
	}
	two := base
	two.Forced = []string{"deny", "size"}
	if got, want := two.Headline(), "quartermaster-485 WAITING to IN_REVIEW pr set published forced past deny, size"; got != want {
		t.Errorf("two gates: got %q, want %q", got, want)
	}
}

// A run that started an agent, whose outcome then cannot go on the record, names the agent: it is
// on no record, so nobody else knows to close it. So does one whose record changed meanwhile.
func TestStartedAgentIsNamedWhenNotWritten(t *testing.T) {
	t.Parallel()
	review := func(t *testing.T, meanwhile func(*pubEnv)) *pubEnv {
		e := newReviewEnv(t, rex.Working)
		start := e.rec.Review
		e.rec.Review = func(ctx context.Context, r dispatch.ReviewRun) (string, error) {
			meanwhile(e.pubEnv)
			return start(ctx, r)
		}
		e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
		e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
		return e.pubEnv
	}
	respond := func(t *testing.T, meanwhile func(*pubEnv)) *pubEnv {
		e := newRespondEnv(t, 2)
		e.reviewing()
		start := e.rec.Respond
		e.rec.Respond = func(ctx context.Context, r dispatch.StageRun) (dispatch.Started, error) {
			meanwhile(e.pubEnv)
			return start(ctx, r)
		}
		e.reviewerWrites(recommendations(t, []string{e.head("feat")}, advice))
		return e.pubEnv
	}
	rework := func(t *testing.T, meanwhile func(*pubEnv)) *pubEnv {
		e := newReworkEnv(t)
		start := e.rec.Rework
		e.rec.Rework = func(ctx context.Context, r dispatch.ReworkRun) (dispatch.Started, error) {
			meanwhile(e.pubEnv)
			return start(ctx, r)
		}
		e.reportIn(e.first, "first\n", publish.Report{})
		return e.pubEnv
	}
	for _, tc := range []struct {
		name  string
		start func(*testing.T, func(*pubEnv)) *pubEnv
		want  func(*pubEnv) string
	}{
		{"review", review, func(*pubEnv) string { return "started a reviewer in pane " + reviewerPane }},
		{"respond", respond, func(*pubEnv) string { return "started an agent in pane " + responderPane }},
		{"rework", rework, func(e *pubEnv) string {
			return "started an agent in pane " + reworkerPane + " in checkout " + e.ws + "+rework"
		}},
	} {
		t.Run(tc.name+", vault down", func(t *testing.T) {
			t.Parallel()
			e := tc.start(t, func(e *pubEnv) {
				items := filepath.Dir(e.v.store.Path("r-7"))
				t.Cleanup(func() { _ = os.Chmod(items, 0o755) })
				if err := os.Chmod(items, 0o555); err != nil {
					t.Error(err)
				}
			})
			_, err := e.v.settleRead(t.Context(), e.rec, e.v.list())
			if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), tc.want(e)) {
				t.Errorf("err %v, want it to name %q", err, tc.want(e))
			}
		})
		t.Run(tc.name+", record changed", func(t *testing.T) {
			t.Parallel()
			e := tc.start(t, func(e *pubEnv) {
				if _, err := e.v.store.Update(t.Context(), date, "send", "r-7", func(r *record.Record) error {
					r.Pane = "w1/p9"
					return nil
				}); err != nil {
					t.Error(err)
				}
			})
			applied, skipped := e.v.run(e.rec)
			if len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "its marker changed") ||
				!strings.Contains(skipped[0].Reason, tc.want(e)) {
				t.Errorf("applied %+v, skipped %+v, want it to name %q", applied, skipped, tc.want(e))
			}
		})
	}
}
