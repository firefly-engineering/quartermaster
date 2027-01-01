package server_test

import (
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/server"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
)

func connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := t.Context()
	srv, err := server.New("test")
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func texts(t *testing.T, res *mcp.GetPromptResult) []string {
	t.Helper()
	var out []string
	for _, m := range res.Messages {
		tc, ok := m.Content.(*mcp.TextContent)
		if !ok {
			t.Fatalf("content %T, want text", m.Content)
		}
		out = append(out, tc.Text)
	}
	return out
}

func embedded(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(skills.Worklog, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListPrompts(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	res, err := cs.ListPrompts(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range res.Prompts {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"phase", "workflow_rules"}) {
		t.Fatalf("prompts %v", names)
	}
}

// TestServerName: the server reports the tool's name, not the suite's (ADR 0009).
func TestServerName(t *testing.T) {
	t.Parallel()
	if got := connect(t).InitializeResult().ServerInfo.Name; got != "worklog" {
		t.Fatalf("server name %q, want worklog", got)
	}
}

func TestListTools(t *testing.T) {
	t.Parallel()
	srv, err := server.New("test", tools.All(tools.Deps{})...)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	if !slices.Equal(names, []string{"action_upsert", "attention", "batch_upsert", "carryover_verdict", "claim", "dashboard", "day_open", "day_read", "day_sections", "item_transition",
		"item_upsert", "migrate", "next_set", "objective_set", "part_write", "preflight", "private_task", "process_set", "profile", "projects_active", "projects_read", "prompt_send", "pulse", "record_read", "refresh", "rituals",
		"status_set", "task_dispatch", "ticket", "view", "workspace_open"}) {
		t.Fatalf("tools %v", names)
	}
}

func TestWorkflowRules(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	res, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "workflow_rules"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{embedded(t, "worklog/SKILL.md"), embedded(t, "worklog/template.md")}
	if got := texts(t, res); !slices.Equal(got, want) {
		t.Fatalf("got %d messages, want SKILL.md then template.md", len(got))
	}
	if !strings.Contains(want[0], "Its scratch files go under `$TMPDIR` and are left there") {
		t.Error("workflow_rules prompt does not tell sandboxed workers to leave scratch files under $TMPDIR")
	}
}

func TestPhase(t *testing.T) {
	t.Parallel()
	skill := embedded(t, "worklog/SKILL.md")
	titles := map[string]string{
		"open": "Open", "unblock": "Unblock", "afk": "AFK",
		"land": "Land", "capture": "Capture", "close": "Close",
	}
	for name, title := range titles {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cs := connect(t)
			res, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{
				Name: "phase", Arguments: map[string]string{"name": name},
			})
			if err != nil {
				t.Fatal(err)
			}
			got := texts(t, res)
			if len(got) != 1 {
				t.Fatalf("%d messages, want 1", len(got))
			}
			text := got[0]
			if !strings.HasPrefix(text, "### "+title+"\n") || !strings.Contains(skill, text) {
				t.Fatalf("not the %s section: %q", title, text)
			}
			if strings.Contains(text[1:], "\n## ") || strings.Contains(text[1:], "\n### ") {
				t.Fatalf("section runs past its end: %q", text)
			}
		})
	}
}

func TestPhaseUnknown(t *testing.T) {
	t.Parallel()
	cs := connect(t)
	_, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{
		Name: "phase", Arguments: map[string]string{"name": "lunch"},
	})
	if err == nil {
		t.Fatal("want an error for an unknown phase")
	}
}

func TestAddToolHookReloadsBeforeCallAndAppendsWarnings(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	deps := tools.Deps{Config: config.Defaults()}
	var wantNotices []string
	var nextRepo string

	srv, err := server.New("test", tools.AllFrom(func() tools.Deps {
		mu.Lock()
		defer mu.Unlock()
		return deps
	})...)
	if err != nil {
		t.Fatal(err)
	}
	server.AddToolHook(srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		if nextRepo != "" {
			cfg := config.Defaults()
			cfg.Projects.Repos[nextRepo] = config.Project{}
			deps = tools.Deps{Config: cfg}
			nextRepo = ""
		}
		return slices.Clone(wantNotices)
	})

	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// Clean call: single JSON text content, no warnings.
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("projects_read: %v %+v", err, res)
	}
	if len(res.Content) != 1 {
		t.Fatalf("clean call got %d content items, want 1", len(res.Content))
	}

	// Reload adds a project and surfaces warnings on the same call, keeping primary content intact.
	mu.Lock()
	nextRepo = "acme/web"
	wantNotices = []string{"warning: restart to run the new version"}
	mu.Unlock()

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("projects_read after reload: %v %+v", err, res)
	}
	if len(res.Content) != 2 {
		t.Fatalf("warned call got %d content items, want 2: %+v", len(res.Content), res.Content)
	}
	primary := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(primary, `"acme/web"`) {
		t.Errorf("tool did not observe reloaded config before call: %s", primary)
	}
	if got := res.Content[1].(*mcp.TextContent).Text; got != "warning: restart to run the new version" {
		t.Errorf("warning content %q", got)
	}
	if res.StructuredContent == nil {
		t.Error("StructuredContent lost")
	}

	// Clearing notices returns to 1 content item.
	mu.Lock()
	wantNotices = nil
	mu.Unlock()
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "projects_read", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 1 {
		t.Fatalf("cleared notices: err=%v len=%d", err, len(res.Content))
	}
}
