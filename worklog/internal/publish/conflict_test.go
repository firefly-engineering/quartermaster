package publish

import (
	"fmt"
	"strings"
	"testing"
)

func TestConflictText(t *testing.T) {
	t.Parallel()
	got := ConflictText("main", "abc", []Conflict{{"c1", []string{"a.go", "b\nc"}}, {"c2", []string{"d.go"}}})
	want := "These commits conflict with main of origin, whose head is abc. The files that conflict, by the lowest commit they do in:\n" +
		"\nc1\n- \"a.go\"\n- \"b\\nc\"\n\nc2\n- \"d.go\"\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	many := make([]string, maxConflictFiles+2)
	for i := range many {
		many[i] = fmt.Sprint("f", i)
	}
	got = ConflictText("main", "abc", []Conflict{{"c1", many}, {"c2", []string{"d.go"}}})
	if n := strings.Count(got, "\n- "); n != maxConflictFiles || !strings.HasSuffix(got, "\n3 more files conflict, not named here.\n") {
		t.Errorf("%d files:\n%s", n, got)
	}
}
