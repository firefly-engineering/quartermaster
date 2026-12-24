package record

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// SetSummary writes s as r's summary, plain prose, keeping what it linked in `links`, but for the
// record's `pr`, which has a key of its own: set PR first. A summary replaces the links of the one
// before it; the prose r has already, with no link, is the same summary and keeps them.
func (r *Record) SetSummary(s string) {
	prose, links := SplitSummary(s)
	if links == nil && prose == r.Summary {
		return
	}
	r.Summary = prose
	r.Links = slices.DeleteFunc(links, func(l string) bool { return l == r.PR })
}

// SplitSummary is s as plain prose, and the URLs it linked, in order, each once. A Markdown link
// leaves its text as prose; a bare URL leaves the short ref of a tracker's issue or PR, else its
// host. Everything else is s as written: a URL in a code span is no link.
func SplitSummary(s string) (prose string, links []string) {
	src := []byte(s)
	var b strings.Builder
	done := 0
	add := func(urls ...string) {
		for _, u := range urls {
			if !slices.Contains(links, u) {
				links = append(links, u)
			}
		}
	}
	replace := func(start, stop int, with string) {
		b.Write(src[done:start])
		b.WriteString(with)
		done = stop
	}
	_ = ast.Walk(linkMD.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var dest []byte
		switch v := n.(type) {
		case *ast.Link:
			dest = v.Destination
		case *ast.Image:
			dest = v.Destination
		case *ast.AutoLink:
			if v.AutoLinkType == ast.AutoLinkEmail {
				return ast.WalkSkipChildren, nil
			}
			label := string(v.Label(src))
			start := v.Pos() + strings.Index(s[v.Pos():], label)
			stop := start + len(label)
			if start > 0 && s[start-1] == '<' && stop < len(s) && s[stop] == '>' {
				start, stop = start-1, stop+1
			}
			u := string(v.URL(src))
			add(u)
			replace(start, stop, short(u))
			return ast.WalkSkipChildren, nil
		default:
			return ast.WalkContinue, nil
		}
		label, stop, ok := linkSpan(s, n.Pos())
		if !ok {
			return ast.WalkContinue, nil
		}
		add(string(dest))
		label, inner := SplitSummary(label)
		add(inner...)
		if label == "" {
			label = short(string(dest))
		}
		replace(n.Pos(), stop, label)
		return ast.WalkSkipChildren, nil
	})
	b.Write(src[done:])
	return b.String(), links
}

// linkSpan is the label and the end of the link or image that opens at s[start:]. goldmark keeps
// where a link starts only, so it is asked which prefix of the text is one whole link: the first
// `]` that closes a label, then the first `)` that closes its destination.
func linkSpan(s string, start int) (label string, stop int, ok bool) {
	open := start + strings.IndexByte(s[start:], '[') + 1
	for i := open; i < len(s); i++ {
		if s[i] != ']' || !isLink(s[start:i+1]+"(x)") {
			continue
		}
		for j := i + 1; j < len(s); j++ {
			if s[j] == ')' && isLink(s[start:j+1]) {
				return s[open:i], j + 1, true
			}
		}
	}
	return "", 0, false
}

// isLink reports whether s is one link or image and nothing else.
func isLink(s string) bool {
	p := linkMD.Parser().Parse(text.NewReader([]byte(s))).FirstChild()
	if p == nil || p.ChildCount() != 1 {
		return false
	}
	switch p.FirstChild().(type) {
	case *ast.Link, *ast.Image:
		return true
	}
	return false
}

// short is what stands in prose for the URL u: `<repo>#<n>` or `<TEAM>-<n>` for a tracker's,
// `<repo>@<sha>` for a GitHub commit, else its host without `www.`, which would read as a link again.
func short(u string) string {
	if ref, ok := tracker.RefFromURL(u); ok && !ref.Beadwork() {
		if ref.Linear() {
			return ref.Team + "-" + strconv.Itoa(ref.N)
		}
		_, repo, _ := strings.Cut(ref.Repo, "/")
		return repo + "#" + strconv.Itoa(ref.N)
	}
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		// /<owner>/<repo>/commit/<sha>
		if s := strings.Split(strings.Trim(p.Path, "/"), "/"); p.Host == "github.com" && len(s) == 4 && s[2] == "commit" {
			return s[1] + "@" + s[3][:min(7, len(s[3]))]
		}
		return strings.TrimPrefix(p.Host, "www.")
	}
	return "link"
}
