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

// Refs is the issues a run's text may close: Own, the record's ref, and Members, a batch's
// members' refs (ADR 0023). A closing keyword naming any other issue is neutralised.
type Refs struct {
	Own     tracker.Ref
	Members []tracker.Ref
}

// all is every ref of refs, Own first.
func (r Refs) all() []tracker.Ref { return append([]tracker.Ref{r.Own}, r.Members...) }

// allows reports whether core, a closing keyword's issue, is one of refs.
func (r Refs) allows(core string) bool {
	return slices.ContainsFunc(r.all(), func(m tracker.Ref) bool { return names(core, m) })
}

// closer scans words for closing keywords and mentions: a keyword's issue refs does not allow,
// and every `@name`, become edits putting them in code spans.
type closer struct {
	refs    Refs
	pending bool // the last word was a closing keyword
	found   found
	edits   []edit
}

// found is the refs that a text names: those of a closing keyword, and those that a link leads to.
type found struct{ closed, linked []tracker.Ref }

func (c *closer) scan(src []byte, start, stop int) {
	for _, w := range words(src, start, stop) {
		word := string(src[w.start:w.stop])
		if c.pending {
			c.pending = false
			if core := refCore(word); core != "" {
				refs := c.refs.all()
				if i := slices.IndexFunc(refs, func(r tracker.Ref) bool { return names(core, r) }); i >= 0 {
					c.found.closed = append(c.found.closed, refs[i])
				} else {
					c.edits = append(c.edits, edit{w.start, w.start + len(core), "`" + core + "`"})
				}
				continue
			}
		}
		if slices.Contains(closing, strings.ToLower(strings.TrimSuffix(word, ":"))) {
			c.pending = true
			continue
		}
		c.edits = append(c.edits, mentions(src, w)...)
	}
}

// Body is a report's body, markdown, as a PR's: a first line saying a sandboxed agent wrote the
// change (naming the record id, unless the own ref is a private task's), and beside it, when
// forced is non-empty, one sentence naming every gate `--force` passed and its neutralised
// reason; every `@name` put in a code span, so nobody is notified; a closing keyword's issue put
// in one too unless refs allows it; raw HTML escaped, so it shows as text and hides nothing;
// and, when no closing keyword names refs.Own, a last line closing it. A Jira ticket of refs
// that a keyword names and nothing links gets such a line too, as its key alone leads nowhere. A private task's ref gets
// none: the PR is public.
func Body(body, id string, refs Refs, forced ...Refusal) string {
	ref := refs.Own
	bodyText, in := neutralise(body, refs)
	var b strings.Builder
	b.WriteString("*A sandboxed agent wrote this change")
	if !ref.Beadwork() && id != "" {
		b.WriteString(" (worklog record " + id + ")")
	}
	b.WriteString("; quartermaster's publisher checked and published it.*")
	if len(forced) > 0 {
		b.WriteString("\n" + forcedLine(forced))
	}
	b.WriteString("\n\n")
	b.WriteString(strings.TrimRight(bodyText, "\n"))
	for _, r := range refs.all() {
		closed := slices.Contains(in.closed, r)
		if line := closingLine(r); line != "" && (!closed && r == ref || closed && r.Jira() && !slices.Contains(in.linked, r)) {
			b.WriteString("\n\n" + line)
		}
	}
	b.WriteString("\n")
	return b.String()
}

// neutralise parses s as markdown with goldmark and splices neutralised mentions, disallowed
// closing keywords and escaped raw HTML, also reporting which of refs it names.
func neutralise(s string, refs Refs) (string, found) {
	src := []byte(s)
	root := markdown.Parser().Parse(text.NewReader(src))
	c := &closer{refs: refs}
	var block ast.Node
	scan := func(n ast.Node, start, stop int) {
		if b := blockOf(n); b != block {
			block, c.pending = b, false
		}
		c.scan(src, start, stop)
	}
	escape := func(start, stop int) {
		for i := start; i < stop; i++ {
			if src[i] == '<' {
				c.edits = append(c.edits, edit{i, i + 1, "&lt;"})
			}
		}
	}
	links := func(to string) {
		if r, ok := tracker.RefFromURL(to); ok {
			c.found.linked = append(c.found.linked, r)
		}
	}
	// A backtick the parser left as text closes no span where it is, but would pair with one the
	// edits add, and leave a mention bare: it is escaped, which shows it the same.
	literal := func(start, stop int) {
		for i := start; i < stop; i++ {
			slashes := 0
			for j := i - 1; j >= 0 && src[j] == '\\'; j-- {
				slashes++
			}
			if src[i] == '`' && slashes%2 == 0 {
				c.edits = append(c.edits, edit{i, i, "\\"})
			}
		}
	}
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Link:
			links(string(n.Destination))
		case *ast.AutoLink:
			links(string(n.URL(src)))
			return ast.WalkSkipChildren, nil
		case *ast.CodeSpan, *ast.FencedCodeBlock, *ast.CodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			literal(n.Segment.Start, n.Segment.Stop)
			scan(n, n.Segment.Start, n.Segment.Stop)
		case *ast.RawHTML:
			for i := 0; i < n.Segments.Len(); i++ {
				s := n.Segments.At(i)
				escape(s.Start, s.Stop)
				literal(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
		case *ast.HTMLBlock:
			lines := n.Lines()
			for i := 0; i < lines.Len(); i++ {
				s := lines.At(i)
				escape(s.Start, s.Stop)
				literal(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
			if n.HasClosure() {
				s := n.ClosureLine
				escape(s.Start, s.Stop)
				literal(s.Start, s.Stop)
				scan(n, s.Start, s.Stop)
			}
		}
		return ast.WalkContinue, nil
	})
	return string(splice(src, c.edits)), c.found
}

// Closes reports whether a closing keyword of body, a PR's, names ref.
func Closes(body string, ref tracker.Ref) bool {
	_, in := neutralise(body, Refs{Own: ref})
	return slices.Contains(in.closed, ref)
}

// forcedLine is the header sentence naming every gate `--force` passed and its neutralised reason.
func forcedLine(forced []Refusal) string {
	parts := make([]string, len(forced))
	for i, r := range forced {
		part, _ := neutralise(r.Gate+": "+oneLine(r.Reason), Refs{})
		parts[i] = part
	}
	s := "The developer published this change with `--force`, past " + strings.Join(parts, "; ")
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func oneLine(s string) string { return lineBreaks.Replace(s) }

// closingLine is the line that closes ref when the PR merges: "" for a private task's.
func closingLine(ref tracker.Ref) string {
	switch {
	case ref.Beadwork(), ref == (tracker.Ref{}):
		return ""
	case ref.Linear():
		return "Fixes " + ref.Key()
	case ref.Jira():
		return JiraLine(ref)
	}
	return "Fixes " + ref.Repo + "#" + strconv.Itoa(ref.N)
}

// JiraLine is the line of a pull request that names the Jira ticket ref and links it (ADR 0034).
// GitHub closes nothing by it: refresh moves the ticket once the pull request merges.
func JiraLine(ref tracker.Ref) string { return "Fixes [" + ref.Key() + "](" + ref.URL() + ")" }

// names reports whether core, a closing keyword's issue, is ref.
func names(core string, ref tracker.Ref) bool {
	if ref == (tracker.Ref{}) {
		return false
	}
	if ref.Linear() {
		return core == ref.Key()
	}
	if ref.Jira() {
		r, ok := tracker.RefFromURL(core)
		return core == ref.Key() || ok && r == ref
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
	return strings.EqualFold(r.Repo, ref.Repo) && r.N == ref.N && r.GitHub()
}

// refCore is the issue a word after a closing keyword names, the word cut at the first
// character no ref holds and stripped of trailing punctuation: `#N`, `o/r#N`, an issue's URL,
// a Linear identifier or a Jira key. "" when it names none.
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
		// A Linear identifier or a Jira key: a team's or project's key, uppercase letters and digits from a letter, `-`, a number.
		team, n, ok := strings.Cut(w, "-")
		if ok && team != "" && unicode.IsUpper(rune(team[0])) && strings.Trim(team, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" &&
			n != "" && strings.Trim(n, "0123456789") == "" {
			return w
		}
	}
	return ""
}

// mentions puts each `@name` of w in a code span.
func mentions(src []byte, w span) []edit {
	var out []edit
	for _, m := range mentionSpans(src, w) {
		out = append(out, edit{m.start, m.stop, "`" + string(src[m.start:m.stop]) + "`"})
	}
	return out
}

// mentionSpans is each `@name` of w: an `@` that does not follow a letter or digit, then a
// GitHub login's characters, or a team's (`@org/team`).
func mentionSpans(src []byte, w span) []span {
	var out []span
	for i := w.start; i < w.stop; i++ {
		if src[i] != '@' || i > w.start && login(src[i-1]) {
			continue
		}
		j := i + 1
		for j < w.stop && (login(src[j]) || src[j] == '/') {
			j++
		}
		if j > i+1 {
			out = append(out, span{i, j})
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

// Printable is s for a terminal: every control and formatting character, a line break too, is
// U+FFFD, so text someone else chose, such as a file name in a refusal, cannot move the cursor,
// clear the screen or reorder what is shown.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}
