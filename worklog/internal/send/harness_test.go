package send

import (
	"context"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// twoClaudes is a Sender whose tiers route to two harnesses of one kind, and to antigravity.
func twoClaudes(t *testing.T, agents ...rex.Agent) (Sender, *rextest.Fake) {
	t.Helper()
	vault, s, f := setup(t, "idle")
	_ = vault
	f.Edit(func(st *rextest.State) {
		st.Sessions = nil
		st.Workspace("wZ", "trunk")
		for _, a := range agents {
			st.Agent(a)
		}
		st.Execs = map[string]string{"agy": "antigravity"}
	})
	s.Config.Harness = map[string]config.Harness{
		"fast": {Kind: "claude", Args: []string{"--model", "haiku"}},
		"deep": {Kind: "claude", Args: []string{"--model", "opus", "--effort", "high"}},
		"agy":  {Kind: "antigravity", Command: "agy", Args: []string{"--model", "m", "--effort", "low"}},
	}
	s.Config.Tiers = map[string]string{config.DefaultTier: "fast", "design": "deep", "research": "agy"}
	return s, f
}

func deliver(t *testing.T, s Sender, tier string) Sent {
	t.Helper()
	got, err := s.Deliver(context.Background(), Prompt{
		To: Workspace{ID: "wZ", Label: "trunk"}, Repo: "o/trunk", Checkout: "/src/trunk", Tier: tier,
		Text: "go", Date: "2026-10-16", Ref: "o/trunk#1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// An idle agent of harness fast is never reused for deep, whose kind is the same; fast reuses it.
func TestSendMatchesAgentsByHarness(t *testing.T) {
	t.Parallel()
	idle := rex.Agent{Kind: "claude", Name: "trunk-fast", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle}
	s, f := twoClaudes(t, idle)
	if got := deliver(t, s, "design"); got.Pane == "wZ/p6" {
		t.Fatalf("a deep prompt went to the fast agent, pane %s", got.Pane)
	}
	if !strings.Contains(strings.Join(f.Calls(), "\n"), "label wZ/p9 trunk-deep") {
		t.Errorf("the spawned agent is not named for its harness:\n%s", strings.Join(f.Calls(), "\n"))
	}
	if got := deliver(t, s, ""); got.Pane != "wZ/p6" {
		t.Fatalf("a fast prompt went to pane %s, want the fast agent's wZ/p6", got.Pane)
	}
}

// The harness is read from the agent's name, so a later send, in a new process, finds the agent
// it spawned for the harness and no other's.
func TestSendFindsItsSpawnedAgentAgain(t *testing.T) {
	t.Parallel()
	s, _ := twoClaudes(t)
	first := deliver(t, s, "design")
	if second := deliver(t, s, "design"); second.Pane != first.Pane {
		t.Fatalf("second deep send went to %s, first to %s", second.Pane, first.Pane)
	}
	if other := deliver(t, s, ""); other.Pane == first.Pane {
		t.Fatalf("a fast send reused the deep agent in %s", other.Pane)
	}
}

// An antigravity harness starts `agy <args>`, whose foreground process is antigravity.
func TestSendAntigravity(t *testing.T) {
	t.Parallel()
	s, f := twoClaudes(t)
	first := deliver(t, s, "research")
	calls := strings.Join(f.Calls(), "\n")
	if !strings.Contains(calls, "label "+first.Pane+" trunk-agy") || !strings.Contains(calls, "paste "+first.Pane+" agy --model m --effort low") {
		t.Fatalf("antigravity not started as agy with its args:\n%s", calls)
	}
	agents, err := rex.New(s.Rex, s.Env).AgentList(context.Background())
	if err != nil || len(agents) != 1 || agents[0].Kind != "antigravity" {
		t.Fatalf("agents %+v, %v: want one of kind antigravity", agents, err)
	}
	// Its states drive the send as claude's do: idle is reused, working is not.
	if again := deliver(t, s, "research"); again.Pane != first.Pane {
		t.Fatalf("an idle antigravity agent was not reused: %s, %s", again.Pane, first.Pane)
	}
	f.Edit(func(st *rextest.State) { st.Block(first.Pane).Status = rex.Working })
	if busy := deliver(t, s, "research"); busy.Pane == first.Pane {
		t.Fatal("a working antigravity agent was sent to")
	}
}

func TestHarnessOf(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Harness: map[string]config.Harness{
		"fast": {Kind: "claude"}, "deep": {Kind: "claude"}, "agy": {Kind: "antigravity"}, "glm": {Kind: "omp"},
	}}
	tests := []struct {
		name  string
		agent rex.Agent
		want  string
		named bool
	}{
		{"named for a harness", rex.Agent{Kind: "claude", Name: "trunk-deep"}, "deep", true},
		{"its second agent", rex.Agent{Kind: "claude", Name: "trunk-deep-2"}, "deep", true},
		{"named for a harness of another kind", rex.Agent{Kind: "claude", Name: "trunk-glm"}, "", false},
		{"by hand, its kind has several harnesses", rex.Agent{Kind: "claude", Name: "mine"}, "", false},
		{"by hand, its kind has one", rex.Agent{Kind: "omp", Name: "mine"}, "glm", false},
		{"unnamed antigravity", rex.Agent{Kind: "antigravity"}, "agy", false},
		{"a kind with no harness", rex.Agent{Kind: "vim", Name: "trunk-fast"}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, named := HarnessOf(cfg, "o/trunk", tt.agent)
			if got != tt.want || named != tt.named {
				t.Errorf("HarnessOf = %q, %v; want %q, %v", got, named, tt.want, tt.named)
			}
			if tt.want != "" && !Matches(cfg, "o/trunk", tt.agent, tt.want) {
				t.Errorf("Matches(%q) is false", tt.want)
			}
		})
	}
}
