package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

const guestWS = "/ws/o/r/issue-1"

// inGuest is a refresh of a vault whose run of guestWS is in a guest, up, of the environment box. Its
// programs are fakes: what the guest says of its report is the test's (says).
type inGuest struct {
	*vault
	t    *testing.T
	tart *vmtest.Fake
	vm   vm.VM
	rex  *rextest.Fake
	rec  Reconciler
	name string
	// before, when not nil, is called before each call of the vm's programs, with its last argument.
	before func(line string)
}

func newInGuest(t *testing.T) *inGuest {
	t.Helper()
	g := &inGuest{vault: newVault(t), t: t, tart: vmtest.New(t), rex: rextest.New(t)}
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projects := config.Projects{Root: "/src"}
	cfg := config.Config{Projects: projects, Harness: map[string]config.Harness{"box": {Kind: "claude"}},
		Environment: map[string]config.Environment{"box": {Kind: config.KindVM, Base: "path:/guests#agent", SSHKey: key, SSHUser: "devbox", MemoryGB: 8}}}
	v, err := vm.New(cfg, "box", vm.Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Dir: t.TempDir(),
		Host: g.tart.Host(), Run: g.call, Start: g.tart.Start, Bounds: vm.Bounds{Boot: 5 * time.Second, Look: time.Second, Poll: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Build(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	guest, err := v.StartGuest(t.Context(), "o/r", "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	g.name, g.vm = guest.Name, v
	g.rec = Reconciler{Rex: g.rex.Client(), Git: noGit, Projects: projects,
		Run: run.Settings{Published: func(r *record.Record) bool { return dispatch.Published(cfg, r) }},
		Environment: environment.Set{Default: v, ByName: map[string]environment.Environment{"box": v},
			Name: func(_, claimed string) string { return claimed }}}
	return g
}

// call is vm.Paths.Run.
func (g *inGuest) call(ctx context.Context, c command.Call) ([]byte, error) {
	if g.before != nil && len(c.Args) > 0 {
		g.before(c.Args[len(c.Args)-1])
	}
	return g.tart.Run(ctx, c)
}

// says has the guest's report be this, "" for none.
func (g *inGuest) says(report string) {
	g.tart.Edit(func(s *vmtest.State) {
		s.Exits, s.Says = map[string]int{}, map[string]string{publish.ReportFile: report}
		if report == "" {
			s.Exits[publish.ReportFile] = vm.NoReport
		}
	})
}

// opens has rex list the run's tab, whose agent waits, or no more.
func (g *inGuest) opens(open bool) {
	g.rex.Edit(func(s *rextest.State) {
		s.Sessions = nil
		if open {
			s.Agent(rex.Agent{Kind: "claude", Name: "mine", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		}
	})
}

// stop stops the guest as a restart of the host does.
func (g *inGuest) stop() {
	g.t.Helper()
	if _, err := g.tart.Run(g.t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", g.name}}); err != nil {
		g.t.Fatal(err)
	}
}

// is checks the guest's state, "running" or "stopped": it is never deleted here.
func (g *inGuest) is(when, state string) {
	g.t.Helper()
	if m := g.tart.Machine(g.name); m.State != state {
		g.t.Errorf("%s: the guest is %q, want %s", when, m.State, state)
	}
}

func (g *inGuest) started() bool {
	return slices.ContainsFunc(g.tart.Calls(), func(c string) bool { return strings.HasPrefix(c, "tart run") })
}

func reportJSON(t *testing.T, summary string) (body, hash string) {
	t.Helper()
	b, err := json.Marshal(publish.Report{State: publish.ReportWaiting, Summary: summary})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := publish.ParseReport(b, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return string(b), rep.Hash
}

const guestRecord = "kind: issue\ntitle: t\nrepo: o/r\nharness: box\nenvironment: box\nws: " + guestWS + "\n"

// The guest of a run that waits is stopped, not deleted, once rex lists its tab no more, in every phase a
// run waits in, and no later refresh starts it. While the tab is there, it is up.
func TestGuestOfAWaitingRunRests(t *testing.T) {
	t.Parallel()
	asks, asked := reportJSON(t, "question: which db?")
	stuck, stuckHash := reportJSON(t, "stuck: no db")
	for phase, c := range map[record.Phase]struct{ report, fm string }{
		record.PhaseQuestion:      {asks, "summary: 'question: which db?'\nreport: " + asked + "\n"},
		record.PhaseStuck:         {stuck, "summary: 'stuck: no db'\nreport: " + stuckHash + "\n"},
		record.PhaseStalled:       {"", "summary: 'stalled: worker idle in pane w1/p1'\n"},
		record.PhaseExited:        {"", "summary: 'exited: pane w1/p1 is gone'\n"},
		record.PhaseRefusedReport: {"{", "summary: 'stalled: bad; worker idle in pane w1/p1'\n"},
		record.PhaseRefused:       {asks, "summary: 'publish refused: deny: a file'\nreport: " + asked + "\n"},
	} {
		for _, pane := range []string{"pane: w1/p1\n", ""} {
			t.Run(string(phase)+" "+strings.TrimSpace(pane), func(t *testing.T) {
				t.Parallel()
				g := newInGuest(t)
				g.says(c.report)
				g.add("r", "state: WAITING\nphase: "+string(phase)+"\n"+guestRecord+pane+c.fm)
				if pane != "" {
					g.opens(true)
					for range 3 {
						g.run(g.rec)
					}
					g.is("its tab is open", "running")
					g.opens(false)
				}
				for range 2 { // the first may have something to write
					g.run(g.rec)
				}
				g.is("no tab", "stopped")
				if r := g.get("r"); r.State != note.Waiting || r.Phase != phase || r.WS != guestWS {
					t.Errorf("record %+v", r)
				}
				g.tart.Forget()
				before := g.all()
				plan := g.gather(g.rec)
				if w := plan.Warnings(); len(w) != 0 {
					t.Errorf("warnings %q", w)
				}
				g.run(g.rec)
				g.is("a later refresh", "stopped")
				_, skipped := g.run(g.rec)
				if told := len(skipped) == 1 && strings.Contains(skipped[0].Reason, "`worklog publish r` reads it again"); told != (phase != record.PhaseRefused) {
					t.Errorf("skipped %+v", skipped)
				}
				if g.started() || g.all() != before {
					t.Errorf("a later refresh started it: %q", g.tart.Calls())
				}
			})
		}
	}
}

// A guest that rest did not stop is started and its report read, and only then rests: one that the host's
// restart stopped, before the run rested or after it was in review.
func TestUnreadReportInAStoppedGuest(t *testing.T) {
	t.Parallel()
	_, asked := reportJSON(t, "question: which db?")
	next, hash := reportJSON(t, "stuck: no db")
	for name, stop := range map[string]func(*inGuest){
		"the host restarted": (*inGuest).stop,
		"rested in review": func(g *inGuest) {
			g.add("r", "state: IN_REVIEW\n"+guestRecord)
			g.run(g.rec)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newInGuest(t)
			stop(g)
			g.is("before", "stopped")
			g.says(next)
			g.add("r", "state: WAITING\nphase: question\nsummary: 'question: which db?'\nreport: "+asked+"\n"+guestRecord)
			g.run(g.rec)
			if r := g.get("r"); r.Phase != record.PhaseStuck || r.Report != hash {
				t.Errorf("its report was not read: %+v", r)
			}
			g.is("its report was taken in", "running")
			g.run(g.rec)
			g.is("nothing more to take in", "stopped")
		})
	}
}

// A report that could not be read keeps the guest up, and so do a tab that rex cannot be asked about and one
// closed only once the report was read.
func TestNoRestWithNoReadAfterTheTab(t *testing.T) {
	t.Parallel()
	asks, asked := reportJSON(t, "question: which db?")
	fm := "state: WAITING\nphase: question\nsummary: 'question: which db?'\nreport: " + asked + "\n" + guestRecord
	t.Run("unread", func(t *testing.T) {
		t.Parallel()
		g := newInGuest(t)
		g.says(asks)
		g.tart.Edit(func(s *vmtest.State) { s.Exits[publish.ReportFile] = 255 })
		g.add("r", fm)
		g.run(g.rec)
		g.is("its report was not read", "running")
		g.says(asks)
		g.run(g.rec)
		g.is("its report was read", "stopped")
	})
	t.Run("the tab closes at the read", func(t *testing.T) {
		t.Parallel()
		g := newInGuest(t)
		g.says(asks)
		g.opens(true)
		g.add("r", fm+"pane: w1/p1\n")
		closed := false
		g.before = func(line string) {
			if strings.Contains(line, publish.ReportFile) {
				closed = true
				g.opens(false)
			}
		}
		g.run(g.rec)
		if !closed {
			t.Error("its report was not read")
		}
		g.is("its tab was there before the read", "running")
		g.run(g.rec)
		g.is("its tab was gone before the read", "stopped")
	})
	t.Run("refused with no pane", func(t *testing.T) {
		t.Parallel()
		g := newInGuest(t)
		g.says("{")
		g.add("r", fm)
		for range 2 {
			if _, skipped := g.run(g.rec); len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "report skipped") {
				t.Errorf("skipped %+v", skipped)
			}
			g.is("only the refresh tells why", "running")
		}
	})
	t.Run("rex fails", func(t *testing.T) {
		t.Parallel()
		g := newInGuest(t)
		g.says(asks)
		g.add("r", fm+"pane: w1/p1\n")
		client := g.rec.Rex
		g.rec.Rex = rex.Client{}
		g.run(g.rec)
		g.is("rex did not answer", "running")
		g.rec.Rex = client
		g.run(g.rec)
		g.is("rex lists no such tab", "stopped")
	})
	t.Run("on another machine", func(t *testing.T) {
		t.Parallel()
		g := newInGuest(t)
		g.says(asks)
		g.add("r", fm+"pane: w1/p1\npane_machine: shirka\n")
		there := rextest.New(t)
		there.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "mine", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		})
		g.rec.Run.PaneAway = func(*record.Record) bool { return true }
		g.rec.Machines = map[string]rex.Client{"shirka": there.Client()}
		g.run(g.rec)
		g.is("its tab is there, and not here", "running")
		there.Edit(func(s *rextest.State) { s.Sessions = nil })
		g.opens(true)
		g.rec.Machines["shirka"] = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no route") }}
		g.run(g.rec)
		g.is("its machine does not answer", "running")
		g.rec.Machines["shirka"] = there.Client()
		g.run(g.rec)
		g.is("its tab is gone there, whatever is here", "stopped")
	})
}

// The guest of a run that no record accounts for is stopped and deleted, once, and told of. That of a run at
// work is left alone, as is a rework's that its record does not name yet, and as is any while a record cannot
// be read.
func TestGuestNoRecordAccountsFor(t *testing.T) {
	t.Parallel()
	const first = "state: IN_PROGRESS\n" + guestRecord
	for name, c := range map[string]struct {
		run    string // the guest's
		record string
		gone   bool
	}{
		"never claimed": {"issue-1", "state: TODO\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#1\n", true},
		"finished":      {"issue-1", "state: DONE\nkind: issue\ntitle: t\nrepo: o/r\nref: o/r#1\nenvironment: box\n", true},
		"another run's": {"issue-10", first, true},
		"at work":       {"issue-1", first, false},
		"a rework's":    {"issue-1+rework", first, false},
		"a spare one's": {"issue-1", "state: IN_PROGRESS\nkind: issue\ntitle: t\nrepo: o/r\nharness: box\nenvironment: box\nws: " + guestWS + "+rework\nspare_ws: " + guestWS + "\nspare_environment: box\n", false},
		"unreadable":    {"issue-1", "state: [\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newInGuest(t)
			g.says("")
			g.opens(true)
			if c.run != "issue-1" {
				if _, err := g.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil {
					t.Fatal(err)
				}
				guest, err := g.vm.StartGuest(t.Context(), "o/r", c.run)
				if err != nil {
					t.Fatal(err)
				}
				g.name = guest.Name
			}
			g.add("r", c.record)
			g.rec.Run.Store, g.rec.Run.Date = g.store, date
			recs, _ := g.store.List(nil)
			for i := range 2 {
				plan := g.rec.Gather(t.Context(), recs)
				told := 0
				for _, w := range plan.Warnings() {
					if strings.Contains(w, g.name+": deleted") {
						told++
					}
				}
				if want := c.gone && i == 0; (told == 1) != want {
					t.Errorf("refresh %d told of it %d times", i, told)
				}
			}
			if m := g.tart.Machine(g.name); (m.Name == "") != c.gone || !c.gone && m.State != "running" {
				t.Errorf("the guest is %+v", m)
			}
		})
	}
}
