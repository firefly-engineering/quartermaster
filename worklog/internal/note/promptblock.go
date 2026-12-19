package note

import (
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// FindPrompt locates the prompt callout of the work item id in body, the source of a record's
// body (ADR 0021), with the code the note parser reads a work item's prompt with. It returns
// nil when body has no callout. The block's `id=` must be id; a callout that does not parse is
// an error, as in a note. The returned Span is the whole callout, for Replace and Remove.
func FindPrompt(body []byte, id string) (*Prompt, error) {
	p := &parser{src: body, n: &Note{items: map[string]*Item{}}, placed: map[ast.Node]bool{}}
	for i, b := range body {
		if b == '\n' {
			p.lines = append(p.lines, i+1)
		}
	}
	doc := md.Parser().Parse(text.NewReader(body))
	holder := &Item{ID: id}
	for c := doc.FirstChild(); c != nil; c = c.NextSibling() {
		if q, ok := c.(*ast.Blockquote); ok {
			p.blockquote(q, holder)
		}
	}
	if err := p.err(); err != nil {
		return nil, err
	}
	return holder.Prompt, nil
}

// RenderPrompt is the collapsed `> [!prompt]-` callout holding the prompt block of item id, as
// a work item's prompt is written in a note, ending in a newline.
func RenderPrompt(id string, p PromptUnit) (string, error) { return prompt(id, p) }
