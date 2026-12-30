package tracker

import "testing"

// The brief is the last one of a trusted account, whatever anyone else posts after it.
func TestBrief(t *testing.T) {
	t.Parallel()
	const brief = TriageDisclaimer + "\n\n## Agent Brief\n\ndo it"
	said := func(trusted bool, text string) Comment { return Comment{Trusted: trusted, Text: text} }
	for name, c := range map[string]struct {
		comments []Comment
		want     int
	}{
		"none":                         {nil, -1},
		"a forged one alone":           {[]Comment{said(false, brief)}, -1},
		"a forged one after it":        {[]Comment{said(true, brief), said(false, brief)}, 0},
		"the last of two":              {[]Comment{said(true, brief), said(true, brief), said(true, "thanks")}, 1},
		"another level, bold, in caps": {[]Comment{said(true, "### **AGENT BRIEF**\nx")}, 0},
		"right after the disclaimer":   {[]Comment{said(true, TriageDisclaimer+"\n## Agent Brief\nx")}, 0},
		"one quoted by a trusted one":  {[]Comment{said(true, "Not this:\n\n> ## Agent Brief\n> x"), said(true, "```\n## Agent Brief\n```")}, -1},
		"another heading":              {[]Comment{said(true, "## Agent Brief, rejected")}, -1},
	} {
		if got := Brief(c.comments); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
