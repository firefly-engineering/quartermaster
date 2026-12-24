package record

import (
	"net/url"
	"slices"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// linkMD reads a summary's links: Markdown links, autolinks and bare URLs.
var linkMD = goldmark.New(goldmark.WithExtensions(extension.Linkify))

// PRIn is the first GitHub pull request a summary links, as its URL, or "" when it links none.
// A worker writes its PR into the summary (`[repo#N](https://github.com/o/r/pull/N): CI green`);
// this is where a record's `pr` comes from when nothing set it.
func PRIn(summary string) string {
	src := []byte(summary)
	found := ""
	_ = ast.Walk(linkMD.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var dest string
		switch v := n.(type) {
		case *ast.Link:
			dest = string(v.Destination)
		case *ast.AutoLink:
			dest = string(v.URL(src))
		default:
			return ast.WalkContinue, nil
		}
		if pullURL(dest) {
			found = dest
			return ast.WalkStop, nil
		}
		return ast.WalkSkipChildren, nil
	})
	return found
}

// SummaryPR is the first pull request r's summary links: in its links, or, written before the
// summary was prose, in the summary itself. "" when it links none.
func (r *Record) SummaryPR() string {
	if i := slices.IndexFunc(r.Links, pullURL); i >= 0 {
		return r.Links[i]
	}
	return PRIn(r.Summary)
}

// pullURL reports whether u is a GitHub pull request's page, not an issue's or a run's.
func pullURL(u string) bool {
	if _, ok := tracker.RefFromURL(u); !ok {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && p.Host == "github.com" && strings.Split(strings.Trim(p.Path, "/"), "/")[2] == "pull"
}
