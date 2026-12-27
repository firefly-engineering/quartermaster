package run

import (
	"context"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// inConfig has d judge and collect its runs by a configuration of the playpen `box` and the host `open`,
// with no sandbox key, whose projects name the environment now.
func inConfig(t *testing.T, d *Deps, now string) {
	t.Helper()
	cfg := config.Config{Projects: d.Projects, Harness: map[string]config.Harness{"box": {Kind: "claude"}},
		Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}}}
	cfg.Projects.Wildcards = map[string]config.Project{"o": {Environment: now}}
	for repo, p := range cfg.Projects.Repos {
		p.Environment = now
		cfg.Projects.Repos[repo] = p
	}
	git, state := d.Git, t.TempDir()
	d.Boxed = func(r *record.Record) bool { return dispatch.Boxed(cfg, r) }
	d.Environment = sandbox.Environments(cfg, hosttools.Tools{
		Git: func(ctx context.Context, _ string, args ...string) ([]byte, error) { return git(ctx, args...) },
	}, func(string) sandbox.Paths { return sandbox.Paths{Dir: state} })
}

// claimedIn has record id say it was claimed in environment.
func (v *vault) claimedIn(id, environment string) {
	v.t.Helper()
	if _, err := v.store.Update(v.t.Context(), date, "t", id, func(r *record.Record) error { r.Environment = environment; return nil }); err != nil {
		v.t.Fatal(err)
	}
}

// A run claimed in a playpen, by name or by a sandbox key gone since, has its report read, its changes
// published and its checkout removed after its project moved to the host.
func TestMovedRunIsPublished(t *testing.T) {
	t.Parallel()
	for _, claimed := range []string{"box", environment.BySandbox} {
		t.Run(claimed, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			inConfig(t, &e.rec, "open")
			e.v.claimedIn("r-7", claimed)
			e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
			e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) || e.originHas("feat") == "" {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			if got := e.v.get("r-7").Environment; got != claimed {
				t.Errorf("the record holds %q", got)
			}
			e.close(true)
		})
	}
}

// A run claimed on the host is not sandboxed after its project moved to a playpen: it is left to its
// agent. A report file in the checkout of one whose environment has a name says that environment was
// made the host with the run open: it is not read either, and is warned of.
func TestHostRunMovedToAPlaypenIsNotRead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		claimed, report string
		warned          bool
	}{{"open", "", false}, {environment.None, waitingReport, false}, {"open", waitingReport, true}} {
		v := newVault(t)
		v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nenvironment: "+c.claimed+"\nws: "+sandboxedWS(t, c.report)+"\n")
		d, before := sandboxedDeps(t, bookmarks(t)), v.all()
		inConfig(t, &d, "box")
		s := v.settle(d)
		if s.changed || v.all() != before {
			t.Errorf("claimed in %s: %+v\n%s", c.claimed, s, v.all())
		}
		if got := len(s.warnings) == 1 && strings.Contains(s.warnings[0], "[environment.open]"); got != c.warned || !got && len(s.warnings) != 0 {
			t.Errorf("claimed in %s: warnings %q, want one: %v", c.claimed, s.warnings, c.warned)
		}
	}
}

// A run whose environment the configuration no longer has is left as it is, its worker not taken for a
// stalled one, and Unplaced says why, as `worklog publish` does; its checkout stays.
func TestRunOfAGoneEnvironmentIsLeft(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("r-7", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nenvironment: gone\nws: "+sandboxedWS(t, reviewReport)+"\n")
	d, before := sandboxedDeps(t, bookmarks(t)), v.all()
	inConfig(t, &d, "box")
	s := v.settle(d)
	if s.changed || len(s.skipped) != 0 || len(s.warnings) != 0 { // refresh warns by Unplaced
		t.Errorf("settled %+v", s)
	}
	if _, err := v.publish(d, false); err == nil || !strings.Contains(err.Error(), `environment "gone"`) {
		t.Errorf("publish: %v", err)
	}
	d.Store, d.Date = v.store, date
	r := v.get("r-7")
	if why := d.RemoveCheckout(t.Context(), r, r.WS); !strings.Contains(why, `environment "gone"`) {
		t.Errorf("removing its checkout: %q", why)
	}
	if v.all() != before {
		t.Errorf("the vault changed:\n%s", v.all())
	}
}

// The run's reviewer and responder are dispatched with the environment its record holds.
func TestLaterAgentsAreToldTheEnvironment(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, rex.Working)
	e.v.claimedIn("r-7", "box")
	e.reviewing()
	if len(e.reviews) != 1 || e.reviews[0].Environment != "box" {
		t.Errorf("reviews %+v", e.reviews)
	}
	var got dispatch.StageRun
	e.rec.Respond = func(_ context.Context, r dispatch.StageRun) (dispatch.Started, error) {
		got = r
		return dispatch.Started{}, nil
	}
	items := []publish.ReviewItem{{Round: 1, Recommendation: blocking}}
	if _, err := e.rec.respond(t.Context(), e.v.get("r-7"), nil, "o/r", items, 1); err != nil || got.Environment != "box" {
		t.Errorf("response %+v, %v", got, err)
	}
}

// What is held up of a run in an environment that is gone is said once for it, by what is pending: its
// report and changes while it is open, else its checkouts alone.
func TestUnplacedSaysWhatIsPending(t *testing.T) {
	t.Parallel()
	d := sandboxedDeps(t, bookmarks(t))
	inConfig(t, &d, "box")
	const report, own, spare = "its report is not read", "its checkout cannot be removed", "its spare checkout cannot be removed"
	for name, c := range map[string]struct {
		state      note.State
		env, spare string // of ws and spare_ws, "" for no such checkout
		want       []string
		not        string
	}{
		"open":                      {note.InProgress, "gone", "", []string{report}, "spare"},
		"waiting, both there":       {note.Waiting, "gone", "gone", []string{report}, "spare"},
		"published":                 {note.InReview, "gone", "", []string{own}, "report"},
		"done":                      {note.Done, "gone", "", []string{own}, "report"},
		"open elsewhere, its spare": {note.InProgress, "box", "gone", []string{spare}, "report"},
		"each in another":           {note.InProgress, "gone", "lost", []string{report, spare}, ""},
		"none":                      {note.InProgress, "box", "box", nil, ""},
	} {
		r := &record.Record{ID: "a", State: c.state}
		if c.env != "" {
			r.WS, r.Environment = "/ws/o/r/issue-1", c.env
		}
		if c.spare != "" {
			r.SpareWS, r.SpareEnvironment = "/ws/o/r/issue-1-rework", c.spare
		}
		got := d.Unplaced(r)
		if len(got) != len(c.want) {
			t.Errorf("%s: %q", name, got)
			continue
		}
		for i, want := range c.want {
			if !strings.Contains(got[i], want) || c.not != "" && strings.Contains(got[i], c.not) {
				t.Errorf("%s: %q, want %q in it", name, got[i], want)
			}
		}
	}
}

// A run whose project loses its review stage while a review is owed is refused at the review gate, and
// again on a plain publish: only a forced one publishes it. One not at its review yet owes none.
func TestReviewOwedOutlivesItsStage(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, e *reviewEnv, stage record.Stage, want string) {
		t.Helper()
		e.rec.Stages = nil // its project moved to the host
		for _, by := range []string{"refresh", "publish"} {
			applied, skipped := []Applied(nil), []Skipped(nil)
			if by == "refresh" {
				applied, skipped = e.v.run(e.rec)
			} else if a, err := e.v.publish(e.rec, false); err != nil {
				t.Fatal(err)
			} else {
				applied = a
			}
			r := e.v.get("r-7")
			if len(applied) != 1 || applied[0].Publish != PublishRefused || r.State != note.Waiting ||
				r.Gate != publish.GateReview || r.Stage != stage || !strings.Contains(r.Reason(), want) || len(r.Branches) != 0 {
				t.Fatalf("by %s: applied %+v, skipped %+v, record %+v, want it refused: %s", by, applied, skipped, r, want)
			}
		}
		e.force()
	}
	t.Run("a blocking recommendation not read yet", func(t *testing.T) {
		t.Parallel()
		e := newReviewEnv(t, rex.Working)
		e.reviewing()
		e.reviewerWrites(recommendations(t, []string{e.head("feat")}, blocking))
		refused(t, e, record.StageReview, "its review was not finished, or not read yet")
	})
	t.Run("answering one", func(t *testing.T) {
		t.Parallel()
		e := newRespondEnv(t, 2)
		e.reviewing()
		a, s := e.reviewed(advise("zebra"))
		applied1(t, a, s, PublishRespond)
		e.answers(publish.AnswerDeclined, 1)
		refused(t, e.reviewEnv, record.StageRespond, "the response to its review was not reviewed")
	})
	t.Run("not reviewed yet", func(t *testing.T) {
		t.Parallel()
		e := newReviewEnv(t, rex.Working)
		e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
		e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
		e.rec.Stages = nil
		if s := e.v.settle(e.rec); len(s.applied) != 1 || s.applied[0].Publish != PublishDone || len(s.warnings) != 0 {
			t.Errorf("settled %+v", s)
		}
	})
}
