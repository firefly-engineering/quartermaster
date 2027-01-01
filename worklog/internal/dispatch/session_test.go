package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// followUpLine starts the prompt of a resumed session of o/r#11.
const followUpLine = "The work item r-11 (o/r#11) is dispatched to you again: continue the earlier work in this checkout. " +
	"If that work is not in your context, read https://github.com/o/r/issues/11 first."

// freshImplementLead starts the full prompt of a fresh dispatch of o/r#11 on claude.
const freshImplementLead = "Follow the `implement` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written. What it is given follows.\n\nhttps://github.com/o/r/issues/11"

// claude makes the fixture's one harness a claude one.
func (f *fixture) claude() {
	f.d.Config.Harness["glm"] = config.Harness{Kind: "claude"}
}

// again dispatches o/r#11 fresh once more, once its worker stopped and left it WAITING, and
// returns what it typed into rex.
func (f *fixture) again(t *testing.T, instruction string) string {
	t.Helper()
	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: more" })
	f.rex.ClearCalls()
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, instruction); err != nil {
		t.Fatal(err)
	}
	return f.rex.Writes()
}

// dispatched is a fixture with o/r#11 dispatched once on claude, and the session it got.
func dispatched(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.claude()
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	r := f.rec(t, "r-11")
	if _, err := uuid.Parse(r.Session); err != nil {
		t.Fatalf("session %q: %v", r.Session, err)
	}
	if want := " claude --session-id " + r.Session + "\n"; !strings.Contains(f.rex.Writes(), want) {
		t.Fatalf("rex writes:\n%s\nwant %q", f.rex.Writes(), want)
	}
	if r.Account != "claude" || r.Summary != freshSummary {
		t.Fatalf("account %q, summary %q", r.Account, r.Summary)
	}
	return f, r.Session
}

func TestFreshResumes(t *testing.T) {
	t.Parallel()
	f, session := dispatched(t)
	writes := f.again(t, "The check is red.")
	if want := " claude --resume " + session + "\n"; !strings.Contains(writes, want) {
		t.Errorf("rex writes:\n%s\nwant %q", writes, want)
	}
	if !strings.Contains(writes, "paste w1/p10 "+followUpLine+"\n\nThe check is red.\n\nWhen this is done") ||
		strings.Contains(writes, "/implement") || strings.Contains(writes, freshImplementLead) {
		t.Errorf("the prompt of a resumed session:\n%s", writes)
	}
	if r := f.rec(t, "r-11"); r.Session != session || r.Summary != freshSummary {
		t.Errorf("session %q, summary %q", r.Session, r.Summary)
	}
}

func TestFreshStartsANewSession(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		why    string
		change func(t *testing.T, f *fixture)
	}{
		{"the model changed", func(_ *testing.T, f *fixture) {
			f.d.Config.Models[0].Name = "other"
			f.d.Config.TierMinimum[config.DefaultTier] = "other"
		}},
		{"the account changed", func(_ *testing.T, f *fixture) {
			f.d.Config.Harness["glm"] = config.Harness{Kind: "claude", Account: "work"}
		}},
		{"the checkout was recreated", func(t *testing.T, f *fixture) {
			f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "forget", "issue-11")
			if err := os.RemoveAll(filepath.Join(f.root, "o", "r", "issue-11")); err != nil {
				t.Fatal(err)
			}
		}},
		{"no session to resume", func(t *testing.T, f *fixture) {
			f.set(t, "r-11", func(r *record.Record) { r.Session = "" })
		}},
	} {
		t.Run(c.why, func(t *testing.T) {
			t.Parallel()
			f, session := dispatched(t)
			c.change(t, f)
			writes := f.again(t, "")
			r := f.rec(t, "r-11")
			if r.Session == session || !strings.Contains(writes, " claude --session-id "+r.Session+"\n") {
				t.Errorf("session %q after %q, rex writes:\n%s", r.Session, session, writes)
			}
			if r.Summary != "fresh agent: "+c.why || !strings.Contains(writes, freshImplementLead) {
				t.Errorf("summary %q, rex writes:\n%s", r.Summary, writes)
			}
		})
	}
}

// A resumed agent that never starts is replaced once by a new one, its tab closed first.
func TestFreshResumeFails(t *testing.T) {
	t.Parallel()
	f, session := dispatched(t)
	f.rex.Edit(func(s *rextest.State) { s.Exits = map[string]string{"--resume": "No conversation found\n"} })
	f.d.patience = 50 * time.Millisecond
	writes := f.again(t, "")
	r := f.rec(t, "r-11")
	want := "paste w1/p10 claude --resume " + session + "\nsend-key w1/p10 enter\nclose w1/t10\nwindow new w1 "
	if !strings.Contains(writes, want) || !strings.Contains(writes, "paste w1/p11 claude --session-id "+r.Session+"\n") {
		t.Errorf("rex writes:\n%s", writes)
	}
	if r.Session == session || r.State != note.InProgress || r.Pane != "w1/p11" || r.Summary != "fresh agent: the session could not be resumed" {
		t.Errorf("record %+v", r)
	}
	if !strings.Contains(writes, freshImplementLead) {
		t.Errorf("the new agent's prompt is not the full one:\n%s", writes)
	}
}

// A resumed agent that is running and reporting but never settles within Patience is a slow start,
// not a lost session: its tab is closed and the dispatch fails without replacing the session.
func TestFreshResumeNotSettledNotReplaced(t *testing.T) {
	t.Parallel()
	f, session := dispatched(t)
	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: more" })
	f.rex.Edit(func(s *rextest.State) { s.StartReports = map[string][]string{"claude": {rex.Working}} })
	f.rex.ClearCalls()
	f.d.patience = 30 * time.Millisecond
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	var notSettled *rex.NotSettledError
	if !errors.As(err, &notSettled) {
		t.Fatalf("got %v, want *rex.NotSettledError", err)
	}
	writes := f.rex.Writes()
	if !strings.Contains(writes, "paste w1/p10 claude --resume "+session+"\nsend-key w1/p10 enter\nclose w1/t10\n") ||
		strings.Contains(writes, "--session-id") {
		t.Errorf("rex writes:\n%s", writes)
	}
	if r := f.rec(t, "r-11"); r.Session != session || r.State != note.Waiting {
		t.Errorf("record %+v, want session %q and WAITING", r, session)
	}
}

// A harness of another kind has no session, and drops an earlier claude one.
func TestFreshOtherKindHasNoSession(t *testing.T) {
	t.Parallel()
	f, _ := dispatched(t)
	f.d.Config.Harness["glm"] = config.Harness{Kind: "omp"}
	writes := f.again(t, "")
	if r := f.rec(t, "r-11"); r.Session != "" || r.Account != "" || r.Summary != freshSummary || strings.Contains(writes, "--session-id") {
		t.Errorf("record %+v, rex writes:\n%s", r, writes)
	}
}

// An antigravity record keeps no id: the next dispatch in its checkout passes --continue, and a
// changed model, account or checkout starts agy without it, with the whole prompt.
func TestFreshContinuesAntigravity(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		why    string // "" resumes
		change func(t *testing.T, f *fixture)
	}{
		{"", func(*testing.T, *fixture) {}},
		{"the model changed", func(_ *testing.T, f *fixture) {
			f.d.Config.Models[0].Name = "other"
			f.d.Config.TierMinimum[config.DefaultTier] = "other"
		}},
		{"the account changed", func(_ *testing.T, f *fixture) {
			h := f.d.Config.Harness["glm"]
			h.Account = "work"
			f.d.Config.Harness["glm"] = h
		}},
		{"the checkout was recreated", func(t *testing.T, f *fixture) {
			f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "forget", "issue-11")
			if err := os.RemoveAll(filepath.Join(f.root, "o", "r", "issue-11")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.why, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.antigravity(t, "{}")
			if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
				t.Fatal(err)
			}
			if r := f.rec(t, "r-11"); r.Session != "" || r.Account != "antigravity" || strings.Contains(f.rex.Writes(), "--continue") {
				t.Fatalf("record %+v, rex writes:\n%s", r, f.rex.Writes())
			}
			c.change(t, f)
			writes := f.again(t, "")
			r := f.rec(t, "r-11")
			full := strings.Contains(writes, "/implement https://github.com/o/r/issues/11")
			if c.why == "" {
				if !strings.Contains(writes, " agy --continue\n") || full || !strings.Contains(writes, followUpLine) || r.Summary != freshSummary {
					t.Errorf("summary %q, rex writes:\n%s", r.Summary, writes)
				}
				return
			}
			if strings.Contains(writes, "--continue") || !full || r.Summary != "fresh agent: "+c.why {
				t.Errorf("summary %q, rex writes:\n%s", r.Summary, writes)
			}
		})
	}
}
