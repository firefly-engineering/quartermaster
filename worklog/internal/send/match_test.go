package send

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// An agent behind an ssh is prompted by nobody but its own run: its checkout is not the pane's.
func TestRemoteAgentMatchesNoChannel(t *testing.T) {
	t.Parallel()
	h := config.Harness{Kind: "claude"}
	cfg := config.Config{Harness: map[string]config.Harness{"claude": h}}
	on := channel.Resolved{HarnessName: "claude", Harness: h}
	for remote, want := range map[bool]bool{false: true, true: false} {
		if got := Matches(cfg, "o/r", rex.Agent{Kind: "claude", Remote: remote}, on); got != want {
			t.Errorf("remote %v: matches %v", remote, got)
		}
	}
}
