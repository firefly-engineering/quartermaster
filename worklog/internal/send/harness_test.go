package send

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// twoClaudes is a Sender whose models run on claude, at two models, and on antigravity: haiku and
// opus-high on the claude harness, gem on agy, and opus-high again on agy as its second channel.
// The default tier needs haiku, design opus-high and research gem.
func twoClaudes(t *testing.T, agents ...rex.Agent) (vault string, s Sender, f *rextest.Fake) {
	t.Helper()
	vault, s, f = setup(t, "idle")
	f.Edit(func(st *rextest.State) {
		st.Sessions = nil
		st.Workspace("wZ", "trunk")
		for _, a := range agents {
			st.Agent(a)
		}
		st.Execs = map[string]string{"agy": "antigravity"}
	})
	s.Config.Harness = map[string]config.Harness{
		"claude": {Kind: "claude", Args: []string{"--verbose"}},
		"agy":    {Kind: "antigravity", Command: "agy", Args: []string{"--yolo"}},
	}
	s.Config.Models = []config.Model{
		{Name: "gem", Channels: []config.Channel{{Harness: "agy", Args: []string{"--model", "m", "--effort", "low"}, Pool: "Gemini Models"}}},
		{Name: "haiku", Channels: []config.Channel{{Harness: "claude", Args: []string{"--model", "haiku"}}}},
		{Name: "opus-high", Channels: []config.Channel{
			{Harness: "claude", Args: []string{"--model", "opus", "--effort", "high"}},
			{Harness: "agy", Args: []string{"--model", "opus-high"}, Pool: "Claude and GPT models"},
		}},
	}
	s.Config.TierMinimum = map[string]string{config.DefaultTier: "haiku", "design": "opus-high", "research": "gem"}
	return vault, s, f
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

// An idle agent of haiku is never reused for opus-high, whose harness is the same: its model was
// set when it started. A prompt for haiku reuses it, and the spawn starts with the harness's
// arguments followed by the channel's.
func TestSendMatchesAgentsByModel(t *testing.T) {
	t.Parallel()
	idle := rex.Agent{Kind: "claude", Name: "trunk-claude-haiku", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle}
	_, s, f := twoClaudes(t, idle)
	if got := deliver(t, s, "design"); got.Pane == "wZ/p6" {
		t.Fatalf("an opus-high prompt went to the haiku agent, pane %s", got.Pane)
	}
	calls := strings.Join(f.Calls(), "\n")
	if !strings.Contains(calls, "label wZ/p9 trunk-claude-opus-high") {
		t.Errorf("the spawned agent is not named for its harness and model:\n%s", calls)
	}
	if !strings.Contains(calls, "paste wZ/p9 claude --verbose --model opus --effort high") {
		t.Errorf("the agent did not start with the harness's arguments, then the channel's:\n%s", calls)
	}
	if got := deliver(t, s, ""); got.Pane != "wZ/p6" {
		t.Fatalf("a haiku prompt went to pane %s, want the haiku agent's wZ/p6", got.Pane)
	}
}

// A session send never passes a harness's sandbox_args, even when that harness opts into playpen.
func TestSendOmitsSandboxArgs(t *testing.T) {
	t.Parallel()
	_, s, f := twoClaudes(t)
	h := s.Config.Harness["claude"]
	h.Sandbox = config.SandboxPlaypen
	h.SandboxArgs = []string{"--dangerously-skip-permissions"}
	s.Config.Harness["claude"] = h
	deliver(t, s, "design")
	calls := strings.Join(f.Calls(), "\n")
	if !strings.Contains(calls, "paste wZ/p9 claude --verbose --model opus --effort high\n") {
		t.Errorf("session spawn did not use harness args then channel args:\n%s", calls)
	}
	if strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Errorf("session send carried sandbox_args:\n%s", calls)
	}
}

// A sandboxed claude running under playpen matches a claude channel; a bare playpen with no
// status record is not an agent and is never matched.
func TestSendMatchesSupervisedClaude(t *testing.T) {
	t.Parallel()
	_, s, f := twoClaudes(t)
	f.Edit(func(st *rextest.State) {
		st.Agent(rex.Agent{Kind: "playpen", Name: "trunk-claude-haiku", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle})
		st.Block("wZ/p6").App = "claude-code"
		st.Agent(rex.Agent{Kind: "playpen", Name: "trunk-claude-opus-high", Workspace: "wZ", Tab: "wZ/t7", Pane: "wZ/p7", Cwd: "/src/trunk"})
	})
	if got := deliver(t, s, ""); got.Pane != "wZ/p6" {
		t.Fatalf("a haiku prompt went to pane %s, want the supervised claude in wZ/p6", got.Pane)
	}
	if got := deliver(t, s, "design"); got.Pane == "wZ/p7" {
		t.Fatalf("an opus-high prompt went to bare playpen pane %s", got.Pane)
	}
}

// An agent started by hand is not named for a model: only a channel that selects none may use it.
func TestSendUnnamedAgentNeedsAChannelWithNoArgs(t *testing.T) {
	t.Parallel()
	byHand := rex.Agent{Kind: "claude", Name: "mine", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle}
	_, s, _ := twoClaudes(t, byHand)
	if got := deliver(t, s, ""); got.Pane == "wZ/p6" {
		t.Fatalf("a haiku prompt, whose channel selects a model, went to an agent of unknown model, pane %s", got.Pane)
	}
	s.Config.Models[1].Channels[0].Args = nil
	if got := deliver(t, s, ""); got.Pane != "wZ/p6" {
		t.Fatalf("a channel with no arguments did not reuse the agent by hand: pane %s", got.Pane)
	}
}

// An unattended send never types into an agent started or renamed by hand, even on a channel any
// agent of the kind may serve: it reuses one a send named, else starts one.
func TestSendUnattendedSkipsAgentsStartedByHand(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		agent  string
		reused bool
	}{
		{"", false},
		{"mine", false},
		{"trunk-claude-haiku", true},
		{"trunk-claude-haiku-2", true},
	} {
		idle := rex.Agent{Kind: "claude", Name: c.agent, Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle}
		_, s, f := twoClaudes(t, idle)
		s.Config.Models[1].Channels[0].Args = nil
		s.Unattended = true
		if got := deliver(t, s, ""); (got.Pane == "wZ/p6") != c.reused {
			t.Errorf("agent %q: sent to pane %s, reused want %t", c.agent, got.Pane, c.reused)
		}
		if !c.reused && strings.Contains(strings.Join(f.Calls(), "\n"), "paste wZ/p6 ") {
			t.Errorf("agent %q: its pane was typed into", c.agent)
		}
		// The developer's own send still takes it.
		s.Unattended = false
		if got := deliver(t, s, ""); got.Pane != "wZ/p6" {
			t.Errorf("agent %q: an attended send went to pane %s", c.agent, got.Pane)
		}
	}
}

// In a project tracked in Jira even the developer's own send skips an agent started by hand: nothing tells
// which account it is logged in to (ADR 0034).
func TestSendInAJiraProjectSkipsAgentsStartedByHand(t *testing.T) {
	t.Parallel()
	for name, reused := range map[string]bool{"": false, "mine": false, "trunk-claude-haiku": true} {
		_, s, _ := twoClaudes(t, rex.Agent{Kind: "claude", Name: name, Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle})
		s.Config.Models[1].Channels[0].Args = nil
		s.Config.Projects.Repos = map[string]config.Project{"o/trunk": {Path: "/src/trunk", Jira: &config.JiraProject{Project: "acme/ENG"}}}
		if got := deliver(t, s, ""); (got.Pane == "wZ/p6") != reused {
			t.Errorf("agent %q: sent to pane %s, reused want %t", name, got.Pane, reused)
		}
	}
}

// The harness and model are read from the agent's name, so a later send, in a new process, finds
// the agent it spawned for them and no other's.
func TestSendFindsItsSpawnedAgentAgain(t *testing.T) {
	t.Parallel()
	_, s, _ := twoClaudes(t)
	first := deliver(t, s, "design")
	if second := deliver(t, s, "design"); second.Pane != first.Pane {
		t.Fatalf("second opus-high send went to %s, first to %s", second.Pane, first.Pane)
	}
	if other := deliver(t, s, ""); other.Pane == first.Pane {
		t.Fatalf("a haiku send reused the opus-high agent in %s", other.Pane)
	}
}

// An antigravity harness starts `agy <args>`, whose foreground process is antigravity.
func TestSendAntigravity(t *testing.T) {
	t.Parallel()
	_, s, f := twoClaudes(t)
	first := deliver(t, s, "research")
	calls := strings.Join(f.Calls(), "\n")
	if !strings.Contains(calls, "label "+first.Pane+" trunk-agy-gem") || !strings.Contains(calls, "paste "+first.Pane+" agy --yolo --model m --effort low") {
		t.Fatalf("antigravity not started as agy with its args:\n%s", calls)
	}
	agents, err := s.Host.Rex.AgentList(context.Background())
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

func TestChannelOf(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		Harness: map[string]config.Harness{"claude": {Kind: "claude"}, "agy": {Kind: "antigravity"}, "glm": {Kind: "omp"}, "other": {Kind: "claude"}},
		Models: []config.Model{
			{Name: "haiku", Channels: []config.Channel{{Harness: "claude"}}},
			{Name: "opus", Channels: []config.Channel{{Harness: "claude"}, {Harness: "agy"}}},
			{Name: "glm-5", Channels: []config.Channel{{Harness: "glm"}}},
		},
	}
	tests := []struct {
		name         string
		agent        rex.Agent
		harness, mod string
		named        bool
	}{
		{"named for a harness and model", rex.Agent{Kind: "claude", Name: "trunk-claude-opus"}, "claude", "opus", true},
		{"its second agent", rex.Agent{Kind: "claude", Name: "trunk-claude-opus-2"}, "claude", "opus", true},
		{"a model the harness does not serve", rex.Agent{Kind: "claude", Name: "trunk-claude-glm-5"}, "", "", false},
		{"a harness of another kind", rex.Agent{Kind: "claude", Name: "trunk-glm-glm-5"}, "", "", false},
		{"by hand, its kind has several harnesses", rex.Agent{Kind: "claude", Name: "mine"}, "", "", false},
		{"by hand, its kind has one", rex.Agent{Kind: "omp", Name: "mine"}, "glm", "", false},
		{"unnamed antigravity", rex.Agent{Kind: "antigravity"}, "agy", "", false},
		{"a kind with no harness", rex.Agent{Kind: "vim", Name: "trunk-claude-haiku"}, "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, m, named := ChannelOf(cfg, "o/trunk", tt.agent)
			if h != tt.harness || m != tt.mod || named != tt.named {
				t.Errorf("ChannelOf = %q, %q, %v; want %q, %q, %v", h, m, named, tt.harness, tt.mod, tt.named)
			}
		})
	}
}

// tiered writes a TODO record in o/trunk's workspace, with fm after its frontmatter.
func tiered(t *testing.T, vault, id, fm string) {
	t.Helper()
	writeRecord(t, vault, id, "state: TODO\nkind: issue\ntitle: T\nrepo: o/trunk\n"+fm, "trunk", "Do it.")
}

// A send records the model and the harness it ran on with the pane, in one write.
func TestSendRecordsModelAndHarness(t *testing.T) {
	t.Parallel()
	vault, s, _ := twoClaudes(t)
	tiered(t, vault, "t1", "tier: design\n")
	sent, err := s.Send(context.Background(), vault, date, "t1")
	if err != nil {
		t.Fatal(err)
	}
	r := getRecord(t, vault, "t1")
	if r.Model != "opus-high" || r.Harness != "claude" || r.Pane != sent.Pane {
		t.Errorf("record model %q harness %q pane %q, want opus-high, claude, %s", r.Model, r.Harness, r.Pane, sent.Pane)
	}
	if sent.Model != "opus-high" || sent.Harness != "claude" || len(sent.Warnings) != 0 {
		t.Errorf("sent %+v", sent)
	}
}

// A claim records them too, in the claiming write.
func TestClaimRecordsModelAndHarness(t *testing.T) {
	t.Parallel()
	vault, s, _ := twoClaudes(t)
	tiered(t, vault, "t1", "tier: research\n")
	if _, err := s.Claim(context.Background(), vault, date, "t1", "", "dispatched"); err != nil {
		t.Fatal(err)
	}
	if r := getRecord(t, vault, "t1"); r.State != note.InProgress || r.Model != "gem" || r.Harness != "agy" {
		t.Errorf("record %s model %q harness %q", r.State, r.Model, r.Harness)
	}
}

// A record that ran on a channel goes back to it while its quota has headroom (an unblock).
func TestSendReusesTheRecordsChannel(t *testing.T) {
	t.Parallel()
	vault, s, _ := twoClaudes(t)
	tiered(t, vault, "t1", "tier: design\nmodel: opus-high\nharness: agy\n")
	sent, err := s.Send(context.Background(), vault, date, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sent.Model != "opus-high" || sent.Harness != "agy" {
		t.Errorf("went to %s on %s, want opus-high on agy, the record's", sent.Model, sent.Harness)
	}
	if r := getRecord(t, vault, "t1"); r.Harness != "agy" {
		t.Errorf("record harness %q", r.Harness)
	}
}

// With every qualifying channel ahead of pace the send still goes, to the best channel, and says
// which quota is over and why.
func TestSendWithNothingAvailableWarns(t *testing.T) {
	t.Parallel()
	vault, s, f := twoClaudes(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":90,"resets_at":%d}}}`, now.Add(150*time.Minute).Unix())
	if err := quota.Record(dir, "claude", []byte(in), now); err != nil {
		t.Fatal(err)
	}
	s.Meter = quota.Meter{Dir: dir, Now: func() time.Time { return now }, Agy: func(context.Context) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"command":{"data":{"groups":[{"name":"Claude and GPT models","buckets":[{"window":"5h","remaining_fraction":0.2,"reset_time":%q}]}]}}}`,
			now.Add(150*time.Minute).Format(time.RFC3339))), nil
	}}
	tiered(t, vault, "t1", "tier: design\n")
	sent, err := s.Send(context.Background(), vault, date, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// The claude login is 40 points over, the agy pool 30: the larger slack, agy, is the best.
	if sent.Harness != "agy" || len(sent.Warnings) != 1 {
		t.Fatalf("sent %+v, want a send on agy with one warning", sent)
	}
	for _, want := range []string{"antigravity (Claude and GPT models)", "ahead of pace", "80% used", "opus-high"} {
		if !strings.Contains(sent.Warnings[0], want) {
			t.Errorf("warning %q lacks %q", sent.Warnings[0], want)
		}
	}
	if !strings.Contains(strings.Join(f.Calls(), "\n"), "agy --yolo --model opus-high") {
		t.Errorf("agy was not started with the channel's arguments:\n%s", strings.Join(f.Calls(), "\n"))
	}
}
