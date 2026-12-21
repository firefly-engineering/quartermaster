package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// ErrNoPart is returned for a Part number a project does not have.
var ErrNoPart = errors.New("no such Part")

// partIcons are the icons a Part is written with (spec §4.2): running, in review, done.
var partIcons = []note.Icon{note.IconInProgress, note.IconInReview, note.IconDone}

// PartWriteInput is part_write's input: one Part, whole.
type PartWriteInput struct {
	Date  string `json:"date,omitempty" jsonschema:"the note's date, YYYY-MM-DD; today (UTC) when absent"`
	Repo  string `json:"repo" jsonschema:"its project, owner/repo; the journal gains its section when it has none"`
	N     int    `json:"n" jsonschema:"the Part's number, 1 or more: rewrites Part n, or adds it in number order"`
	Kind  string `json:"kind" jsonschema:"Human session, Agent batch or Land"`
	Title string `json:"title,omitempty" jsonschema:"one line after the kind, as: wave 1, running"`
	Icon  string `json:"icon" jsonschema:"🔄 while it runs, 🔍 while its work is in review, ✅ when it is done; written as given, never derived"`
	Body  string `json:"body,omitempty" jsonschema:"the markdown under its heading, replacing what it held: lines, a table, anchors (a paragraph ending ^<id>); no heading and no work item"`
}

// PartOutput is a Part where it now is.
type PartOutput struct {
	Repo string   `json:"repo" jsonschema:"its project"`
	Part PartView `json:"part"`
}

// PartWriteOutput is part_write's result.
type PartWriteOutput struct {
	JournalWritten
	Created bool `json:"created" jsonschema:"the Part is new"`
	PartOutput
}

// partWrite creates Part N of a project, or rewrites it whole.
func (d Deps) partWrite(ctx context.Context, in PartWriteInput) (PartWriteOutput, error) {
	icon := note.Icon(in.Icon)
	if !slices.Contains(partIcons, icon) {
		return PartWriteOutput{}, fmt.Errorf("part icon %q: want 🔄 (running), 🔍 (in review) or ✅ (done)", in.Icon)
	}
	if !slices.Contains(note.PartKinds, in.Kind) {
		return PartWriteOutput{}, fmt.Errorf("part kind %q: want one of %s", in.Kind, strings.Join(note.PartKinds, ", "))
	}
	if in.N < 1 {
		return PartWriteOutput{}, fmt.Errorf("part number %d: want 1 or more", in.N)
	}
	created := false
	res, w, err := d.write(ctx, in.Date, "part_write", func(n *note.Note, src []byte, r note.Renderer) ([]byte, string, error) {
		if !note.ValidRepo(in.Repo) {
			return nil, "", fmt.Errorf("repo %q: want owner/repo", in.Repo)
		}
		unit, err := r.Part(note.PartUnit{Icon: icon, N: in.N, Kind: in.Kind, Title: strings.TrimSpace(in.Title), Body: in.Body})
		if err != nil {
			return nil, "", err
		}
		p := projectOf(n, in.Repo)
		if p == nil {
			// A journal has no buckets to make a project's section: the first Part does.
			created = true
			section, err := r.Project(note.ProjectUnit{Icon: note.IconTodo, Repo: in.Repo, Parts: []note.PartUnit{
				{Icon: icon, N: in.N, Kind: in.Kind, Title: strings.TrimSpace(in.Title), Body: in.Body}}})
			if err != nil {
				return nil, "", err
			}
			out, err := note.ListProject(note.InsertBlock(src, newProjectAt(n, src), section), n.FrontMatter, in.Repo)
			if err != nil {
				return nil, "", err
			}
			if err := checkPart(out, in.Repo, in.N, unit); err != nil {
				return nil, "", err
			}
			return out, "add " + partName(in.Repo, in.N) + " — " + in.Kind, nil
		}
		if c := len(slices.DeleteFunc(slices.Clone(p.Parts), func(pt *note.Part) bool { return pt.N != in.N })); c > 1 {
			return nil, "", fmt.Errorf("%s has %d Parts numbered %d: which to rewrite is unclear", in.Repo, c, in.N)
		}
		var out []byte
		if old := partOf(p, in.N); old != nil {
			out = note.Replace(src, old.Span, unit)
		} else {
			created = true
			out = note.InsertBlock(src, newPartAt(p, in.N), unit)
		}
		if err := checkPart(out, in.Repo, in.N, unit); err != nil {
			return nil, "", err
		}
		verb := "rewrite "
		if created {
			verb = "add "
		}
		return out, verb + partName(in.Repo, in.N) + " — " + in.Kind, nil
	})
	if err != nil {
		return PartWriteOutput{}, err
	}
	pt := partOf(projectOf(res.Note, in.Repo), in.N)
	return PartWriteOutput{JournalWritten: w, Created: created, PartOutput: PartOutput{Repo: in.Repo, Part: partView(res.Src, pt)}}, nil
}

// newPartAt is where Part number goes in project p: before its first Part numbered higher, else
// after its last Part, before What remains, else at the end of the section.
func newPartAt(p *note.Project, number int) int {
	for _, pt := range p.Parts {
		if pt.N > number {
			return pt.Start
		}
	}
	switch {
	case len(p.Parts) > 0:
		return p.Parts[len(p.Parts)-1].End
	case p.Remains != nil:
		return p.Remains.Start
	}
	return p.End
}

// checkPart checks that out, the note with unit written as Part number of repo, parses with
// that Part holding exactly unit's bytes and no work item: a heading in the body would end the
// Part early, and a finished Part holds plain lines (spec §4.2).
func checkPart(out []byte, repo string, number int, unit []byte) error {
	n, err := reparse(out)
	if err != nil {
		return err
	}
	pt := partOf(projectOf(n, repo), number)
	if pt == nil || string(out[pt.Start:pt.End]) != string(unit) {
		return fmt.Errorf("%s: the body would end the Part: it may hold no heading", partName(repo, number))
	}
	if len(pt.Items) > 0 {
		return fmt.Errorf("%s: ^%s would be a work item in a Part, which holds plain lines: "+
			"leave out its id, or keep it in its bucket and file it with item_transition's part", partName(repo, number), pt.Items[0].ID)
	}
	return nil
}
