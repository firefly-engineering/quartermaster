package note

import (
	"strings"
	"testing"
)

func TestDaySections(t *testing.T) {
	t.Parallel()
	const head = "# Worklog — 2026-12-26\n\n"
	src := head + "## Landed\n\n![[Work items.base#Landed]]\n\n## Still moving\n\nprose\n\n- a line\n\n## 🔄 o/r\n"
	n, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Day) != 2 || n.DaySection(OpenedSection) != nil {
		t.Fatalf("sections: %+v", n.Day)
	}
	if s := n.DaySection(MovingSection); s == nil || at([]byte(src), s.Span) != "## Still moving\n\nprose\n\n- a line\n" {
		t.Errorf("Still moving: %+v", s)
	}
	_, err = Parse([]byte(head + "## Opened\n\n## Opened\n"))
	if err == nil || !strings.Contains(err.Error(), `line 5: repeated section "Opened"`) {
		t.Errorf("a repeated section: %v", err)
	}
}
