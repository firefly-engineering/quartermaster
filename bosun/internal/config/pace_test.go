package config

import (
	"strings"
	"testing"
	"time"
)

// The timer's own interval is optional, counts in the gap between two full ticks alone, and is a positive
// duration when stated.
func TestPaceProbe(t *testing.T) {
	t.Parallel()
	for probe, want := range map[string]time.Duration{"": 5 * time.Minute, "30s": 5*time.Minute + 30*time.Second, "0s": 0, "soon": 0} {
		p := Pace{Active: "1m", Idle: "5m", Hold: "15m", Probe: probe}
		err := p.validate()
		if want == 0 {
			if err == nil || !strings.Contains(err.Error(), "probe") {
				t.Errorf("probe %q: %v", probe, err)
			}
			continue
		}
		if err != nil || p.Gap() != want {
			t.Errorf("probe %q: gap %s, %v; want %s", probe, p.Gap(), err, want)
		}
	}
}
