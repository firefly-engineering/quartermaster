package readystate

import (
	"path/filepath"
	"testing"
	"time"
)

// The turn moves on from the last pass's, across passes, and wraps, whether or not that project
// is still among them, and each group has its own.
func TestTurnMovesOn(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	for _, c := range []struct {
		group string
		repos []string
		want  string
	}{
		{"", []string{"a", "b", "c"}, "a"},
		{"", []string{"a", "b", "c"}, "b"},
		{"profile", []string{"d", "e"}, "d"},
		{"", []string{"a", "c"}, "c"},
		{"profile", []string{"d", "e"}, "e"},
		{"", []string{"a", "c"}, "a"},
	} {
		s := Open(path, time.Now())
		if got := s.Turn(c.group, c.repos); got != c.want {
			t.Errorf("Turn(%q, %q) = %q, want %q", c.group, c.repos, got, c.want)
		}
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
	}
}
