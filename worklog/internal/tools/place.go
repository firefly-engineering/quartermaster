package tools

import (
	"slices"
	"strconv"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// A place is where a line unit goes: a project's bucket or Part, or *Process*.

// projectOf is the section of project repo in n, or nil.
func projectOf(n *note.Note, repo string) *note.Project {
	i := slices.IndexFunc(n.Projects, func(p *note.Project) bool { return p.Repo == repo })
	if i < 0 {
		return nil
	}
	return n.Projects[i]
}

// partOf is Part number of project p, or nil.
func partOf(p *note.Project, number int) *note.Part {
	i := slices.IndexFunc(p.Parts, func(pt *note.Part) bool { return pt.N == number })
	if i < 0 {
		return nil
	}
	return p.Parts[i]
}

// appendLine writes line at end, the end of a section whose top-level lists are lists: joining
// the last one when the section ends with it, else as a block of its own.
func appendLine(src []byte, end int, lists []note.Span, line []byte) []byte {
	if len(lists) > 0 && lists[len(lists)-1].End == end {
		return note.Insert(src, end, line)
	}
	return note.InsertBlock(src, end, line)
}

// appendToProcess writes line at the end of Process, in place of its `- —` when that is all
// it holds, adding the section at the end of the note when it has none.
func appendToProcess(n *note.Note, src []byte, r note.Renderer, line []byte) []byte {
	pr := n.Process
	switch {
	case pr == nil:
		return note.InsertBlock(src, len(src), r.ProcessSection(line))
	case pr.List == nil:
		return note.InsertBlock(src, pr.End, line)
	case string(src[pr.List.Start:pr.List.End]) == note.NothingLine:
		return note.Replace(src, *pr.List, line)
	}
	return note.Insert(src, pr.List.End, line)
}

// removeLine removes the list item at s from n's source src, putting back `- —` when it leaves
// its bucket or Process with nothing.
func removeLine(n *note.Note, src []byte, s note.Span) ([]byte, error) {
	var b *note.Bucket
	if p := projectAt(n, s.Start); p != nil {
		b = bucketAt(p, s.Start)
	}
	inProcess := n.Process != nil && s.Start >= n.Process.Start && s.Start < n.Process.End
	out := note.Remove(src, s)
	m, err := reparse(out)
	if err != nil {
		return nil, err
	}
	if inProcess && m.Process != nil && m.Process.List == nil {
		return note.InsertBlock(out, m.Process.End, []byte(note.NothingLine)), nil
	}
	if b == nil {
		return out, nil
	}
	for _, p := range m.Projects {
		if p.Remains == nil {
			continue
		}
		for _, nb := range p.Remains.Buckets {
			if nb.Start == b.Start && nb.End == nb.Heading.End {
				return note.InsertBlock(out, nb.End, []byte(note.NothingLine)), nil
			}
		}
	}
	return out, nil
}

// partName names Part number of project repo, as errors and headlines do.
func partName(repo string, number int) string { return repo + ", Part " + strconv.Itoa(number) }

// newProjectAt is where a new project section goes: after the last one, else before
// Carry-over, else before Process, else at the end.
func newProjectAt(n *note.Note, src []byte) int {
	switch {
	case len(n.Projects) > 0:
		return n.Projects[len(n.Projects)-1].End
	case n.CarryOver != nil:
		return n.CarryOver.Start
	case n.Process != nil:
		return n.Process.Start
	}
	return len(src)
}
