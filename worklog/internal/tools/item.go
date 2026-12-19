package tools

import (
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// insertItem writes u at the end of bucket of project repo, in place of its `- —` when it has
// nothing else. A note without the project gets its section, after the last project, and lists
// it in its front matter; a project
// without What remains or the bucket gets it, the buckets in template order.
func insertItem(n *note.Note, src []byte, r note.Renderer, repo, bucket string, u note.ItemUnit) ([]byte, error) {
	var buckets []note.BucketUnit // every bucket, u in its own, for a new section
	for _, name := range note.BucketNames {
		b := note.BucketUnit{Icon: note.IconNone, Name: name}
		if name == bucket {
			b.Icon, b.Items = u.Icon, []note.ItemUnit{u}
		}
		buckets = append(buckets, b)
	}
	i := slices.IndexFunc(n.Projects, func(p *note.Project) bool { return p.Repo == repo })
	if i < 0 {
		section, err := r.Project(note.ProjectUnit{Icon: note.IconTodo, Repo: repo, Remains: note.IconTodo, Buckets: buckets})
		if err != nil {
			return nil, err
		}
		// The section goes after the front matter, so n's span of it still holds.
		return note.ListProject(note.InsertBlock(src, newProjectAt(n, src), section), n.FrontMatter, repo)
	}
	p := n.Projects[i]
	if p.Remains == nil {
		remains, err := r.Remains(note.IconTodo, buckets)
		if err != nil {
			return nil, err
		}
		return note.InsertBlock(src, p.End, remains), nil
	}
	k := slices.IndexFunc(p.Remains.Buckets, func(b *note.Bucket) bool { return b.Name == bucket })
	if k < 0 {
		b, err := r.Bucket(note.BucketUnit{Icon: u.Icon, Name: bucket, Items: []note.ItemUnit{u}})
		if err != nil {
			return nil, err
		}
		return note.InsertBlock(src, newBucketAt(p.Remains, bucket), b), nil
	}
	line, err := r.Item(u)
	if err != nil {
		return nil, err
	}
	return appendToBucket(src, p.Remains.Buckets[k], line, u.Heading), nil
}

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
