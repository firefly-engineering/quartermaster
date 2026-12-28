package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// offline is a machine of real files and programs that may stop answering.
type offline struct {
	machine.Machine
	down bool
}

func (o *offline) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	if o.down {
		return nil, machine.ErrNotReachable
	}
	return o.Machine.Run(ctx, c)
}

// moveAway has the run of e be on machine shirka, on its bare host: its clone moves there, a directory
// that this machine is given by no path but the record's. The configuration that says so is loaded from a
// file, with stages the lines of its project after the machine's; "" leaves e its own stages.
func (e *pubEnv) moveAway(stages string) *offline {
	e.t.Helper()
	root, err := filepath.EvalSymlinks(e.t.TempDir())
	if err != nil {
		e.t.Fatal(err)
	}
	ws := filepath.Join(root, "o", "r", "issue-7")
	if err := errors.Join(os.MkdirAll(filepath.Dir(ws), 0o755), os.Rename(e.ws, ws), os.RemoveAll(e.root)); err != nil {
		e.t.Fatal(err)
	}
	e.ws = ws
	file := filepath.Join(e.t.TempDir(), "config.toml")
	e.write(file, `[harness.box]
kind = "claude"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[[model]]
name = "m"
channels = [{ harness = "box" }]
[tier_minimum]
default = "m"
[machine.ash]
capabilities = ["playpen", "host"]
[machine.shirka]
rex = "shirka"
workspace_root = "`+root+`"
capabilities = ["host"]
[projects."o/r"]
pool = ["shirka"]
isolation = ["host"]
`+stages)
	cfg, err := config.Load(config.Options{Home: e.t.TempDir(), Config: file})
	if err != nil {
		e.t.Fatal(err)
	}
	if stages != "" {
		e.rec.Stages = cfg.StagesFor
	}
	m := &offline{Machine: machine.Local(hosttools.Tools{Env: e.env, Git: hosttools.Program(e.git, e.env)})}
	e.rec.Published = func(r *record.Record) bool { return dispatch.Published(cfg, r) }
	e.rec.Away = func(r *record.Record, ws string) bool { return dispatch.Away(cfg, r, ws) }
	e.rec.PaneAway = func(r *record.Record) bool { return dispatch.PaneAway(cfg, r) }
	e.rec.Environment = sandbox.Environments(cfg, hosttools.Tools{Env: e.env, Git: hosttools.Program(e.git, e.env)},
		func(string) sandbox.Paths { return sandbox.Paths{Dir: e.state} }, map[string]machine.Machine{"shirka": m}, e.t.TempDir())
	e.v.add("r-7", pubRecord+ws+"\nmachine: shirka\nenvironment: "+environment.None+"\n")
	return m
}

// A run on another machine is published as the same run here is: its report, its commits and its PRs.
// It is then removed there, with nothing of it left here.
func TestPublishFromAnotherMachine(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run := func(away bool) (prs []ghPR, tree string) {
				e := newPubEnvOf(t, jjProject)
				commit := e.gitCommit
				if jjProject {
					commit = e.commit
				}
				commit("main", "feat", map[string]string{"a.txt": "a\n"})
				commit("feat", "more", map[string]string{"b.txt": "b\n"})
				e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "why a"}, publish.Change{Bookmark: "more", Title: "b", Body: "why b"})
				e.pol.Format = []string{"sh", "-c", "echo formatted > c.txt"}
				if away {
					e.moveAway("")
				}
				applied, skipped := e.v.run(e.rec)
				if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) {
					t.Fatalf("away %v: applied %+v\nskipped %+v", away, applied, skipped)
				}
				tip := e.originHas("more")
				if tip == "" || !e.signed(tip) {
					t.Fatalf("away %v: origin's more %q is missing or unsigned", away, tip)
				}
				tree = e.do(e.git, "", "--git-dir", e.origin, "rev-parse", tip+"^{tree}", tip+"^^{tree}")
				e.close(jjProject)
				if _, err := os.Lstat(e.ws); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("away %v: the checkout is left: %v", away, err)
				}
				if away {
					if _, err := os.Lstat(filepath.Join(filepath.Dir(e.ws), "..", "..", ".runs", "o", "r", "issue-7")); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the run's directory is left: %v", err)
					}
				}
				return e.gh.prs, tree
			}
			here, tree := run(false)
			there, treeThere := run(true)
			if !reflect.DeepEqual(here, there) || tree != treeThere {
				t.Errorf("published there\n%+v %s\nand here\n%+v %s", there, treeThere, here, tree)
			}
		})
	}
}

// A machine that stops answering fails nothing: the run stays as it is, its removal is not done, both say
// why, and both are done once it answers. Nor is its worker, whose pane this rex does not have, taken for
// one that exited.
func TestAwayNotReachable(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	m := e.moveAway("")
	e.v.add("r-7", pubRecord+e.ws+"\nmachine: shirka\nenvironment: "+environment.None+"\npane: w1/p1\npane_machine: shirka\n")
	e.rec.Rex = rextest.New(t).Client() // it has no pane
	e.rec.Machines = map[string]rex.Client{"shirka": {Run: func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("no route to shirka")
	}}}
	before := e.v.all()

	if applied, skipped := e.v.run(e.rec); len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "no report yet") ||
		!strings.Contains(skipped[0].Reason, "no route to shirka") {
		t.Errorf("at work: applied %+v, skipped %+v", applied, skipped)
	}
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	m.down = true
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "report skipped: machine shirka: ") || !strings.Contains(skipped[0].Reason, "not reachable") || e.v.all() != before {
		t.Errorf("applied %+v, skipped %+v", applied, skipped)
	}
	if why := e.rec.RemoveCheckout(t.Context(), e.v.get("r-7"), e.ws); !strings.Contains(why, "not reachable; retried next refresh") {
		t.Errorf("removed: %q", why)
	}
	if _, err := os.Lstat(e.ws); err != nil {
		t.Errorf("the checkout: %v", err)
	}
	m.down = false
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].PR != prURL(1) {
		t.Errorf("once it answers: applied %+v, skipped %+v", applied, skipped)
	}
}

// A worker on another machine is looked for there alone: it exited when its pane is gone there, though this
// machine has a pane of that id, and has not while it is there, though this one has none.
func TestAwayWorkerIsAskedAboutThere(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]bool{"gone there": true, "at work there": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			e.moveAway("")
			e.v.add("r-7", pubRecord+e.ws+"\nmachine: shirka\nenvironment: "+environment.None+"\npane: w1/p1\npane_machine: shirka\n")
			has, none := rextest.New(t), rextest.New(t)
			has.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: "x", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Working})
			})
			here, there := none, has
			if gone {
				here, there = has, none
			}
			e.rec.Rex, e.rec.Machines = here.Client(), map[string]rex.Client{"shirka": there.Client()}
			e.v.run(e.rec)
			if got := e.v.get("r-7").Phase == record.PhaseExited; got != gone {
				t.Errorf("exited %v: %+v", got, e.v.get("r-7"))
			}
		})
	}
}

// A checkout that is gone from its machine is removed with what is left there, and a workspace of the
// project here that has its name is not touched.
func TestAwayRemoveOfAGoneCheckout(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.moveAway("")
	mine := filepath.Join(t.TempDir(), "mine")
	e.do(e.jj, "", "-R", e.project, "workspace", "add", "--name", "issue-7", mine)
	root := filepath.Join(filepath.Dir(e.ws), "..", "..")
	run := filepath.Join(root, ".runs", "o", "r", "issue-7")
	if err := errors.Join(os.RemoveAll(e.ws), os.MkdirAll(run, 0o700)); err != nil {
		t.Fatal(err)
	}
	if why := e.rec.RemoveCheckout(t.Context(), e.v.get("r-7"), e.ws); why != "" {
		t.Fatal(why)
	}
	if _, err := os.Lstat(run); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run's directory: %v", err)
	}
	if list := e.do(e.jj, "", "-R", e.project, "workspace", "list"); !strings.Contains(list, "issue-7") {
		t.Errorf("the project's own workspace was forgotten:\n%s", list)
	}
}

// The spare checkout of a rework is on its run's machine still when it is all the record has left: the run's
// own removed first, or its record reopened. It is removed there and tried again until then, and neither a
// path of this machine nor the project's workspace of its name is touched for it.
func TestAwaySpareLeftAlone(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]bool{"there": false, "gone": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			m := e.moveAway("")
			e.v.add("r-7", "state: DONE\nkind: issue\ntitle: t\nref: o/r#7\nrepo: o/r\nmachine: shirka\nspare_environment: "+environment.None+"\nspare_ws: "+e.ws+"\n")
			mine := filepath.Join(t.TempDir(), "mine")
			e.do(e.jj, "", "-R", e.project, "workspace", "add", "--name", "issue-7", mine)
			run := filepath.Join(filepath.Dir(e.ws), "..", "..", ".runs", "o", "r", "issue-7")
			if err := os.MkdirAll(run, 0o700); err != nil {
				t.Fatal(err)
			}
			if gone {
				if err := os.RemoveAll(e.ws); err != nil {
					t.Fatal(err)
				}
			}
			rec := e.v.get("r-7")
			m.down = true
			if why := e.rec.RemoveCheckout(t.Context(), rec, e.ws); !strings.Contains(why, "not reachable; retried next refresh") {
				t.Errorf("while it does not answer: %q", why)
			}
			if _, err := os.Lstat(e.ws); !gone && err != nil {
				t.Errorf("removed by its path here: %v", err)
			}
			m.down = false
			if why := e.rec.RemoveCheckout(t.Context(), rec, e.ws); why != "" {
				t.Fatal(why)
			}
			for _, dir := range []string{e.ws, run} {
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s is left there: %v", dir, err)
				}
			}
			if list := e.do(e.jj, "", "-R", e.project, "workspace", "list"); !strings.Contains(list, "issue-7") {
				t.Errorf("the project's own workspace was forgotten:\n%s", list)
			}
		})
	}
}

// The reviewer of a run on another machine works here, over a copy of the commits that were collected,
// and is told of no path of that machine's.
func TestAwayReviewedHere(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, rex.Working)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	e.moveAway("stages = { review = { rounds = 1 } }\n")
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].Publish != PublishReview || len(e.reviews) != 1 {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	rv := e.reviews[0]
	if want := filepath.Join(e.rec.PublisherDir, ".review", "o", "r", "issue-7"); rv.Tree != want || rv.WS != e.ws || rv.Machine != "shirka" ||
		!strings.Contains(rv.Prompt, want) || strings.Contains(rv.Prompt, e.ws) {
		t.Errorf("reviewed %+v", rv)
	}
	if b, err := os.ReadFile(filepath.Join(rv.Tree, "a.txt")); err != nil || string(b) != "a\n" {
		t.Errorf("the reviewer reads %q, %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(rv.Tree, ".jj")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is a workspace: %v", err)
	}
	if r := e.v.get("r-7"); e.rec.PaneAway(r) || r.Machine != "shirka" {
		t.Errorf("its reviewer's pane is elsewhere; on %q", r.Machine)
	}
	e.close(true)
	if _, err := os.Lstat(rv.Tree); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is left: %v", err)
	}
}

// A project whose configuration, as loaded, gives its runs stages and another machine's host has them go
// through each: a response to its review starts on that machine, and a rework before it.
func TestAwayGoesThroughItsStages(t *testing.T) {
	t.Parallel()
	t.Run("response", func(t *testing.T) {
		t.Parallel()
		e := newRespondEnv(t, 2)
		e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
		e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
		e.moveAway("stages = { review = { rounds = 2 } }\n")
		respond := e.rec.Respond
		e.rec.Respond = func(ctx context.Context, r dispatch.StageRun) (dispatch.Started, error) {
			out, err := respond(ctx, r)
			out.PaneMachine = r.Machine
			return out, err
		}
		a, s := e.v.run(e.rec)
		applied1(t, a, s, PublishReview)
		a, s = e.reviewed(advise("zebra"))
		applied1(t, a, s, PublishRespond)
		if len(e.responses) != 1 || e.responses[0].Machine != "shirka" || e.responses[0].Pane != reviewerPane || e.responses[0].PaneMachine != "" {
			t.Errorf("responses %+v", e.responses)
		}
		if r := e.v.get("r-7"); r.Pane != responderPane || r.PaneMachine != "shirka" || !e.rec.PaneAway(r) {
			t.Errorf("pane %q on %q", r.Pane, r.PaneMachine)
		}
		e.answers(publish.AnswerDone, 1)
		a, s = e.v.run(e.rec)
		applied1(t, a, s, PublishReview)
		if len(e.reviews) != 2 || e.reviews[1].Pane != responderPane || e.reviews[1].PaneMachine != "shirka" {
			t.Errorf("reviews %+v", e.reviews)
		}
		if r := e.v.get("r-7"); r.PaneMachine != "" {
			t.Errorf("its reviewer's pane is on %q", r.PaneMachine)
		}
	})
	t.Run("rework", func(t *testing.T) {
		t.Parallel()
		e := newReworkEnv(t)
		e.reportIn(e.ws, "one\n", publish.Report{Lessons: "l"})
		e.moveAway("stages = { rework = {} }\n")
		var asked []dispatch.ReworkRun
		e.rec.Rework = func(_ context.Context, r dispatch.ReworkRun) (dispatch.Started, error) {
			asked = append(asked, r)
			return dispatch.Started{Pane: reworkerPane, PaneMachine: "shirka", Harness: "box", Workspace: e.ws + "+rework"}, nil
		}
		a, s := e.v.run(e.rec)
		applied1(t, a, s, PublishRework)
		if r := e.v.get("r-7"); len(asked) != 1 || asked[0].Record.Machine != "shirka" || r.PaneMachine != "shirka" || r.SpareWS != e.ws {
			t.Errorf("reworks %+v, record %+v", asked, r)
		}
	})
}

// The first implementation of a run on another machine is in reach of the agent that reworks it. A run that
// goes back to it is published when its commits are the ones the rework began from, and refused when they
// are not, until an agent of its own goes on with it.
func TestAwayFirstImplementationPinned(t *testing.T) {
	t.Parallel()
	for name, tamper := range map[string]bool{"as it was": false, "written in": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			e.reportIn(e.ws, "first\n", publish.Report{})
			e.moveAway("stages = { rework = {} }\n")
			first, second := e.ws, e.ws+"+rework"
			e.rec.Rework = func(context.Context, dispatch.ReworkRun) (dispatch.Started, error) {
				return dispatch.Started{Pane: reworkerPane, PaneMachine: "shirka", Harness: "box", Workspace: second}, os.MkdirAll(second, 0o755)
			}
			e.refreshed(PublishRework)
			if r := e.v.get("r-7"); r.Rework == nil || r.Rework.Heads == "" {
				t.Fatalf("rework %+v", r.Rework)
			}
			if tamper {
				report := filepath.Join(first, publish.ReportFile)
				b, err := os.ReadFile(report)
				if err != nil {
					t.Fatal(err)
				}
				e.commit("feat", "feat", map[string]string{"a.txt": "mine\n"}) // takes the report with it
				if err := os.MkdirAll(filepath.Dir(report), 0o755); err != nil {
					t.Fatal(err)
				}
				e.write(report, string(b))
			}
			e.reportIn(second, "", publish.Report{KeepFirst: "simpler"})
			e.refreshed(PublishAwaiting)
			if !tamper {
				e.refreshed(PublishDone)
				if got := e.originFile("a.txt"); got != "first\n" {
					t.Errorf("published %q", got)
				}
				return
			}
			e.refreshed(PublishRefused)
			r := e.v.get("r-7")
			if r.WS != first || r.Gate != publish.GateBookmarks || !strings.Contains(r.Summary, "not the commits its rework began from") || e.originHas("feat") != "" {
				t.Errorf("record %+v, pushed %q", r, e.originHas("feat"))
			}
			if _, err := e.v.publish(e.rec, true); err != nil || e.originHas("feat") != "" || e.v.get("r-7").Gate != publish.GateBookmarks {
				t.Errorf("forced: %v, pushed %q", err, e.originHas("feat"))
			}
			// Sent back, its own agent answers for what is there.
			e.set(func(r *record.Record) {
				if err := r.Claim("sent back", date); err != nil {
					t.Error(err)
				}
			})
			if r := e.v.get("r-7"); r.Rework == nil || r.Rework.Outcome != publish.ReworkKept || r.Rework.Heads != "" {
				t.Errorf("once claimed again: %+v", r.Rework)
			}
		})
	}
}
