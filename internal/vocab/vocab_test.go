package vocab

import "testing"

// What a refusal asks to have prepared is told again from its text, whatever stands before the command.
func TestUnpreparedIn(t *testing.T) {
	t.Parallel()
	for _, u := range []Unprepared{{Environment: "box", Repo: "o/r"}, {Machine: "shirka", Repo: "o/r"}} {
		text := "r-1: " + EnvironmentNotReady + ": " + u.Run("add `claude` to it") + ", which takes minutes"
		if got, ok := UnpreparedIn(text); !ok || got != u {
			t.Errorf("%s: %+v, %v", text, got, ok)
		}
		if !AsksFirst(text) || AsksFirst(EnvironmentNotReady+": "+u.Run("")) {
			t.Errorf("%s: AsksFirst does not tell it from one that asks nothing first", text)
		}
	}
	for _, text := range []string{"", "x", "run `worklog environment prepare", "run `worklog environment prepare box`", "`worklog environment prepare --all o r`", "`worklog environment prepare --machine o/r`"} {
		if got, ok := UnpreparedIn(text); ok {
			t.Errorf("%q: %+v", text, got)
		}
	}
}

// Which environment is full is told again from the refusal's text, and none is made up from another.
func TestFullEnvironmentIn(t *testing.T) {
	t.Parallel()
	if got, ok := FullEnvironmentIn("exit 1: r-1: not dispatched: " + EnvironmentAtCap("box") + " (2/2): ^a, ^b"); !ok || got != "box" {
		t.Errorf("%q, %v", got, ok)
	}
	for _, text := range []string{"", "x", EnvironmentFull, EnvironmentFull + ": environment box"} {
		if got, ok := FullEnvironmentIn(text); ok {
			t.Errorf("%q: %q", text, got)
		}
	}
}
