package rex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

const (
	sess  = "session:s1"
	shell = "block:b1"
	agent = "block:b2"
)

// fakeRex answers rex's calls from a session sess with two blocks: shell, a bare login shell, and
// agent, a claude under it. status is what program_status answers for agent, and taken what it
// answers instead once a paste has landed, when taken is set; calls records every call but the
// read-only ones.
type fakeRex struct {
	t             *testing.T
	fg            string // foreground process name for agent; "" is "claude"
	status, taken string
	nextStatus    func() string
	calls         []string
	// started is false until a paste lands in agent, before which it holds only its shell.
	started, pasted bool
}

func (f *fakeRex) run(_ context.Context, args ...string) ([]byte, error) {
	if args[0] != "api" {
		f.calls = append(f.calls, strings.Join(args, " "))
		switch args[0] {
		case "capture":
			return []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\n"), nil
		case "send-key":
			return nil, nil
		}
		f.t.Fatalf("unexpected rex %q", args)
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(args[3]), &in); err != nil {
		f.t.Fatal(err)
	}
	switch m := args[2]; m {
	case "session.list":
		return []byte(`{"sessions":[{"session_id":"` + sess + `","label":"web"}]}`), nil
	case "session.list_blocks":
		if in["session_id"] != sess {
			return nil, notFoundExit(args, "session_not_found")
		}
		return []byte(`{"blocks":[{"block_id":"` + shell + `","label":"shell","window_id":"window:w1"},` +
			`{"block_id":"` + agent + `","label":"web-claude","window_id":"window:w2"}]}`), nil
	case "block.method":
		bare := `{"child":{"pid":10,"name":"login"},"foreground":{"pid":11,"name":"fish","cwd":"/src/web"},"ancestors":[{"pid":10,"name":"login"}]}`
		switch {
		case in["method"] == "process" && (in["block_id"] == shell || !f.started):
			return []byte(bare), nil
		case in["method"] == "process":
			name := f.fg
			if name == "" {
				name = "claude"
			}
			return []byte(fmt.Sprintf(`{"child":{"pid":20,"name":"login"},"foreground":{"pid":22,"name":%q,"cwd":"/src/web"},`+
				`"ancestors":[{"pid":21,"name":"fish"},{"pid":20,"name":"login"}]}`, name)), nil
		case in["method"] == "program_status" && f.nextStatus != nil:
			return []byte(f.nextStatus()), nil
		case in["method"] == "program_status" && f.pasted && f.taken != "":
			return []byte(f.taken), nil
		case in["method"] == "program_status":
			return []byte(f.status), nil
		}
	case "block.event":
		f.started, f.pasted = true, true
		f.calls = append(f.calls, m+" "+in["event"].(map[string]any)["payload"].(map[string]any)["text"].(string))
		return []byte(`{}`), nil
	case "session.create":
		f.calls = append(f.calls, m+" "+args[3])
		label, _ := in["label"].(string)
		return json.Marshal(map[string]string{"session_id": "session:s2", "label": label})
	case "session.set_block_label", "session.set_window_label", "session.close_window":
		f.calls = append(f.calls, m+" "+args[3])
		if (m == "session.close_window" || m == "session.set_window_label") && in["window_id"] != "window:w2" {
			return nil, notFoundExit(args, "not_found")
		}
		return []byte(`{}`), nil
	}
	f.t.Fatalf("unexpected rex %q", args)
	return nil, nil
}

func notFoundExit(args []string, code string) error {
	return &ExitError{Args: args, Stderr: []byte(fmt.Sprintf("Error: stream response \"control-2\" failed: gone (status=404 code=%s)\n", code))}
}

func status(state string, pid int) string { return statusAt(state, pid, "2026-11-09T10:00:00Z") }

// statusAt is a status whose root record rex last updated at at.
func statusAt(state string, pid int, at string) string {
	return fmt.Sprintf(`{"records":[{"state":%q,"app":"claude-code","owner":{"pid":%d,"name":"claude"},"updated_at":%q}]}`, state, pid, at)
}

func supervisedStatus(state string, pid int, app string) string {
	return fmt.Sprintf(`{"records":[{"state":%q,"app":%q,"effective_app":%q,"owner":{"pid":%d,"name":"playpen"},"updated_at":"2026-11-09T10:00:00Z"}]}`, state, app, app, pid)
}

func TestAgentList(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, status, want string }{
		{"the foreground program's own report", status("working", 22), "working"},
		{"a record an exited program left", status("idle", 99), ""},
		{"no report at all", `{"records":[]}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRex{t: t, status: tt.status, started: true}
			got, err := Client{Run: f.run}.AgentList(t.Context())
			want := []Agent{{Kind: "claude", Name: "web-claude", Workspace: sess, Tab: sess + "/window:w2", Pane: sess + "/" + agent, Cwd: "/src/web", Status: tt.want}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

func TestSupervisedAgent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, fg           string
		status             string
		wantKind, wantStat string
	}{
		{"claude under playpen", "playpen", supervisedStatus("working", 22, "claude-code"), "claude", "working"},
		{"claude in a guest, under ssh", "ssh", strings.ReplaceAll(supervisedStatus("working", 22, "claude-code"), "playpen", "ssh"), "claude", "working"},
		{"supervisor with no report", "playpen", `{"records":[]}`, "", ""},
		{"stale report from another pid", "playpen", supervisedStatus("idle", 99, "claude-code"), "", ""},
		{"report owned by another program", "playpen", status("idle", 22), "", ""},
		{"report with no app", "playpen", supervisedStatus("idle", 22, ""), "", ""},
		{"non-root report", "playpen", `{"records":[{"id":"sub","state":"idle","app":"claude-code","owner":{"pid":22,"name":"playpen"}}]}`, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRex{t: t, fg: tt.fg, status: tt.status, started: true}
			c := Client{Run: f.run}
			got, err := c.AgentList(t.Context())
			var want []Agent
			if tt.wantKind != "" {
				want = []Agent{{Kind: tt.wantKind, Name: "web-claude", Workspace: sess, Tab: sess + "/window:w2", Pane: sess + "/" + agent, Cwd: "/src/web", Status: tt.wantStat, Remote: tt.fg == "ssh"}}
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("AgentList = %+v, %v; want %+v", got, err, want)
			}
			p, err := c.PaneGet(t.Context(), sess+"/"+agent)
			wantPane := Pane{ID: sess + "/" + agent, Workspace: sess, Tab: sess + "/window:w2", Cwd: "/src/web", Kind: tt.wantKind, Status: tt.wantStat, Remote: tt.fg == "ssh"}
			if err != nil || p != wantPane {
				t.Fatalf("PaneGet = %+v, %v; want %+v", p, err, wantPane)
			}
		})
	}
}

func TestAgentStartSupervised(t *testing.T) {
	t.Parallel()
	t.Run("claude under playpen starts", func(t *testing.T) {
		t.Parallel()
		f := &fakeRex{t: t, fg: "playpen", status: supervisedStatus("idle", 22, "claude-code")}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: time.Second, Settle: time.Millisecond}
		if err := c.AgentStart(t.Context(), "r-1", "playpen", sess+"/"+agent, []string{"run", "--policy", "p"}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("supervisor with no agent never starts", func(t *testing.T) {
		t.Parallel()
		f := &fakeRex{t: t, fg: "playpen", status: `{"records":[]}`}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: 20 * time.Millisecond}
		if err := c.AgentStart(t.Context(), "r-1", "playpen", sess+"/"+agent, nil); err == nil || !strings.Contains(err.Error(), "did not start") {
			t.Fatalf("got %v, want did not start", err)
		}
	})
	t.Run("blocked agent under playpen waits on a question", func(t *testing.T) {
		t.Parallel()
		f := &fakeRex{t: t, fg: "playpen", status: supervisedStatus("blocked", 22, "claude-code")}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: 20 * time.Millisecond}
		if err := c.AgentStart(t.Context(), "r-1", "playpen", sess+"/"+agent, nil); err == nil || !strings.Contains(err.Error(), "waiting on a question") {
			t.Fatalf("got %v, want waiting on a question", err)
		}
	})
}

func TestPaneGetGone(t *testing.T) {
	t.Parallel()
	c := Client{Run: (&fakeRex{t: t}).run}
	for _, id := range []string{sess + "/block:gone", "session:gone/" + shell} {
		if _, err := c.PaneGet(t.Context(), id); Code(err) != PaneNotFound {
			t.Errorf("PaneGet(%s): %v, code %q", id, err, Code(err))
		}
	}
	p, err := c.PaneGet(t.Context(), sess+"/"+shell)
	if want := (Pane{ID: sess + "/" + shell, Workspace: sess, Tab: sess + "/window:w1", Cwd: "/src/web"}); err != nil || p != want {
		t.Fatalf("got %+v, %v; want %+v", p, err, want)
	}
}

func TestTabClose(t *testing.T) {
	t.Parallel()
	c := Client{Run: (&fakeRex{t: t}).run}
	if err := c.TabClose(t.Context(), sess+"/window:w2"); err != nil {
		t.Fatal(err)
	}
	if err := c.TabClose(t.Context(), sess+"/window:gone"); Code(err) != TabNotFound {
		t.Fatalf("%v, code %q", err, Code(err))
	}
}

func TestWorkspaceCreateEmpty(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t}
	c := Client{Run: f.run}
	got, err := c.WorkspaceCreateEmpty(t.Context(), "quartermaster")
	want := Workspace{ID: "session:s2", Label: "quartermaster"}
	if err != nil || got != want {
		t.Fatalf("WorkspaceCreateEmpty = %+v, %v; want %+v", got, err, want)
	}
	if wantCalls := []string{`session.create {"label":"quartermaster"}`}; !slices.Equal(f.calls, wantCalls) {
		t.Fatalf("calls %q, want %q", f.calls, wantCalls)
	}
	emptyID := Client{Run: func(context.Context, ...string) ([]byte, error) { return []byte(`{}`), nil }}
	if _, err := emptyID.WorkspaceCreateEmpty(t.Context(), "quartermaster"); err == nil {
		t.Fatal("empty session_id succeeded")
	}
}

func TestTabRename(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t}
	c := Client{Run: f.run}
	if err := c.TabRename(t.Context(), sess+"/window:w2", "quartermaster-518 fix CI"); err != nil {
		t.Fatal(err)
	}
	want := `session.set_window_label {"label":"quartermaster-518 fix CI","session_id":"session:s1","window_id":"window:w2"}`
	if !slices.Equal(f.calls, []string{want}) {
		t.Fatalf("calls %q, want [%q]", f.calls, want)
	}
	if err := c.TabRename(t.Context(), sess+"/window:gone", "x"); Code(err) != TabNotFound {
		t.Fatalf("%v, code %q", err, Code(err))
	}
	if err := c.TabRename(t.Context(), "bad-id", "x"); err == nil {
		t.Fatal("bad tab id succeeded")
	}
}

func TestTabOf(t *testing.T) {
	t.Parallel()
	c := Client{Run: (&fakeRex{t: t}).run}
	tab, panes, err := c.TabOf(t.Context(), sess+"/"+agent)
	if err != nil || tab != sess+"/window:w2" || !slices.Equal(panes, []string{sess + "/" + agent}) {
		t.Fatalf("TabOf = %q, %q, %v", tab, panes, err)
	}
	for _, id := range []string{sess + "/block:gone", "session:gone/" + shell} {
		if _, _, err := c.TabOf(t.Context(), id); Code(err) != PaneNotFound {
			t.Errorf("TabOf(%s): %v, code %q", id, err, Code(err))
		}
	}
}

func TestAgentStart(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t, status: status("idle", 22)}
	c := Client{Run: f.run, Tick: time.Millisecond, Patience: time.Second, Settle: time.Millisecond}
	if err := c.AgentStart(t.Context(), "web-claude", "claude", sess+"/"+agent, []string{"--model", "it's"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`session.set_block_label {"block_id":"block:b2","label":"web-claude","session_id":"session:s1"}`,
		`block.event claude --model 'it'\''s'`,
		"send-key -s session:s1 -b block:b2 enter",
	}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestAgentStartSettle(t *testing.T) {
	t.Parallel()
	t.Run("working then idle waits for settle", func(t *testing.T) {
		t.Parallel()
		const settle = 25 * time.Millisecond
		var polls int
		var idleAt time.Time
		f := &fakeRex{t: t, nextStatus: func() string {
			polls++
			if polls <= 2 {
				return statusAt("working", 22, "2026-11-09T10:00:00Z")
			}
			if idleAt.IsZero() {
				idleAt = time.Now()
			}
			return statusAt("idle", 22, "2026-11-09T10:00:01Z")
		}}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: time.Second, Settle: settle}
		if err := c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil); err != nil {
			t.Fatal(err)
		}
		if idleAt.IsZero() {
			t.Fatal("returned before idle was reported")
		}
		if held := time.Since(idleAt); held < settle {
			t.Fatalf("idle held %s, want at least %s", held, settle)
		}
	})
	t.Run("new idle report resets settle", func(t *testing.T) {
		t.Parallel()
		const settle = 25 * time.Millisecond
		var firstIdle, secondIdle time.Time
		f := &fakeRex{t: t, nextStatus: func() string {
			if firstIdle.IsZero() {
				firstIdle = time.Now()
				return statusAt("idle", 22, "2026-11-09T10:00:00Z")
			}
			if secondIdle.IsZero() && time.Since(firstIdle) >= 10*time.Millisecond {
				secondIdle = time.Now()
			}
			if !secondIdle.IsZero() {
				return statusAt("idle", 22, "2026-11-09T10:00:01Z")
			}
			return statusAt("idle", 22, "2026-11-09T10:00:00Z")
		}}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: time.Second, Settle: settle}
		if err := c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil); err != nil {
			t.Fatal(err)
		}
		if secondIdle.IsZero() {
			t.Fatal("returned before the second idle report")
		}
		if held := time.Since(secondIdle); held < settle {
			t.Fatalf("second idle held %s, want at least %s", held, settle)
		}
	})
	t.Run("done settles", func(t *testing.T) {
		t.Parallel()
		const settle = 15 * time.Millisecond
		var doneAt time.Time
		f := &fakeRex{t: t, nextStatus: func() string {
			if doneAt.IsZero() {
				doneAt = time.Now()
			}
			return statusAt("done", 22, "2026-11-09T10:00:00Z")
		}}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: time.Second, Settle: settle}
		if err := c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil); err != nil {
			t.Fatal(err)
		}
		if held := time.Since(doneAt); held < settle {
			t.Fatalf("done held %s, want at least %s", held, settle)
		}
	})
	checkUnsettled := func(t *testing.T, err error, wantStatus string) {
		t.Helper()
		if err == nil {
			t.Fatal("succeeded without settling")
		}
		var notStarted *NotStartedError
		if errors.As(err, &notStarted) || strings.Contains(err.Error(), "did not start") ||
			strings.Contains(err.Error(), "reported no status") || strings.Contains(err.Error(), "waiting on a question") {
			t.Fatalf("misleading error: %v", err)
		}
		var notSettled *NotSettledError
		if !errors.As(err, &notSettled) || notSettled.Command != "agy" || notSettled.Pane != sess+"/"+agent || notSettled.Status != wantStatus {
			t.Fatalf("got %T (%v), want *NotSettledError with status %q", err, err, wantStatus)
		}
	}
	t.Run("still working at patience", func(t *testing.T) {
		t.Parallel()
		f := &fakeRex{t: t, status: status("working", 22)}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: 20 * time.Millisecond, Settle: 5 * time.Millisecond}
		checkUnsettled(t, c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil), Working)
	})
	t.Run("never quiet at patience", func(t *testing.T) {
		t.Parallel()
		var n int
		f := &fakeRex{t: t, nextStatus: func() string {
			n++
			return statusAt("idle", 22, fmt.Sprintf("2026-11-09T10:00:%02dZ", n))
		}}
		c := Client{Run: f.run, Tick: time.Millisecond, Patience: 25 * time.Millisecond, Settle: 10 * time.Millisecond}
		checkUnsettled(t, c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil), Idle)
	})
}

func TestAgentStartNeverRuns(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t}
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := f.run(ctx, args...)
		f.started = false // the program exits at once, leaving the shell
		return out, err
	}
	c := Client{Run: run, Tick: time.Millisecond, Patience: 20 * time.Millisecond}
	if err := c.AgentStart(t.Context(), "web-claude", "claude", sess+"/"+agent, nil); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("got %v", err)
	}
}

func TestAgentStartNoStatus(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t, status: `{"records":[]}`} // claude waiting on its folder-trust question
	c := Client{Run: f.run, Tick: time.Millisecond, Patience: 20 * time.Millisecond}
	err := c.AgentStart(t.Context(), "web-claude", "claude", sess+"/"+agent, nil)
	if err == nil || !strings.Contains(err.Error(), "reported no status") {
		t.Fatalf("got %v", err)
	}
	if last := f.calls[len(f.calls)-1]; last != "send-key -s session:s1 -b block:b2 enter" {
		t.Fatalf("typed after the start's Enter: %q", last)
	}
}

func TestAgentStartBlocked(t *testing.T) {
	t.Parallel()
	f := &fakeRex{t: t, status: status("blocked", 22)} // a folder-trust question reported as blocked
	c := Client{Run: f.run, Tick: time.Millisecond, Patience: 20 * time.Millisecond}
	err := c.AgentStart(t.Context(), "web-agy", "agy", sess+"/"+agent, nil)
	if err == nil || !strings.Contains(err.Error(), "waiting on a question") {
		t.Fatalf("got %v", err)
	}
	if last := f.calls[len(f.calls)-1]; last != "send-key -s session:s1 -b block:b2 enter" {
		t.Fatalf("typed after the start's Enter: %q", last)
	}
}

// TestAgentPrompt pastes the prompt, presses Enter, and returns once the agent took it: a report
// recorded after the one read before the paste whose status is working, blocked or done.
func TestAgentPrompt(t *testing.T) {
	t.Parallel()
	const later = "2026-11-09T10:00:01Z"
	for _, tt := range []struct{ name, before, after string }{
		{"working after paste", status("idle", 22), statusAt("working", 22, later)},
		{"blocked on an approval", status("done", 22), statusAt("blocked", 22, later)},
		{"a turn done between looks", status("idle", 22), statusAt("done", 22, later)},
		{"a first report working", `{"records":[]}`, status("working", 22)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRex{t: t, status: tt.before, taken: tt.after, started: true}
			c := Client{Run: f.run, Tick: time.Millisecond, PromptPatience: time.Second}
			if err := c.AgentPrompt(t.Context(), sess+"/"+agent, "line one\nline two"); err != nil {
				t.Fatal(err)
			}
			if want := []string{"block.event line one\nline two", "send-key -s session:s1 -b block:b2 enter"}; !slices.Equal(f.calls, want) {
				t.Fatalf("calls %q, want %q", f.calls, want)
			}
		})
	}
}

// TestAgentPromptNotTaken fails a prompt the agent never took: an unchanged report (even working,
// blocked or done), or a new idle report, quoting the last 5 lines of its screen.
func TestAgentPromptNotTaken(t *testing.T) {
	t.Parallel()
	const later = "2026-11-09T10:00:01Z"
	for _, tt := range []struct{ name, before, after string }{
		{"unchanged idle", status("idle", 22), ""},
		{"new idle report", status("idle", 22), statusAt("idle", 22, later)},
		{"first report idle", `{"records":[]}`, status("idle", 22)},
		{"unchanged working", status("working", 22), status("working", 22)},
		{"unchanged blocked", status("blocked", 22), status("blocked", 22)},
		{"unchanged done", status("done", 22), status("done", 22)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeRex{t: t, status: tt.before, taken: tt.after, started: true}
			c := Client{Run: f.run, Tick: time.Millisecond, PromptPatience: 20 * time.Millisecond}
			err := c.AgentPrompt(t.Context(), sess+"/"+agent, "go")
			if err == nil || !strings.Contains(err.Error(), "prompt not taken by "+sess+"/"+agent) ||
				!strings.HasSuffix(err.Error(), "\nthree\nfour\nfive\nsix\nseven") || strings.Contains(err.Error(), "two") {
				t.Fatalf("got %v", err)
			}
			if last := f.calls[len(f.calls)-1]; last != "capture -s session:s1 -b block:b2 --trim --unwrap" {
				t.Fatalf("last call %q, want the screen's capture", last)
			}
		})
	}
}

func TestAgentRead(t *testing.T) {
	t.Parallel()
	c := Client{Run: (&fakeRex{t: t}).run}
	if out, err := c.AgentRead(t.Context(), sess+"/"+agent, 2); err != nil || string(out) != "six\nseven\n" {
		t.Fatalf("read %q, %v", out, err)
	}
}

func TestBadID(t *testing.T) {
	t.Parallel()
	if _, err := (Client{Run: (&fakeRex{t: t}).run}).PaneGet(t.Context(), "w1:p1"); err == nil {
		t.Fatal("a pane id with no session read")
	}
}

// New runs the executable with exactly the environment given, and reports a failed call with
// its standard error, else its standard output.
func TestNewRunsTheExecutable(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ script, want string }{
		{"echo out; echo 'no rex server running' >&2; exit 1\n", "rex api call session.list: no rex server running"},
		{"echo \" $QM_PROBE \"; exit 1\n", "rex api call session.list: injected"},
	} {
		bin := filepath.Join(t.TempDir(), "rex")
		if err := exectest.WriteScript(bin, c.script); err != nil {
			t.Fatal(err)
		}
		if _, err := New(bin, []string{"QM_PROBE=injected"}).WorkspaceList(t.Context()); err == nil || err.Error() != c.want {
			t.Errorf("err %v, want %q", err, c.want)
		}
	}
}

// TestNewWithNoPath is rex not found, which every call reports.
func TestNewWithNoPath(t *testing.T) {
	t.Parallel()
	c := New("", nil)
	if c.Run != nil {
		t.Error("a client with no rex has a runner")
	}
	if _, err := c.WorkspaceList(t.Context()); err == nil || err.Error() != "rex not found on PATH" {
		t.Errorf("err %v", err)
	}
}

// TestExitErrorVerb names a failed call by its method or command, never by a flag.
func TestExitErrorVerb(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"api", "call", "session.list", "{}"}, "rex api call session.list: gone"},
		{[]string{"capture", "-s", sess, "-b", agent, "--trim", "--unwrap"}, "rex capture: gone"},
		{[]string{"-S", "studio", "window", "new", "-s", sess}, "rex window new: gone"},
		{[]string{"send-key", "-s", sess, "-b", agent, "enter"}, "rex send-key: gone"},
		{[]string{"new", "web", "-c", "/src/web", "--json"}, "rex new: gone"},
		{[]string{"window", "new", "-s", sess, "web", "-c", "/src/web"}, "rex window new: gone"},
	} {
		if got := (&ExitError{Args: c.args, Stderr: []byte("gone\n")}).Error(); got != c.want {
			t.Errorf("%q: %q, want %q", c.args, got, c.want)
		}
	}
}
