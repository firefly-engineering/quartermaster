package publish

import (
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// The PR text is the worker's, and hostile: it must notify nobody, close no issue but the
// record's own, and hide nothing. Body parses it with goldmark and splices source ranges
// (ADR 0002); no pattern matching on the raw text.

var markdown = goldmark.New()

// closing is GitHub's closing keywords, lowercased.
var closing = []string{"close", "closes", "closed", "fix", "fixes", "fixed", "resolve", "resolves", "resolved"}

// Title is a report's title, one line already, as a PR's: every mention neutralised.
func Title(s string) string {
	src := []byte(s)
	var edits []edit
	for _, w := range words(src, 0, len(src)) {
		edits = append(edits, mentions(src, w)...)
	}
	return string(splice(src, edits))
}

// Body is a report's body, markdown, as a PR's: a first line saying a sandboxed agent wrote the
// change (naming the record id, unless the ref is a private task's); every `@name` put in a code
// span, so nobody is notified; a closing keyword's issue put in one too unless it is ref, the
// record's own; raw HTML escaped, so it shows as text and hides nothing; and, when no closing
// keyword names ref, a last line closing it. A private task's ref gets none: the PR is public.
func Body(body, id string, ref tracker.Ref) string {
	src := []byte(body)
	root := markdown.Parser().Parse(text.NewReader(src))
	var edits []edit
	own := false
	pending := false // the last word was a closing keyword
	var block ast.Node
	scan := func(n ast.Node, start, stop int) {
		if b := blockOf(n); b != block {
			block, pending = b, false
		}
		for _, w := range words(src, start, stop) {
			word := string(src[w.start:w.stop])
			if pending {
				pending = false
				if core := refCore(word); core != "" {
					if names(core, ref) {
						own = true
					} else {
						edits = append(edits, edit{w.start, w.start + len(core), "`" + core + "`"})
					}
					continue
				}
			}
			if slices.Contains(closing, strings.ToLower(strings.TrimSuffix(word, ":"))) {
				pending = true
				continue
			}
			edits = append(edits, mentions(src, w)...)
		}
	}
	escape := func(start, stop int) {
		for i := start; i < stop; i++ {
			if src[i] == '<' {
				edits = append(edits, edit{i, i + 1, "&lt;"})
			}
		}
	}
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan, *ast.FencedCodeBlock, *ast.CodeBlock, *ast.AutoLink:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			scan(n, n.Segment.Start, n.Segment.Stop)
		case *ast.RawHTML:
			for i := 0; i < n.Segments.Len(); i++ {
				s := n.Segments.At(i)
				escape(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
		case *ast.HTMLBlock:
			lines := n.Lines()
			for i := 0; i < lines.Len(); i++ {
				s := lines.At(i)
				escape(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
			if n.HasClosure() {
				s := n.ClosureLine
				escape(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
		}
		return ast.WalkContinue, nil
	})
	var b strings.Builder
	b.WriteString("*A sandboxed agent wrote this change")
	if !ref.Beadwork() && id != "" {
		b.WriteString(" (worklog record " + id + ")")
	}
	b.WriteString("; quartermaster's publisher checked and published it.*\n\n")
	b.WriteString(strings.TrimRight(string(splice(src, edits)), "\n"))
	if line := closingLine(ref); line != "" && !own {
		b.WriteString("\n\n" + line)
	}
	b.WriteString("\n")
	return b.String()
}

// closingLine is the line that closes ref when the PR merges: "" for a private task's.
func closingLine(ref tracker.Ref) string {
	switch {
	case ref.Beadwork(), ref == (tracker.Ref{}):
		return ""
	case ref.Linear():
		return "Fixes " + ref.Team + "-" + strconv.Itoa(ref.N)
	}
	return "Fixes " + ref.Repo + "#" + strconv.Itoa(ref.N)
}

// names reports whether core, a closing keyword's issue, is ref.
func names(core string, ref tracker.Ref) bool {
	if ref.Linear() {
		return core == ref.Team+"-"+strconv.Itoa(ref.N)
	}
	if ref.Beadwork() {
		return false
	}
	r, err := tracker.ParseRef(core, ref.Repo)
	if err != nil {
		var ok bool
		if r, ok = tracker.RefFromURL(core); !ok {
			return false
		}
	}
	return strings.EqualFold(r.Repo, ref.Repo) && r.N == ref.N && !r.Linear() && !r.Beadwork()
}

// refCore is the issue a word after a closing keyword names, the word cut at the first
// character no ref holds and stripped of trailing punctuation: `#N`, `o/r#N`, an issue's URL,
// or a Linear identifier. "" when it names none.
func refCore(w string) string {
	if i := strings.IndexAny(w, "()[]{},;!?\"'`*_"); i >= 0 {
		w = w[:i]
	}
	w = strings.TrimRight(w, ".:")
	switch {
	case strings.Contains(w, "#"):
		_, n, _ := strings.Cut(w, "#")
		if n != "" && strings.Trim(n, "0123456789") == "" {
			return w
		}
	case strings.HasPrefix(strings.ToLower(w), "http"):
		if _, ok := tracker.RefFromURL(w); ok {
			return w
		}
	default:
		// A Linear identifier: a team key, uppercase letters and digits from a letter, `-`, a number.
		team, n, ok := strings.Cut(w, "-")
		if ok && team != "" && unicode.IsUpper(rune(team[0])) && strings.Trim(team, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" &&
			n != "" && strings.Trim(n, "0123456789") == "" {
			return w
		}
	}
	return ""
}

// mentions puts each `@name` of w in a code span: an `@` that does not follow a letter or digit,
// then a GitHub login's characters.
func mentions(src []byte, w span) []edit {
	var out []edit
	for i := w.start; i < w.stop; i++ {
		if src[i] != '@' || i > w.start && login(src[i-1]) {
			continue
		}
		j := i + 1
		for j < w.stop && (login(src[j]) || src[j] == '/') {
			j++
		}
		if j > i+1 {
			out = append(out, edit{i, j, "`" + string(src[i:j]) + "`"})
			i = j - 1
		}
	}
	return out
}

func login(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// span is a byte range of the source.
type span struct{ start, stop int }

// words splits src[start:stop] on whitespace and angle brackets.
func words(src []byte, start, stop int) []span {
	var out []span
	from := -1
	for i := start; i <= stop; i++ {
		sep := i == stop || src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r' || src[i] == '<' || src[i] == '>'
		switch {
		case sep && from >= 0:
			out = append(out, span{from, i})
			from = -1
		case !sep && from < 0:
			from = i
		}
	}
	return out
}

// blockOf is n's nearest block, n itself when it is one.
func blockOf(n ast.Node) ast.Node {
	for n != nil && n.Type() != ast.TypeBlock {
		n = n.Parent()
	}
	return n
}

// edit replaces src[start:stop] with text.
type edit struct {
	start, stop int
	text        string
}

// splice applies edits, which do not overlap, to src.
func splice(src []byte, edits []edit) []byte {
	slices.SortFunc(edits, func(a, b edit) int { return a.start - b.start })
	var out []byte
	at := 0
	for _, e := range edits {
		out = append(append(out, src[at:e.start]...), e.text...)
		at = e.stop
	}
	return append(out, src[at:]...)
}
