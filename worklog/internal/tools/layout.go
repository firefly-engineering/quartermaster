package tools

import (
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Helpers for reading a note of the old layout, buckets and all (ADR 0021): the old-layout
// writers still in use and migrate read it.

// open reports whether an icon is a state other than DONE or DROPPED.
func open(i note.Icon) bool {
	s, ok := note.StateOf(i)
	return ok && s != note.Done && s != note.Dropped
}

// projectAt is the project whose section holds offset off, or nil.
func projectAt(n *note.Note, off int) *note.Project {
	for _, p := range n.Projects {
		if off >= p.Start && off < p.End {
			return p
		}
	}
	return nil
}

// bucketAt is the bucket of project p whose section holds offset off, or nil.
func bucketAt(p *note.Project, off int) *note.Bucket {
	if p.Remains == nil {
		return nil
	}
	for _, b := range p.Remains.Buckets {
		if off >= b.Start && off < b.End {
			return b
		}
	}
	return nil
}

func within(s, section note.Span) bool { return s.Start >= section.Start && s.End <= section.End }
