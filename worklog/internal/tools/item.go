package tools

import (
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// ItemFields are a work item of the old note layout, as carryover_verdict's keep writes it.
type ItemFields struct {
	ID     string       `json:"id" jsonschema:"the item id: lowercase letters, digits and -, unique in the note"`
	Repo   string       `json:"repo,omitempty" jsonschema:"its project, owner/repo; a new item with neither repo nor bucket is created in the note-level ## Bosun section, the home of work items that belong to no project; needed to create into a bucket, unchanged when absent"`
	Bucket string       `json:"bucket,omitempty" jsonschema:"its bucket: Decisions for you, Triage, Your actions, Agent queue, Sent to other repos, Outside input: chase or Waiting; needed with a repo to create, unchanged when absent"`
	Title  string       `json:"title,omitempty" jsonschema:"one line, after its icon and ref link, without the separator ' — '; needed to create"`
	Ref    *string      `json:"ref,omitempty" jsonschema:"the issue or PR it is about, owner/repo#N, or #N in its project, or a Linear issue, <workspace>/<TEAM>-<N>; rendered as a full link. On update unchanged when absent; null clears it"`
	Cost   *string      `json:"cost,omitempty" jsonschema:"what it costs the user, as: 20 min. On update unchanged when absent; null clears it"`
	Route  *string      `json:"route,omitempty" jsonschema:"the next skill that moves it, as: /implement. On update unchanged when absent; null clears it"`
	Tier   *string      `json:"tier,omitempty" jsonschema:"the class of its work, from the worklog skill's tier table, as: design; picks the harness its prompts go to. On update unchanged when absent; null clears it"`
	Body   string       `json:"body,omitempty" jsonschema:"prose under its heading, with no blank line; makes it a ##### item"`
	Prompt *PromptInput `json:"prompt,omitempty" jsonschema:"the prompt its ▶ button sends; makes it a ##### item. An item_upsert update of an item with a prompt refuses an absent one; null drops its prompt and its ▶ buttons, in its bucket and on Next, and it stays a ##### item only with a body"`
	Button string       `json:"button,omitempty" jsonschema:"the ▶ label, as: grill in trunk; with a prompt, send to <to> when absent"`
	Sent   string       `json:"sent,omitempty" jsonschema:"in Sent to other repos, how far its ask has gone: to send, sent, acked or done; written after its title as → <sent_to>, **<sent>**; unchanged when absent"`
	SentTo string       `json:"sent_to,omitempty" jsonschema:"the workspace label its ask goes to, written after the →; unchanged when absent, else the prompt's to"`
}

// ItemOutput is a work item where it now is.
type ItemOutput struct {
	Repo   string   `json:"repo" jsonschema:"its project"`
	Bucket string   `json:"bucket" jsonschema:"its bucket, absent in a Part"`
	Item   ItemView `json:"item"`
}

// itemOutput is work item id of n, where it is.
func itemOutput(n *note.Note, id string) ItemOutput {
	it := n.Item(id)
	o := ItemOutput{Item: itemView(it)}
	if p := projectAt(n, it.Start); p != nil {
		o.Repo = p.Repo
		if b := bucketAt(p, it.Start); b != nil {
			o.Bucket = b.Name
		}
	}
	return o
}

// unit builds the renderer's unit for f in project repo, with its icon and summary.
func unit(f ItemFields, repo string, icon note.Icon, summary string) (note.ItemUnit, error) {
	u := note.ItemUnit{
		ID: f.ID, Icon: icon, Title: strings.TrimSpace(f.Title), Cost: value(f.Cost), Route: value(f.Route),
		Tier: value(f.Tier), Summary: summary, Body: f.Body, Heading: f.Body != "" || f.Prompt != nil,
	}
	if u.Tier != "" {
		tiers, err := skills.Tiers()
		if err != nil {
			return note.ItemUnit{}, err
		}
		if !slices.Contains(tiers, u.Tier) {
			return note.ItemUnit{}, fmt.Errorf("^%s: unknown tier %q: want one of %s", f.ID, u.Tier, strings.Join(tiers, ", "))
		}
	}
	if s := value(f.Ref); s != "" {
		ref, err := note.ParseRef(s, repo)
		if err != nil {
			return note.ItemUnit{}, err
		}
		u.Ref = ref
	}
	if f.Prompt != nil {
		u.Prompt = &note.PromptUnit{To: f.Prompt.To, Body: f.Prompt.Text}
		u.Button = f.Button
		if u.Button == "" {
			u.Button = note.DefaultButton(f.Prompt.To)
		}
	} else if f.Button != "" {
		return note.ItemUnit{}, fmt.Errorf("^%s: a button needs a prompt to send", f.ID)
	}
	switch {
	case f.Sent == "" && f.SentTo != "":
		return note.ItemUnit{}, fmt.Errorf("^%s: sent_to goes with a sent status", f.ID)
	case f.Sent == "":
	case f.Bucket != note.SentBucket:
		return note.ItemUnit{}, fmt.Errorf("^%s: a sent status is for an item in %s, not %s", f.ID, note.SentBucket, f.Bucket)
	default:
		u.Sent = &note.SentUnit{To: f.SentTo, Status: f.Sent}
		if u.Sent.To == "" && f.Prompt != nil {
			u.Sent.To = f.Prompt.To
		}
		if u.Sent.To == "" {
			return note.ItemUnit{}, fmt.Errorf("^%s: a sent status needs the workspace label it goes to: give sent_to or a prompt", f.ID)
		}
	}
	return u, nil
}

// value is *p, "" when p is nil.
func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// kept is the value of a field an update gives as v: v itself, else, when v is absent or "",
// the item's current one, was, unless v is an explicit null, which clears it.
func kept(v *string, was string, null bool) *string {
	if null || value(v) != "" {
		return v
	}
	return &was
}

// createItem writes f as a new work item with icon and summary at the end of its bucket,
// creating the project section, its What remains or the bucket when the note lacks them; with
// neither repo nor bucket, it writes one list line of the note-level `## Bosun` section, the
// home of work items that belong to no project (spec §4.1).
func createItem(n *note.Note, src []byte, r note.Renderer, f ItemFields, icon note.Icon, summary string) ([]byte, error) {
	if !note.ValidID(f.ID) {
		return nil, fmt.Errorf("invalid item id ^%s: lowercase letters, digits and - only", f.ID)
	}
	if strings.TrimSpace(f.Title) == "" {
		return nil, fmt.Errorf("a new work item ^%s needs its title", f.ID)
	}
	if (f.Repo == "") != (f.Bucket == "") {
		return nil, fmt.Errorf("a new work item ^%s needs both its repo and bucket, or neither: with neither it is created in ## %s",
			f.ID, note.BosunSection)
	}
	if usedID(n, f.ID) {
		return nil, fmt.Errorf("^%s already names a manual action or anchor in the note", f.ID)
	}
	if f.Repo == "" {
		return insertBosunItem(n, src, r, f, icon, summary)
	}
	if !slices.Contains(note.BucketNames, f.Bucket) {
		return nil, fmt.Errorf("unknown bucket %q: want one of %s", f.Bucket, strings.Join(note.BucketNames, ", "))
	}
	u, err := unit(f, f.Repo, icon, summary)
	if err != nil {
		return nil, err
	}
	return insertItem(n, src, r, f.Repo, f.Bucket, u)
}

// insertBosunItem writes f as one list line of the `## Bosun` section, creating the section
// after *Rituals*, or *Next*, when the note lacks it.
func insertBosunItem(n *note.Note, src []byte, r note.Renderer, f ItemFields, icon note.Icon, summary string) ([]byte, error) {
	u, err := unit(f, "", icon, summary)
	if err != nil {
		return nil, err
	}
	if u.Heading {
		return nil, fmt.Errorf("^%s: an item of ## %s is one list line: no body or prompt", f.ID, note.BosunSection)
	}
	line, err := r.Item(u)
	if err != nil {
		return nil, err
	}
	b := n.Bosun
	switch {
	case b == nil:
		return note.InsertBlock(src, bosunSectionAt(n, src), r.BosunSection(line)), nil
	case b.List == nil:
		return note.InsertBlock(src, b.End, line), nil
	case string(src[b.List.Start:b.List.End]) == note.NothingLine:
		return note.Replace(src, *b.List, line), nil
	}
	at := b.List.End
	if at > 0 && src[at-1] != '\n' { // a list ending the note with no final newline
		line = append([]byte("\n"), line...)
	}
	return note.Insert(src, at, line), nil
}

// bosunSectionAt is where a new `## Bosun` section goes: after *Rituals*, else after *Next*,
// else before the first project, Carry-over or Process section, else at the end.
func bosunSectionAt(n *note.Note, src []byte) int {
	switch {
	case n.Rituals != nil:
		return n.Rituals.End
	case n.Next != nil:
		return n.Next.End
	case len(n.Projects) > 0:
		return n.Projects[0].Start
	case n.CarryOver != nil:
		return n.CarryOver.Start
	case n.Process != nil:
		return n.Process.Start
	}
	return len(src)
}

// usedID reports whether id names a manual action or an anchor.
func usedID(n *note.Note, id string) bool {
	return slices.ContainsFunc(n.Actions, func(a note.ManualAction) bool { return a.ID == id }) ||
		slices.ContainsFunc(n.Anchors, func(a note.Anchor) bool { return a.ID == id })
}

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
