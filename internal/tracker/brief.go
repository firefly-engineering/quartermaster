package tracker

import (
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// BriefHeading is the heading an agent brief is written under: the triage skill's. A Jira ticket's brief
// is a comment, which is told from the others by it.
const BriefHeading = "Agent Brief"

// Brief is the index in comments, oldest first, of the agent brief: the last Trusted one that has a
// BriefHeading. -1 is none. A comment that is not Trusted is never one, whatever it says (ADR 0034).
func Brief(comments []Comment) int {
	for i := len(comments) - 1; i >= 0; i-- {
		if comments[i].Trusted && hasBrief(comments[i].Text) {
			return i
		}
	}
	return -1
}

// hasBrief reports whether md has a BriefHeading of its own: one that it quotes, or shows as code, is not.
func hasBrief(md string) bool {
	src := []byte(md)
	doc := goldmark.DefaultParser().Parse(text.NewReader(src))
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		if n.Kind() != ast.KindHeading {
			continue
		}
		var title strings.Builder
		_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
			if t, ok := c.(*ast.Text); ok && entering {
				title.Write(t.Segment.Value(src))
			}
			return ast.WalkContinue, nil
		})
		if strings.EqualFold(strings.TrimSpace(title.String()), BriefHeading) {
			return true
		}
	}
	return false
}
