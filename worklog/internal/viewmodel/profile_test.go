package viewmodel

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

func TestProfileOf(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Profile: map[string]config.Profile{"work": {}, "home": {}}}
	for _, tt := range []struct {
		cfg                      config.Config
		chosen, inForce, unknown string
		choices                  []string
	}{
		{cfg, "work", "work", "", []string{"home", "work", "none", "off"}},
		{cfg, "", "none", "", []string{"home", "work", "none", "off"}},
		{cfg, "old", "none", "old", []string{"home", "work", "none", "off"}},
		{config.Config{}, "off", "off", "", []string{"none", "off"}},
	} {
		m := Of(In{Config: tt.cfg, Profile: tt.chosen})
		p := m.Profile
		if p.InForce != tt.inForce || p.Unknown != tt.unknown || !slices.Equal(p.Choices, tt.choices) || m.Pulse.Off != (tt.chosen == "off") {
			t.Errorf("%q: %+v, off %v", tt.chosen, p, m.Pulse.Off)
		}
		var offered []string
		for _, a := range p.Row().Actions {
			args, err := a.Command("/vault", config.Flags{Vault: "/repo"}, "2026-12-20", "")
			if err != nil || !slices.Equal(args, []string{"note", "--vault", "/repo", "profile", `{"set":"` + a.Label + `"}`}) {
				t.Errorf("%s runs %q, %v", a.Label, args, err)
			}
			offered = append(offered, a.Label)
		}
		if !slices.Equal(offered, tt.choices) {
			t.Errorf("%q offers %q", tt.chosen, offered)
		}
	}
}

// A choice that cannot be read is told as such, and every choice is offered in its place.
func TestProfileUnread(t *testing.T) {
	t.Parallel()
	m := Of(In{ProfileUnread: true})
	if p := m.Profile; !p.Unread || p.InForce != "" || m.Pulse.Off || !slices.Equal(p.Choices, []string{"none", "off"}) || !strings.Contains(p.String(), "not readable") {
		t.Errorf("%+v: %s", p, p)
	}
}

// A queue that nothing works asks for the developer, unless they switched bosun off.
func TestVerdictWhenOff(t *testing.T) {
	t.Parallel()
	for off, want := range map[bool]string{false: VerdictQuick, true: VerdictAFK} {
		if got := (Pulse{Counts: Counts{Queue: 2}, Off: off}).Verdict(); got != want {
			t.Errorf("off %v: %s, want %s", off, got, want)
		}
	}
	if got := (Pulse{Counts: Counts{Queue: 2, Deep: 1}, Off: true}).Verdict(); got != VerdictDesign {
		t.Errorf("off hides what waits: %s", got)
	}
}
