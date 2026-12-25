package vocab

import "testing"

func TestAgentRunning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		state string
		ws    string
		phase Phase
		want  bool
	}{
		{"no phase with checkout", InProgress, "/ws/a", "", true},
		{"working with checkout", InProgress, "/ws/a", PhaseWorking, true},
		{"review with checkout", InProgress, "/ws/a", PhaseReview, true},
		{"awaiting with checkout", InProgress, "/ws/a", PhaseAwaiting, false},
		{"refused with checkout", InProgress, "/ws/a", PhaseRefused, false},
		{"question with checkout", InProgress, "/ws/a", PhaseQuestion, false},
		{"stuck with checkout", InProgress, "/ws/a", PhaseStuck, false},
		{"stalled with checkout", InProgress, "/ws/a", PhaseStalled, false},
		{"exited with checkout", InProgress, "/ws/a", PhaseExited, false},
		{"refused-report with checkout", InProgress, "/ws/a", PhaseRefusedReport, false},
		{"published with checkout", InProgress, "/ws/a", PhasePublished, false},
		{"unknown phase with checkout", InProgress, "/ws/a", Phase("bogus"), false},
		{"no checkout, no phase", InProgress, "", "", false},
		{"no checkout, working", InProgress, "", PhaseWorking, false},
		{"no checkout, review", InProgress, "", PhaseReview, false},
		{"todo with checkout", Todo, "/ws/a", PhaseWorking, false},
		{"in review with checkout", InReview, "/ws/a", PhaseWorking, false},
		{"waiting with checkout", Waiting, "/ws/a", PhaseWorking, false},
		{"done with checkout", Done, "/ws/a", "", false},
		{"dropped with checkout", Dropped, "/ws/a", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := AgentRunning(tt.state, tt.ws, tt.phase); got != tt.want {
				t.Errorf("AgentRunning(%q, %q, %q) = %v, want %v", tt.state, tt.ws, tt.phase, got, tt.want)
			}
		})
	}
}
