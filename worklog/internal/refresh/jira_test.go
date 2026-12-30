package refresh

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

func jiraProjects() config.Projects {
	return config.Projects{Repos: map[string]config.Project{"o/r": {Jira: &config.JiraProject{
		Project: "acme/ENG", InProgress: "In Progress", InReview: "In Review", Done: "Done"}}}}
}

func jiraReconciler(t *testing.T, srv *trackertest.JiraServer, gh tracker.Tracker) Reconciler {
	return Reconciler{Tracker: tracker.Router{GitHub: gh, Jira: srv.Tracker()}, Projects: jiraProjects(), Rex: rextest.New(t).Client()}
}

const fixesENG1 = "Fixes [ENG-1](https://acme.atlassian.net/browse/ENG-1)"

const jiraRecord = "kind: issue\nref: jira:acme/ENG-1\nrepo: o/r\n"

func TestJiraTicketEndsItsRecord(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status, resolution string
		want               note.State
	}{{"Done", "Done", note.Done}, {"Done", "Won't Do", note.Dropped}, {"To Do", "", note.Todo}} {
		t.Run(c.status+" "+c.resolution, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("e", "state: TODO\n"+jiraRecord)
			srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Status: c.status, Resolution: c.resolution})
			v.run(jiraReconciler(t, srv, trackertest.New(t)))
			if r := v.get("e"); r.State != c.want {
				t.Errorf("record is %s, want %s", r.State, c.want)
			}
		})
	}
}

// A site that fails, or whose token cannot be read, skips the record and says why, with no token.
func TestJiraFailureSkipsTheRecord(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]bool{"site down": true, "no token": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("e", "state: IN_PROGRESS\n"+jiraRecord)
			srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Status: "Done", Resolution: "Done"})
			srv.Down(down)
			rec := jiraReconciler(t, srv, trackertest.New(t))
			if !down {
				rec.Tracker = tracker.Router{Jira: srv.With(func() ([]byte, error) { return nil, errors.New("leaked " + trackertest.JiraToken) })}
			}
			_, skipped := v.run(rec)
			if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "acme") || strings.Contains(skipped[0].Reason, trackertest.JiraToken) {
				t.Errorf("skipped %+v", skipped)
			}
			if r := v.get("e"); r.State != note.InProgress {
				t.Errorf("record is %s", r.State)
			}
		})
	}
}

// The ticket follows its work, each point once, and its record is DONE once the pull request merged.
func TestJiraTicketFollowsItsWork(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("e", "state: IN_PROGRESS\n"+jiraRecord)
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"})
	gh := trackertest.New(t)
	pr := tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 5}, PullRequest: true, URL: "https://github.com/o/r/pull/5"}
	gh.Add(pr)
	rec := jiraReconciler(t, srv, gh)
	set := func(state, prURL string) {
		if _, err := v.store.Mutate(t.Context(), date, "t", func(tx *record.Tx) (string, error) {
			r, err := tx.Get("e")
			if err != nil {
				return "", err
			}
			if r.State, err = note.ParseState(state); err != nil {
				return "", err
			}
			r.PR = prURL
			return "t", tx.Update(r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct{ state, pr, want string }{
		{"IN_PROGRESS", "", "In Progress"},
		{"IN_REVIEW", pr.URL, "In Review"},
	}
	for _, s := range steps {
		set(s.state, s.pr)
		applied, _ := v.run(rec)
		if got := srv.Ticket("ENG-1").Status; got != s.want || !slices.ContainsFunc(applied, func(a Applied) bool { return a.Ticket == s.want }) {
			t.Fatalf("%s: ticket is %q, applied %+v", s.state, got, applied)
		}
	}
	// Back to work after a review: the ticket is not moved back.
	set("IN_PROGRESS", pr.URL)
	v.run(rec)
	if n := len(srv.Log()); n != 2 {
		t.Errorf("moved %q", srv.Log())
	}
	set("IN_REVIEW", pr.URL)
	pr.State = tracker.Merged
	pr.Body = "Part of ENG-1."
	gh.Add(pr)
	v.run(rec)
	if r := v.get("e"); r.State != note.InReview || srv.Ticket("ENG-1").Status != "In Review" {
		t.Errorf("a first part merged: record %s, ticket %q", r.State, srv.Ticket("ENG-1").Status)
	}
	pr.Body = fixesENG1
	gh.Add(pr)
	v.run(rec)
	if r := v.get("e"); r.State != note.Done || srv.Ticket("ENG-1").Status != "Done" || r.TicketPoint != record.PointDone {
		t.Errorf("record %s at %q, ticket %q", r.State, r.TicketPoint, srv.Ticket("ENG-1").Status)
	}
}

// A status that the workflow does not allow is a warning naming the ticket, said once, and one that is
// not named moves nothing.
func TestJiraStatusNotAllowedOrNotNamed(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("e", "state: IN_PROGRESS\n"+jiraRecord)
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Moves: []string{"Done"}})
	rec := jiraReconciler(t, srv, trackertest.New(t))
	plan := v.gather(rec)
	if len(plan.warnings) != 1 || !strings.Contains(plan.warnings[0], "jira:acme/ENG-1") {
		t.Fatalf("warnings %q", plan.warnings)
	}
	if _, _, err := v.apply(plan); err != nil {
		t.Fatal(err)
	}
	if plan := v.gather(rec); len(plan.warnings) != 0 {
		t.Errorf("said again: %q", plan.warnings)
	}
	rec.Projects.Repos = map[string]config.Project{"o/r": {Jira: &config.JiraProject{Project: "acme/ENG"}}}
	v.add("f", "state: IN_PROGRESS\nkind: issue\nref: jira:acme/ENG-2\nrepo: o/r\n")
	srv.Add(trackertest.JiraTicket{Key: "ENG-2"})
	if plan := v.gather(rec); len(plan.warnings) != 0 || len(srv.Log()) != 0 {
		t.Errorf("warnings %q, log %q", plan.warnings, srv.Log())
	}
}

// A refused move to done stays on the record, beside what its summary said and linked.
func TestJiraRefusedDoneIsNoted(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("e", "state: IN_REVIEW\n"+jiraRecord+"pr: https://github.com/o/r/pull/5\n")
	v.add("late", "state: DONE\nsummary: shipped\nlinks: [\"https://x.dev/a\"]\nkind: issue\nref: jira:acme/ENG-2\nrepo: o/r\npr: https://github.com/o/r/pull/6\n")
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Moves: []string{"In Progress"}}, trackertest.JiraTicket{Key: "ENG-2", Moves: []string{"In Progress"}})
	gh := trackertest.New(t)
	for n, body := range map[int]string{5: fixesENG1, 6: "Fixes ENG-2"} {
		gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: n}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/" + strconv.Itoa(n), Body: body})
	}
	rec := jiraReconciler(t, srv, gh)
	v.run(rec)
	v.run(rec) // which notes nothing again
	const left = `; ticket left open: Jira allows no move from "To Do" to "Done"`
	for id, want := range map[string]string{"e": "merged r#5" + left, "late": "shipped" + left} {
		if r := v.get(id); r.State != note.Done || r.Summary != want {
			t.Errorf("%s: %s, summary %q, want %q", id, r.State, r.Summary, want)
		}
	}
	if l := v.get("late").Links; !slices.Equal(l, []string{"https://x.dev/a"}) {
		t.Errorf("links %q", l)
	}
}

// Another project's record does not move the ticket.
func TestJiraTicketOfAnotherProject(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("e", "state: IN_PROGRESS\nkind: issue\nref: jira:acme/ENG-1\nrepo: o/other\n")
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"})
	v.run(jiraReconciler(t, srv, trackertest.New(t)))
	if len(srv.Log()) != 0 {
		t.Errorf("log %q", srv.Log())
	}
}

// A batch's merged pull request finishes the tickets that it closes, and not a member it leaves out.
func TestJiraBatchMembers(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("b", "state: IN_REVIEW\nkind: batch\ntitle: b\nrepo: o/r\npr: https://github.com/o/r/pull/5\n")
	v.add("m1", "state: IN_PROGRESS\n"+jiraRecord+"batch: b\n")
	v.add("m2", "state: IN_PROGRESS\nkind: issue\nref: jira:acme/ENG-2\nrepo: o/r\nbatch: b\n")
	srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"}, trackertest.JiraTicket{Key: "ENG-2"})
	gh := trackertest.New(t)
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 5}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/5",
		Body: "Fixes [ENG-1](https://acme.atlassian.net/browse/ENG-1)\n\nENG-2 is left."})
	v.run(jiraReconciler(t, srv, gh))
	if r := v.get("m1"); r.State != note.Done || srv.Ticket("ENG-1").Status != "Done" {
		t.Errorf("the closed member: %s, ticket %q", r.State, srv.Ticket("ENG-1").Status)
	}
	if r := v.get("m2"); r.State == note.Done || srv.Ticket("ENG-2").Status == "Done" {
		t.Errorf("the member left out: %s, ticket %q", r.State, srv.Ticket("ENG-2").Status)
	}
}

// With no status named for done, a merged ticket stays open, which is said once.
func TestJiraNoDoneStatus(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"IN_REVIEW", "DONE"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("e", "state: "+state+"\n"+jiraRecord+"pr: https://github.com/o/r/pull/5\n")
			srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"})
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 5}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/5", Body: fixesENG1})
			rec := jiraReconciler(t, srv, gh)
			rec.Projects.Repos = map[string]config.Project{"o/r": {Jira: &config.JiraProject{Project: "acme/ENG"}}}
			plan := v.gather(rec)
			if len(plan.warnings) != 1 || !strings.Contains(plan.warnings[0], "jira:acme/ENG-1") || !strings.Contains(plan.warnings[0], "no done status") {
				t.Fatalf("warnings %q", plan.warnings)
			}
			if _, _, err := v.apply(plan); err != nil {
				t.Fatal(err)
			}
			if plan := v.gather(rec); len(plan.warnings) != 0 || v.get("e").State != note.Done || len(srv.Log()) != 0 {
				t.Errorf("again: %q, record %s, log %q", plan.warnings, v.get("e").State, srv.Log())
			}
			if s := v.get("e").Summary; !strings.HasSuffix(s, "ticket left open: its project names no done status") {
				t.Errorf("summary %q", s)
			}
		})
	}
}

// A DONE record whose work never will finish its ticket is answered once, and its pull request is not
// read again; one whose pull request is still open is.
func TestJiraLateTicketIsAnsweredOnce(t *testing.T) {
	t.Parallel()
	const batch = "kind: batch\ntitle: b\nrepo: o/r\npr: https://github.com/o/r/pull/5\n"
	for name, c := range map[string]struct {
		batch  string // the batch's record, "" for a record with its own pull request
		state  tracker.State
		ticket string
		final  bool
		warns  int
	}{
		"closed unmerged":                {"", tracker.Closed, "To Do", true, 1},
		"closed unmerged, ticket closed": {"", tracker.Closed, "Done", true, 0},
		"still open":                     {"", tracker.Open, "To Do", false, 0},
		"merged, closes no ticket":       {"", tracker.Merged, "To Do", true, 1},
		"a batch that closes no ticket":  {"state: DONE\n" + batch, tracker.Merged, "To Do", true, 1},
		"an open batch may close it yet": {"state: IN_REVIEW\n" + batch, tracker.Merged, "To Do", false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			own := "pr: https://github.com/o/r/pull/5\n"
			if c.batch != "" {
				v.add("b", c.batch)
				own = "batch: b\n"
				v.add("m", "state: TODO\nkind: issue\nref: o/r#9\nrepo: o/r\nbatch: b\n") // which keeps an open batch open
			}
			v.add("e", "state: DONE\n"+jiraRecord+own)
			srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Status: c.ticket})
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, State: tracker.Open})
			pr := tracker.Ref{Repo: "o/r", N: 5}
			gh.Add(tracker.Issue{Ref: pr, PullRequest: true, State: c.state, URL: "https://github.com/o/r/pull/5"})
			rec := jiraReconciler(t, srv, gh)
			plan := v.gather(rec)
			if len(plan.warnings) != c.warns {
				t.Errorf("warnings %q", plan.warnings)
			}
			if _, _, err := v.apply(plan); err != nil {
				t.Fatal(err)
			}
			if got := v.get("e").TicketPoint == record.PointDone; got != c.final {
				t.Errorf("answered: %v", got)
			}
			if s := v.get("e").Summary; strings.Contains(s, "ticket left open") != (c.warns > 0) {
				t.Errorf("summary %q", s)
			}
			before := len(gh.Reads())
			if plan := v.gather(rec); len(plan.warnings) != 0 {
				t.Errorf("said again: %q", plan.warnings)
			}
			if c.final && slices.Contains(gh.Reads()[before:], pr) {
				t.Errorf("read again: %v", gh.Reads()[before:])
			}
			if len(srv.Log()) != 0 {
				t.Errorf("log %q", srv.Log())
			}
		})
	}
}

// Refresh makes a triage record of a labelled ticket alone, and closes one whose ticket has no state label,
// but not under the agent that is changing the labels.
func TestJiraTriageTakesLabelledTicketsAlone(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]note.State{"TODO": note.Done, "IN_PROGRESS": note.InProgress} {
		v := newVault(t)
		v.add("jira-acme-eng-1", "state: "+state+"\nkind: triage\ntitle: t\nref: jira:acme/ENG-1\nrepo: o/r\n")
		srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1"}, trackertest.JiraTicket{Key: "ENG-2"},
			trackertest.JiraTicket{Key: "ENG-3", Labels: []string{tracker.LabelTriage}})
		rec := jiraReconciler(t, srv, trackertest.New(t))
		rec.Sources = tracker.Router{GitHub: trackertest.New(t), Jira: srv.Tracker()}
		v.run(rec)
		if got := v.get("jira-acme-eng-1").State; got != want {
			t.Errorf("a %s triage of an unlabelled ticket is %s, want %s", state, got, want)
		}
		if _, err := v.store.Get("jira-acme-eng-2"); !errors.Is(err, record.ErrNotFound) {
			t.Errorf("a record of an unlabelled ticket: %v", err)
		}
		if r := v.get("jira-acme-eng-3"); r.Kind != record.KindTriage || r.State != note.Todo {
			t.Errorf("the labelled ticket's record %+v", r)
		}
	}
}

// Per-branch pull request reads for a stacked Jira run use the repository's Run.Programs GH runner,
// never Reconciler.GH (the default identity's budget runner), even when the project's read fails or
// Run.Programs is absent.
func TestJiraStackedBranchesUseProjectPrograms(t *testing.T) {
	t.Parallel()
	const (
		b1JSON = `[{"html_url":"https://github.com/o/r/pull/5","state":"closed","merged_at":"2026-01-01T00:00:00Z","body":"Part 1"}]`
		b2JSON = `[{"html_url":"https://github.com/o/r/pull/6","state":"closed","merged_at":"2026-01-02T00:00:00Z","body":"Fixes [ENG-1](https://acme.atlassian.net/browse/ENG-1)"}]`
	)
	setup := func(t *testing.T) (*vault, *trackertest.JiraServer, Reconciler) {
		t.Helper()
		v := newVault(t)
		v.add("e", "state: IN_REVIEW\n"+jiraRecord+"pr: https://github.com/o/r/pull/5\nbranches: [part-1, part-2]\n")
		srv := trackertest.NewJira(t, trackertest.JiraTicket{Key: "ENG-1", Status: "In Review"})
		gh := trackertest.New(t)
		gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 5}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/5", Body: "Part 1"})
		rec := jiraReconciler(t, srv, gh)
		rec.GH = func(_ context.Context, args ...string) ([]byte, error) {
			t.Errorf("default Reconciler.GH called with %v", args)
			return nil, errors.New("unexpected")
		}
		return v, srv, rec
	}

	t.Run("reads through project programs", func(t *testing.T) {
		t.Parallel()
		v, srv, rec := setup(t)
		var gotRepos []string
		rec.Run.Programs = func(repo string) run.Programs {
			gotRepos = append(gotRepos, repo)
			return run.Programs{GH: func(_ context.Context, args ...string) ([]byte, error) {
				switch strings.Join(args, " ") {
				case "api repos/o/r/pulls?state=all&head=o%3Apart-1":
					return []byte(b1JSON), nil
				case "api repos/o/r/pulls?state=all&head=o%3Apart-2":
					return []byte(b2JSON), nil
				}
				t.Errorf("project gh called with %v", args)
				return nil, errors.New("unexpected")
			}}
		}
		v.run(rec)
		if !slices.Equal(gotRepos, []string{"o/r"}) {
			t.Errorf("Programs called for %q, want [o/r]", gotRepos)
		}
		if r := v.get("e"); r.State != note.Done || srv.Ticket("ENG-1").Status != "Done" {
			t.Errorf("record %s, ticket %q", r.State, srv.Ticket("ENG-1").Status)
		}
	})

	t.Run("failed project read does not fall back", func(t *testing.T) {
		t.Parallel()
		v, srv, rec := setup(t)
		rec.Run.Programs = func(string) run.Programs {
			return run.Programs{GH: func(context.Context, ...string) ([]byte, error) {
				return nil, errors.New("identity work: no login")
			}}
		}
		_, skipped := v.run(rec)
		if r := v.get("e"); r.State != note.InReview || srv.Ticket("ENG-1").Status != "In Review" {
			t.Errorf("record %s, ticket %q", r.State, srv.Ticket("ENG-1").Status)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "identity work: no login") {
			t.Errorf("skipped %+v", skipped)
		}
	})

	t.Run("no project gh leaves stacked ticket open", func(t *testing.T) {
		t.Parallel()
		for name, programs := range map[string]func(string) run.Programs{
			"nil Run.Programs": nil,
			"nil GH":           func(string) run.Programs { return run.Programs{} },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				v := newVault(t)
				v.add("e", "state: IN_REVIEW\n"+jiraRecord+"pr: https://github.com/o/r/pull/5\nbranches: [part-1, part-2]\n")
				v.add("late", "state: DONE\nkind: issue\nref: jira:acme/ENG-2\nrepo: o/r\npr: https://github.com/o/r/pull/6\nbranches: [part-1, part-2]\n")
				srv := trackertest.NewJira(t,
					trackertest.JiraTicket{Key: "ENG-1", Status: "In Review"},
					trackertest.JiraTicket{Key: "ENG-2", Status: "In Review"},
				)
				gh := trackertest.New(t)
				// PR 5 closes ENG-1, so skipping the branch check would mark e DONE without reading part-2.
				gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 5}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/5", Body: fixesENG1})
				// PR 6 closes no ticket, so a final answer would falsely close late's ticket check with a warning.
				gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 6}, PullRequest: true, State: tracker.Merged, URL: "https://github.com/o/r/pull/6", Body: "Part 1"})
				rec := jiraReconciler(t, srv, gh)
				rec.GH = func(_ context.Context, args ...string) ([]byte, error) {
					t.Errorf("default Reconciler.GH called with %v", args)
					return nil, errors.New("unexpected")
				}
				rec.Run.Programs = programs
				rs, err := v.store.List(nil)
				if err != nil {
					t.Fatal(err)
				}
				plan := rec.Gather(t.Context(), rs)
				_, skipped, err := v.apply(plan)
				if err != nil {
					t.Fatal(err)
				}
				if r := v.get("e"); r.State != note.InReview || srv.Ticket("ENG-1").Status != "In Review" {
					t.Errorf("record %s, ticket %q", r.State, srv.Ticket("ENG-1").Status)
				}
				if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "gh is not available") {
					t.Errorf("skipped %+v", skipped)
				}
				if len(plan.warnings) != 0 || v.get("late").TicketPoint != "" {
					t.Errorf("late finalized without reading branches: warnings %q, ticket point %q", plan.warnings, v.get("late").TicketPoint)
				}
			})
		}
	})
}
