package rextest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
)

func onDisk(f *Fake) rex.Client {
	c := rex.New(f.Bin, nil)
	c.Tick, c.Settle = time.Millisecond, time.Millisecond
	return c
}

// TestFake checks the fake through rex's client, in process and through its executable, as the
// tests that use it call it: its answers, the calls it logs, and the ones it is made to fail.
func TestFake(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", onDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := New(t)
			claude := rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/web", Status: rex.Idle}
			omp := rex.Agent{Kind: "omp", Name: "web-glm", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Cwd: "/src/web", Status: rex.Working}
			shell := rex.Pane{ID: "w1/p3", Workspace: "w1", Tab: "w1/t3", Cwd: "/src/web"}
			f.Edit(func(s *State) {
				s.Workspace("w1", "web")
				s.Agent(claude)
				s.Agent(omp)
				s.Pane(shell)
				s.Block("w1/p2").Screen = "one\ntwo\n"
			})
			r := c.client(f)

			if got, err := r.WorkspaceList(ctx); err != nil || !slices.Equal(got, []rex.Workspace{{ID: "w1", Label: "web"}}) {
				t.Errorf("WorkspaceList = %+v, %v", got, err)
			}
			if got, err := r.AgentList(ctx); err != nil || !slices.Equal(got, []rex.Agent{claude, omp}) {
				t.Errorf("AgentList = %+v, %v", got, err)
			}
			if got, err := r.PaneList(ctx); err != nil || len(got) != 3 || got[2] != shell {
				t.Errorf("PaneList = %+v, %v", got, err)
			}
			if _, err := r.PaneGet(ctx, "w1/p9"); rex.Code(err) != rex.PaneNotFound {
				t.Errorf("PaneGet of no pane: %v", err)
			}
			if got, err := r.AgentRead(ctx, "w1/p2", 1); err != nil || string(got) != "two\n" {
				t.Errorf("AgentRead = %q, %v", got, err)
			}
			root := rex.Pane{ID: "w9/p1", Workspace: "w9", Tab: "w9/t1", Cwd: "/src/api"}
			if got, err := r.WorkspaceCreate(ctx, "/src/api", "api"); err != nil || got != root {
				t.Errorf("WorkspaceCreate = %+v, %v", got, err)
			}
			pane, err := r.TabCreate(ctx, "w1", "/src/web", "web-claude")
			if err != nil || pane != "w1/p10" {
				t.Errorf("TabCreate = %q, %v", pane, err)
			}
			if err := r.AgentStart(ctx, "web-claude", "claude", pane, []string{"--model", "x y"}); err != nil {
				t.Error(err)
			}
			if got, err := r.PaneGet(ctx, pane); err != nil || got.Kind != "claude" || got.Status != rex.Idle {
				t.Errorf("PaneGet of the started agent = %+v, %v", got, err)
			}
			if err := r.AgentPrompt(ctx, pane, "two\nlines"); err != nil {
				t.Error(err)
			}
			if got, err := r.PaneGet(ctx, pane); err != nil || got.Kind != "claude" || got.Status != rex.Done {
				t.Errorf("PaneGet of the prompted agent = %+v, %v", got, err)
			}
			if err := r.TabClose(ctx, "w1/t10"); err != nil {
				t.Error(err)
			}
			if err := r.TabClose(ctx, "w1/t10"); rex.Code(err) != rex.TabNotFound {
				t.Errorf("TabClose of a closed tab: %v", err)
			}
			f.Edit(func(s *State) { s.Fail = map[string]string{"session.list": "", "prompt": "eaten"} })
			if _, err := r.AgentList(ctx); err == nil || err.Error() != "rex api call session.list: session.list failed" {
				t.Errorf("AgentList made to fail: %v", err)
			}
			if err := r.AgentPrompt(ctx, "w1/p1", "go"); err == nil || err.Error() != "rex api call block.event: eaten" {
				t.Errorf("AgentPrompt made to fail: %v", err)
			}

			want := "new api /src/api\n" +
				"window new w1 web-claude /src/web\n" +
				"label w1/p10 web-claude\n" +
				"paste w1/p10 claude --model 'x y'\n" +
				"send-key w1/p10 enter\n" +
				"paste w1/p10 two\nlines\n" +
				"send-key w1/p10 enter\n" +
				"close w1/t10\nclose w1/t10\n" +
				"paste w1/p1 go\n"
			if got := f.Writes(); got != want {
				t.Errorf("writes:\n%s\nwant:\n%s", got, want)
			}
			if calls := f.Calls(); calls[0] != "session.list" || !slices.Contains(calls, "capture w1/p2") {
				t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
			}
		})
	}
}

// TestFocus checks PaneFocus and FocusBack against the fake, in process and through its
// executable.
func TestFocus(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", onDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := New(t)
			f.Edit(func(s *State) {
				s.Workspace("w1", "web")
				s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"})
				s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2"})
				s.Focused = "w1/p1"
			})
			r := c.client(f)

			if err := r.PaneFocus(ctx, "w1/p2"); err != nil {
				t.Fatal(err)
			}
			if err := r.PaneFocus(ctx, "w1/p9"); rex.Code(err) != rex.PaneNotFound {
				t.Errorf("PaneFocus of no pane: %v", err)
			}
			if err := r.PaneFocus(ctx, "w9/p1"); rex.Code(err) != rex.PaneNotFound {
				t.Errorf("PaneFocus in no session: %v", err)
			}
			if err := r.PaneFocus(ctx, "p1"); err == nil {
				t.Error("PaneFocus of a bare id succeeded")
			}
			if pane, moved, err := r.FocusBack(ctx); err != nil || !moved || pane != "w1/p1" {
				t.Errorf("FocusBack = %q, %v, %v", pane, moved, err)
			}
			if pane, moved, err := r.FocusBack(ctx); err != nil || moved || pane != "" {
				t.Errorf("FocusBack with nowhere to go = %q, %v, %v", pane, moved, err)
			}
			if got, want := f.Writes(), "focus w1/p2\nfocus w1/p9\nfocus w9/p1\nfocus-back\nfocus-back\n"; got != want {
				t.Errorf("writes:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestTabRun checks TabRun against the fake, in process and through its executable: one tab, in
// the focused session, whose command is the argv.
func TestTabRun(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", onDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := New(t)
			f.Edit(func(s *State) {
				s.Workspace("w1", "web")
				s.Workspace("w2", "api")
				s.Pane(rex.Pane{ID: "w2/p1", Workspace: "w2", Tab: "w2/t1"})
				s.Focused = "w2/p1"
			})
			pane, err := c.client(f).TabRun(t.Context(), "/home/me", "ritual gcloud", []string{"gcloud", "auth", "login"})
			if err != nil || pane != "w2/p9" {
				t.Errorf("TabRun = %q, %v", pane, err)
			}
			if want := "window run w2 ritual gcloud /home/me gcloud auth login\n"; f.Writes() != want {
				t.Errorf("writes:\n%s\nwant:\n%s", f.Writes(), want)
			}
			if _, err := c.client(f).TabRun(t.Context(), "", "x", nil); err == nil {
				t.Error("TabRun of no command succeeded")
			}
		})
	}
}

// TestSupervised checks an agent running under a sandbox supervisor (playpen) through the fake,
// in process and through its executable: a supervised agent is seen with its kind and status, a
// supervisor with no agent is not an agent, an unsupervised agent is unchanged, and AgentStart
// recognises a supervised agent started through the shell.
func TestSupervised(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", onDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := New(t)
			f.Edit(func(s *State) {
				s.Workspace("w1", "web")
				s.Agent(rex.Agent{Kind: "playpen", Name: "web-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/web", Status: rex.Working})
				s.Block("w1/p1").App = "claude-code"
				s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2", Cwd: "/src/web", Kind: "playpen"})
				s.Pane(rex.Pane{ID: "w1/p3", Workspace: "w1", Tab: "w1/t3", Cwd: "/src/web", Kind: "playpen", Status: rex.Idle})
				s.Agent(rex.Agent{Kind: "claude", Name: "web-claude", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: "/src/web", Status: rex.Idle})
				s.Agent(rex.Agent{Kind: "omp", Name: "web-omp", Workspace: "w1", Tab: "w1/t5", Pane: "w1/p5", Cwd: "/src/web"})
				s.Apps = map[string]string{"playpen": "claude-code"}
			})
			r := c.client(f)

			wantAgents := []rex.Agent{
				{Kind: "claude", Name: "web-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/web", Status: rex.Working},
				{Kind: "claude", Name: "web-claude", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: "/src/web", Status: rex.Idle},
				{Kind: "omp", Name: "web-omp", Workspace: "w1", Tab: "w1/t5", Pane: "w1/p5", Cwd: "/src/web"},
			}
			if got, err := r.AgentList(ctx); err != nil || !slices.Equal(got, wantAgents) {
				t.Errorf("AgentList = %+v, %v; want %+v", got, err, wantAgents)
			}
			for _, tc := range []struct {
				pane, kind, status string
			}{
				{"w1/p1", "claude", rex.Working},
				{"w1/p2", "", ""},
				{"w1/p3", "", ""},
				{"w1/p4", "claude", rex.Idle},
				{"w1/p5", "omp", ""},
			} {
				if got, err := r.PaneGet(ctx, tc.pane); err != nil || got.Kind != tc.kind || got.Status != tc.status {
					t.Errorf("PaneGet(%s) = %+v, %v; want kind %q status %q", tc.pane, got, err, tc.kind, tc.status)
				}
			}

			pane, err := r.TabCreate(ctx, "w1", "/src/web", "web-2")
			if err != nil {
				t.Fatal(err)
			}
			if err := r.AgentStart(ctx, "web-2", "playpen", pane, []string{"run", "--policy", "p"}); err != nil {
				t.Fatalf("AgentStart supervised: %v", err)
			}
			if got, err := r.PaneGet(ctx, pane); err != nil || got.Kind != "claude" || got.Status != rex.Idle {
				t.Errorf("PaneGet of started supervised agent = %+v, %v", got, err)
			}
			if err := r.AgentPrompt(ctx, pane, "implement it"); err != nil {
				t.Errorf("AgentPrompt supervised: %v", err)
			}
		})
	}
}

// TestTabRename checks TabRename and TabOf against the fake, in process and through its
// executable: renaming a tab updates its label, a gone tab or session is TabNotFound, and
// TabOf lists every pane in the same tab.
func TestTabRename(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", onDisk},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := New(t)
			f.Edit(func(s *State) {
				s.Workspace("w1", "web")
				s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"})
				s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2"})
				s.Pane(rex.Pane{ID: "w1/p3", Workspace: "w1", Tab: "w1/t2"})
			})
			r := c.client(f)

			if tab, panes, err := r.TabOf(ctx, "w1/p1"); err != nil || tab != "w1/t1" || !slices.Equal(panes, []string{"w1/p1"}) {
				t.Errorf("TabOf(w1/p1) = %q, %q, %v", tab, panes, err)
			}
			if tab, panes, err := r.TabOf(ctx, "w1/p2"); err != nil || tab != "w1/t2" || !slices.Equal(panes, []string{"w1/p2", "w1/p3"}) {
				t.Errorf("TabOf(w1/p2) = %q, %q, %v", tab, panes, err)
			}
			if _, _, err := r.TabOf(ctx, "w1/p9"); rex.Code(err) != rex.PaneNotFound {
				t.Errorf("TabOf(w1/p9) = %v, want PaneNotFound", err)
			}

			if err := r.TabRename(ctx, "w1/t1", "web-42 fix bug"); err != nil {
				t.Fatal(err)
			}
			var gotLabel string
			f.Edit(func(s *State) { gotLabel = s.TabLabel("w1/t1") })
			if gotLabel != "web-42 fix bug" {
				t.Errorf("TabLabel(w1/t1) = %q, want %q", gotLabel, "web-42 fix bug")
			}
			if err := r.TabRename(ctx, "w1/t9", "x"); rex.Code(err) != rex.TabNotFound {
				t.Errorf("TabRename(w1/t9) = %v, want TabNotFound", err)
			}
			if err := r.TabRename(ctx, "w9/t1", "x"); rex.Code(err) != rex.TabNotFound {
				t.Errorf("TabRename(w9/t1) = %v, want TabNotFound", err)
			}
			if want := "tab-label w1/t1 web-42 fix bug\ntab-label w1/t9 x\ntab-label w9/t1 x\n"; f.Writes() != want {
				t.Errorf("writes:\n%s\nwant:\n%s", f.Writes(), want)
			}
		})
	}
}

// TestStartOver checks AgentStart's checks: with none the pane is never read, and with one a
// program that exited ends the wait with the check's error at the first look.
func TestStartOver(t *testing.T) {
	t.Parallel()
	over := errors.New("over")
	start := func(checks ...func([]byte) error) (int, error) {
		f := New(t)
		f.Edit(func(s *State) {
			s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Cwd: "/src/web"})
			s.Exits = map[string]string{"playpen": "gone\n"}
		})
		c := f.Client()
		c.Patience = 20 * time.Millisecond
		err := c.AgentStart(t.Context(), "web-1", "playpen", "w1/p1", nil, checks...)
		reads := 0
		for _, call := range f.Calls() {
			if call == "capture w1/p1" {
				reads++
			}
		}
		return reads, err
	}

	if reads, err := start(); err == nil || !strings.Contains(err.Error(), "did not start") || reads != 0 {
		t.Errorf("with no check: %v, %d reads", err, reads)
	}
	reads, err := start(func(screen []byte) error {
		if string(screen) != "gone\n" {
			return nil
		}
		return over
	})
	if !errors.Is(err, over) || reads != 1 {
		t.Errorf("with a check: %v, %d reads", err, reads)
	}
}

// TestWorkspaceCreateEmpty checks WorkspaceCreateEmpty against the fake, in process and through
// its executable: a session created with session.create holds no window until one is added, and
// closing that last window leaves the session empty with no bare shell.
func TestWorkspaceCreateEmpty(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		client func(*Fake) rex.Client
	}{
		{"in process", (*Fake).Client},
		{"on disk", func(f *Fake) rex.Client { return rex.New(f.Bin, nil) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := New(t)
			r := c.client(f)

			ws, err := r.WorkspaceCreateEmpty(ctx, "quartermaster")
			if err != nil || ws != (rex.Workspace{ID: "w9", Label: "quartermaster"}) {
				t.Fatalf("WorkspaceCreateEmpty = %+v, %v", ws, err)
			}
			if spaces, err := r.WorkspaceList(ctx); err != nil || !slices.Equal(spaces, []rex.Workspace{ws}) {
				t.Errorf("WorkspaceList = %+v, %v", spaces, err)
			}
			if panes, err := r.PaneList(ctx); err != nil || len(panes) != 0 {
				t.Errorf("PaneList after empty create = %+v, %v; want none", panes, err)
			}

			pane, err := r.TabCreate(ctx, ws.ID, "/work/issue-1", "🤖 quartermaster-1")
			if err != nil || pane != "w9/p10" {
				t.Fatalf("TabCreate = %q, %v", pane, err)
			}
			if panes, err := r.PaneList(ctx); err != nil || len(panes) != 1 || panes[0].ID != pane {
				t.Errorf("PaneList after TabCreate = %+v, %v", panes, err)
			}
			if err := r.TabClose(ctx, "w9/t10"); err != nil {
				t.Fatalf("TabClose: %v", err)
			}
			if panes, err := r.PaneList(ctx); err != nil || len(panes) != 0 {
				t.Errorf("PaneList after closing last tab = %+v, %v; want none", panes, err)
			}
			if spaces, err := r.WorkspaceList(ctx); err != nil || !slices.Equal(spaces, []rex.Workspace{ws}) {
				t.Errorf("WorkspaceList after closing last tab = %+v, %v; want empty session kept", spaces, err)
			}

			f.Edit(func(s *State) { s.Fail = map[string]string{"session.create": "limit reached"} })
			if _, err := r.WorkspaceCreateEmpty(ctx, "other"); err == nil || !strings.Contains(err.Error(), "limit reached") {
				t.Errorf("failed WorkspaceCreateEmpty = %v", err)
			}
			want := "session.create quartermaster\n" +
				"window new w9 🤖 quartermaster-1 /work/issue-1\n" +
				"close w9/t10\n" +
				"session.create other\n"
			if got := f.Writes(); got != want {
				t.Errorf("writes:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestStartAndPromptReports checks scripted startup and post-prompt status sequences through the
// fake: working then idle settles before AgentStart returns, a new idle report after a paste is
// not taken, and a newer done report counts as taken.
func TestStartAndPromptReports(t *testing.T) {
	t.Parallel()
	t.Run("startup working then idle settles", func(t *testing.T) {
		t.Parallel()
		const settle = 25 * time.Millisecond
		f := New(t)
		f.Edit(func(s *State) {
			s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Cwd: "/src/web"})
			s.StartReports = map[string][]string{"agy": {rex.Working, rex.Idle}}
		})
		c := f.Client()
		c.Settle = settle
		c.Patience = time.Second
		var idleAt time.Time
		run := c.Run
		c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
			out, err := run(ctx, args...)
			if err == nil && idleAt.IsZero() && strings.Contains(string(out), `"state":"idle"`) {
				idleAt = time.Now()
			}
			return out, err
		}
		if err := c.AgentStart(t.Context(), "web-agy", "agy", "w1/p1", nil); err != nil {
			t.Fatal(err)
		}
		if idleAt.IsZero() {
			t.Fatal("AgentStart returned before idle was reported")
		}
		if held := time.Since(idleAt); held < settle {
			t.Fatalf("idle held %s, want at least %s", held, settle)
		}
		var reports int
		var status string
		f.Edit(func(s *State) {
			b := s.Block("w1/p1")
			reports, status = b.Reports, b.Status
		})
		if reports != 2 || status != rex.Idle {
			t.Fatalf("after start: reports=%d status=%q, want 2 and %q", reports, status, rex.Idle)
		}
	})
	t.Run("new idle report after paste is not taken", func(t *testing.T) {
		t.Parallel()
		f := New(t)
		f.Edit(func(s *State) {
			s.Agent(rex.Agent{Kind: "agy", Name: "web-agy", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/web", Status: rex.Idle})
			s.Block("w1/p1").Screen = "banner\ninput>\n"
			s.PromptReports = map[string][]string{"agy": {rex.Idle}}
		})
		c := f.Client()
		c.PromptPatience = 20 * time.Millisecond
		err := c.AgentPrompt(t.Context(), "w1/p1", "do work")
		if err == nil || !strings.Contains(err.Error(), "prompt not taken") {
			t.Fatalf("got %v, want prompt not taken", err)
		}
		var reports int
		f.Edit(func(s *State) { reports = s.Block("w1/p1").Reports })
		if reports != 2 {
			t.Fatalf("reports=%d, want 2 (a new idle report was emitted and rejected)", reports)
		}
	})
	t.Run("done newer than paste counts as taken", func(t *testing.T) {
		t.Parallel()
		f := New(t)
		f.Edit(func(s *State) {
			s.Agent(rex.Agent{Kind: "agy", Name: "web-agy", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/web", Status: rex.Idle})
			s.PromptReports = map[string][]string{"agy": {rex.Done}}
		})
		c := f.Client()
		c.PromptPatience = time.Second
		if err := c.AgentPrompt(t.Context(), "w1/p1", "do work"); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})
}
