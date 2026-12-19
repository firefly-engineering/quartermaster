package note

import (
	"bytes"
	"cmp"
	"slices"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// Free text the worklog writes (a title, a summary, a status line, a Part body) reaches Obsidian
// as Markdown, where a bare `<owner>` is an HTML tag and is hidden. The renderer writes such a
// `<` as `\<`, a CommonMark backslash escape, and the parser reads `\<` back as `<`, so a read
// then a write leaves the note as it was. Code spans, code blocks, link destinations, autolinks and the
// worklog's own dispatch marker are left as written. Other Markdown syntax is not escaped:
// callers write it on purpose.

// inlinePrefix makes Escape's text a paragraph's inline content, whatever it starts with.
const inlinePrefix = "x "

// Escape is s, one line of free text placed inside a line, with each `<` that does not start a
// dispatch marker written as `\<`, outside code spans, link destinations and autolinks. A `<` already
// escaped is kept, so Escape of an escaped text is that text.
func Escape(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	return strings.TrimPrefix(rewriteLt([]byte(inlinePrefix+s), escapeAt), inlinePrefix)
}

// EscapeBlock is Escape for Markdown blocks, as a Part's or a work item's body: it also leaves
// fenced and indented code blocks as written.
func EscapeBlock(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	return rewriteLt([]byte(s), escapeAt)
}

// Unescape is s, one line of free text, with each `\<` read as `<`, outside code spans.
func Unescape(s string) string {
	if !strings.Contains(s, `\<`) {
		return s
	}
	return strings.TrimPrefix(rewriteLt([]byte(inlinePrefix+s), unescapeAt), inlinePrefix)
}

// UnescapeBlock is Unescape for Markdown blocks.
func UnescapeBlock(s string) string {
	if !strings.Contains(s, `\<`) {
		return s
	}
	return rewriteLt([]byte(s), unescapeAt)
}

// lt is one edit of rewriteLt: the byte at offset at is dropped, or a backslash is put before it.
// at is -1 for no edit.
type lt struct {
	at   int  // the offset of the byte the edit concerns
	drop bool // drop it, else put a `\` before it
}

// escapeAt and unescapeAt decide, for the `<` at src[i], what to do with it.
func escapeAt(src []byte, i int) (lt, int) {
	if end := markerEnd(src, i); end > 0 {
		return lt{at: -1}, end
	}
	if backslashes(src, i)%2 == 1 {
		return lt{at: -1}, i + 1
	}
	return lt{at: i}, i + 1
}

func unescapeAt(src []byte, i int) (lt, int) {
	if backslashes(src, i)%2 == 1 {
		return lt{at: i - 1, drop: true}, i + 1
	}
	return lt{at: -1}, i + 1
}

// backslashes is the length of the run of backslashes ending just before src[i].
func backslashes(src []byte, i int) int {
	n := 0
	for i-n > 0 && src[i-n-1] == '\\' {
		n++
	}
	return n
}

// markerEnd is the offset after the dispatch marker starting at src[i], 0 when none does.
func markerEnd(src []byte, i int) int {
	if !bytes.HasPrefix(src[i:], []byte(markerOpen)) {
		return 0
	}
	j := bytes.Index(src[i:], []byte(markerClose))
	if j < 0 {
		return 0
	}
	end := i + j + len(markerClose)
	if _, ok := parseMarker(string(src[i:end])); !ok {
		return 0
	}
	return end
}

// rewriteLt parses src as Markdown and applies decide to each `<` in its plain text, raw HTML
// and HTML blocks: not its code, a link's destination or an autolink (`<https://…>`, `<mailto:…>`), which
// is a link the writer meant and has no text node to scan.
func rewriteLt(src []byte, decide func(src []byte, i int) (lt, int)) string {
	doc := md.Parser().Parse(text.NewReader(src))
	var edits []lt
	scan := func(start, stop int) {
		for i := start; i < stop; {
			j := bytes.IndexByte(src[i:stop], '<')
			if j < 0 {
				return
			}
			e, next := decide(src, i+j)
			if e.at >= 0 && e.at >= start-1 {
				edits = append(edits, e)
			}
			i = max(next, i+j+1)
		}
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Text:
			if _, inCode := v.Parent().(*ast.CodeSpan); !inCode {
				scan(v.Segment.Start, v.Segment.Stop)
			}
		case *ast.RawHTML:
			for i := range v.Segments.Len() {
				seg := v.Segments.At(i)
				scan(seg.Start, seg.Stop)
			}
		case *ast.HTMLBlock:
			for i := range v.Lines().Len() {
				seg := v.Lines().At(i)
				scan(seg.Start, seg.Stop)
			}
		}
		return ast.WalkContinue, nil
	})
	var out bytes.Buffer
	prev := 0
	for _, e := range sortedEdits(edits) {
		out.Write(src[prev:e.at])
		if e.drop {
			prev = e.at + 1
		} else {
			out.WriteByte('\\')
			prev = e.at
		}
	}
	out.Write(src[prev:])
	return out.String()
}

// sortedEdits is edits in offset order, each offset once.
func sortedEdits(edits []lt) []lt {
	slices.SortFunc(edits, func(a, b lt) int { return cmp.Compare(a.at, b.at) })
	return slices.CompactFunc(edits, func(a, b lt) bool { return a.at == b.at })
}

// unescape reads the free text of n's parsed units as the caller wrote it: `\<` as `<`. The
// units' spans and the note's source stay as written.
func (n *Note) unescape() {
	seen := map[*Item]bool{}
	item := func(it *Item) {
		if it == nil || seen[it] {
			return
		}
		seen[it] = true
		it.Title, it.Bare, it.lead, it.Cost = Unescape(it.Title), Unescape(it.Bare), Unescape(it.lead), Unescape(it.Cost)
		if s := it.Sent; s != nil {
			s.Title, s.Note = Unescape(s.Title), Unescape(s.Note)
		}
	}
	if n.Status != nil {
		n.Status.Label = Unescape(n.Status.Label)
	}
	if n.Objectives != nil {
		for i := range n.Objectives.Rows {
			r := &n.Objectives.Rows[i]
			r.Objective, r.DoneWhen, r.Progress = Unescape(r.Objective), Unescape(r.DoneWhen), Unescape(r.Progress)
		}
	}
	if n.Rituals != nil {
		for _, it := range n.Rituals.Items {
			item(it)
		}
	}
	for _, p := range n.Projects {
		for _, pt := range p.Parts {
			pt.Title = Unescape(pt.Title)
			for _, it := range pt.Items {
				item(it)
			}
		}
		if p.Remains == nil {
			continue
		}
		for _, b := range p.Remains.Buckets {
			for _, it := range b.Items {
				item(it)
			}
			for i := range b.Entries {
				b.Entries[i].Text = Unescape(b.Entries[i].Text)
			}
		}
	}
	for _, it := range n.items {
		item(it)
	}
	if n.CarryOver != nil {
		for i := range n.CarryOver.Rows {
			r := &n.CarryOver.Rows[i]
			r.Item, r.State, r.Verdict = Unescape(r.Item), Unescape(r.State), Unescape(r.Verdict)
		}
	}
	if n.Process != nil {
		for i := range n.Process.Entries {
			n.Process.Entries[i].Text = Unescape(n.Process.Entries[i].Text)
		}
	}
	for i := range n.Actions {
		n.Actions[i].Text = Unescape(n.Actions[i].Text)
	}
}
