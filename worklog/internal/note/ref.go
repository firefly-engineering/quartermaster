package note

import (
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// Ref is an issue or PR, `owner/repo#N` on GitHub, `<workspace>/<TEAM>-<N>` on Linear, `jira:<site>/<KEY>-<N>` on Jira, or a
// beadwork task, `beadwork:owner/repo/<task>`, unambiguous across projects (ADR 0007, ADR 0013,
// ADR 0017). It is tracker.Ref, which owns the parsing
// and the URL form. The zero Ref is no ref.
type Ref = tracker.Ref

// ParseRef reads any ref form, or a bare `#N` in project, the `owner/repo` in scope; project
// "" puts none in scope. See tracker.ParseRef.
func ParseRef(s, project string) (Ref, error) { return tracker.ParseRef(s, project) }

// ItemsByRef returns the work items whose title opens with a link to r, an issue or a PR on
// GitHub, Linear or Jira, in note order. The link's label is not read: `[#N]`, `[repo#N]` and any other name
// it.
func (n *Note) ItemsByRef(r Ref) []*Item {
	var out []*Item
	for _, p := range n.Projects {
		for _, pt := range p.Parts {
			out = appendByRef(out, pt.Items, r)
		}
		if p.Remains != nil {
			for _, b := range p.Remains.Buckets {
				out = appendByRef(out, b.Items, r)
			}
		}
	}
	slices.SortFunc(out, func(a, b *Item) int { return a.Start - b.Start })
	return out
}

func appendByRef(out, items []*Item, r Ref) []*Item {
	for _, it := range items {
		if it.Ref == r.String() {
			out = append(out, it)
		}
	}
	return out
}

// titleRef reads the ref of the link opening title, as the renderer writes it (refLink), and
// rest, the title after the link and its `: ` or ` — ` separator; rest is "" when no text
// follows the link, as goldmark gives no other inline's start.
func titleRef(title string) (ref Ref, rest string, ok bool) {
	src := []byte(title)
	doc := md.Parser().Parse(text.NewReader(src))
	para := doc.FirstChild()
	if para == nil {
		return Ref{}, "", false
	}
	l, ok := para.FirstChild().(*ast.Link)
	if !ok {
		return Ref{}, "", false
	}
	f, ok := tracker.RefFromURL(string(l.Destination))
	if !ok {
		return Ref{}, "", false
	}
	if next, ok := l.NextSibling().(*ast.Text); ok {
		s := strings.TrimSpace(title[next.Segment.Start:])
		if after, ok := strings.CutPrefix(s, ":"); ok {
			s = after
		} else if after, ok := strings.CutPrefix(s, "—"); ok {
			s = after
		}
		rest = strings.TrimSpace(s)
	}
	return f, rest, true
}

// TitleRef reads the ref of the link that opens title, a work item's title as the renderer
// writes it, and the title after the link and its `: ` or ` — ` separator, "" when no text
// follows. ok is false for a title that does not open with a link to an issue or a PR.
func TitleRef(title string) (ref Ref, rest string, ok bool) { return titleRef(title) }
