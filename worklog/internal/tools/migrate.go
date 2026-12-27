package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// wasKey is the property a migrated record keeps its old id in. It is no key of the record
// schema: the store keeps it as any other property the developer adds (spec §4.5).
const wasKey = "was"

// MigrateInput is migrate's input.
type MigrateInput struct {
	Date string `json:"date,omitempty" jsonschema:"the note of the old layout to migrate, YYYY-MM-DD; the latest one when absent"`
}

// MigratedRecord is one record migrate made, or found.
type MigratedRecord struct {
	Old   string `json:"old,omitempty" jsonschema:"the id the item had in the old note; absent for a line with none"`
	ID    string `json:"id" jsonschema:"the record's id"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	Title string `json:"title,omitempty"`
	Ref   string `json:"ref,omitempty"`
	From  string `json:"from" jsonschema:"where it was in the note: its bucket, Rituals, Bosun, Process, Next, a Part, or carry-over"`
}

// MergedItem is an item that shared its ref with a later one, which kept the record.
type MergedItem struct {
	Old   string `json:"old,omitempty"`
	Title string `json:"title,omitempty"`
	Ref   string `json:"ref"`
	Into  string `json:"into" jsonschema:"the later item, which kept the record, by its old id or its title"`
}

// MigrateOutput is migrate's result.
type MigrateOutput struct {
	Source    string            `json:"source" jsonschema:"the date of the note migrated, which is not rewritten"`
	Created   []MigratedRecord  `json:"created" jsonschema:"the records this run wrote"`
	Existing  []MigratedRecord  `json:"existing" jsonschema:"items whose record exists already: left alone"`
	Merged    []MergedItem      `json:"merged" jsonschema:"items with a ref a later item had too: a ref has one record, of the later one"`
	IDs       map[string]string `json:"ids" jsonschema:"every old item id that had one, to the id of its record, created or existing"`
	Warnings  []string          `json:"warnings,omitempty"`
	Changed   bool              `json:"changed" jsonschema:"some record was written"`
	Committed bool              `json:"committed" jsonschema:"the records were committed as one jj change"`
	Skipped   string            `json:"skipped,omitempty" jsonschema:"why they were not committed"`
}

// migrate turns the open work items of a note of the old layout into records (ADR 0021): the
// latest such note, or the one of date, which it never rewrites. It is idempotent: an item
// whose record exists, found by its ref, or by its id for an item with none, is left alone and
// reported. One mutation writes every record, in one commit.
func (d Deps) migrate(ctx context.Context, in MigrateInput) (MigrateOutput, error) {
	today, err := d.dayOf("")
	if err != nil {
		return MigrateOutput{}, err
	}
	vault, err := d.vault()
	if err != nil {
		return MigrateOutput{}, err
	}
	srcDate, n, err := oldNote(vault, today, in.Date)
	if err != nil {
		return MigrateOutput{}, err
	}
	cands, warnings := migrationCandidates(n)
	cands, merged := mergeRefs(cands)
	renumber(cands)
	assignIDs(cands)
	cmdID, err := d.shellCommandID(vault)
	if err != nil {
		return MigrateOutput{}, err
	}

	out := MigrateOutput{Source: srcDate}
	res, err := d.records().Mutate(ctx, today, "migrate", func(tx *record.Tx) (string, error) {
		out = MigrateOutput{Source: srcDate, Merged: merged, Warnings: warnings}
		out.Created, out.Existing, out.IDs = []MigratedRecord{}, []MigratedRecord{}, map[string]string{}
		for i := range cands {
			c := &cands[i]
			have, err := c.find(tx)
			if err != nil {
				return "", err
			}
			if have != nil {
				if had := have.Run != ""; !had {
					if d.setRun(have, cmdID, today); have.Run != "" {
						if err := tx.Update(have); err != nil {
							return "", fmt.Errorf("%s: %w", c.describe(), err)
						}
					}
				}
				out.Existing = append(out.Existing, c.report(have))
				c.note(out.IDs, have.ID)
				continue
			}
			r, err := c.record(srcDate)
			if err != nil {
				return "", err
			}
			if err := tx.Create(r); err != nil {
				return "", fmt.Errorf("%s: %w", c.describe(), err)
			}
			if c.prompt != nil {
				if err := r.SetPrompt(c.prompt.To, c.prompt.Body); err != nil {
					return "", fmt.Errorf("%s: %w", c.describe(), err)
				}
			}
			d.setRun(r, cmdID, today)
			if c.oldID != "" && c.oldID != r.ID {
				if err := r.SetProperty(wasKey, c.oldID); err != nil {
					return "", err
				}
			}
			if err := tx.Update(r); err != nil {
				return "", err
			}
			out.Created = append(out.Created, c.report(r))
			c.note(out.IDs, r.ID)
		}
		return fmt.Sprintf("migrate %s: %d records created, %d existing", srcDate, len(out.Created), len(out.Existing)), nil
	})
	if err != nil {
		return MigrateOutput{}, fmt.Errorf("migrate: %w", err)
	}
	out.Changed, out.Committed, out.Skipped = res.Changed, res.Committed, res.Skipped
	return out, nil
}

// oldNote is the note of the old layout to migrate: the one of date when given, else the latest
// dated note up to today that has the old layout, `YYYY-MM-DD.md` in vault. It is parsed, and
// refused when it does not parse.
func oldNote(vault, today, date string) (string, *note.Note, error) {
	read := func(name string) (*note.Note, error) {
		src, err := os.ReadFile(filepath.Join(vault, name+".md"))
		if err != nil {
			return nil, err
		}
		n, err := note.Parse(src)
		if err != nil {
			return nil, fmt.Errorf("%s.md does not parse, so its items cannot all be migrated; fix it, or name another note with date: %w", name, err)
		}
		return n, nil
	}
	if date != "" {
		if !note.IsDate(date) {
			return "", nil, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
		}
		n, err := read(date)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("no note for %s in %s", date, vault)
		}
		return date, n, err
	}
	entries, err := os.ReadDir(vault)
	if err != nil {
		return "", nil, err
	}
	for i := len(entries) - 1; i >= 0; i-- { // names sort by date: walk back from the end
		e := entries[i]
		name, ok := strings.CutSuffix(e.Name(), ".md")
		if !ok || !e.Type().IsRegular() || !note.IsDate(name) || name > today {
			continue
		}
		b, err := os.ReadFile(filepath.Join(vault, e.Name()))
		if err != nil {
			return "", nil, err
		}
		if note.Empty(b) {
			continue
		}
		n, err := read(name)
		if err != nil {
			return "", nil, err
		}
		if oldLayout(n) {
			return name, n, nil
		}
	}
	return "", nil, fmt.Errorf("no note of the old layout (with Next, buckets, carry-over, Rituals, Bosun or Process) in %s", vault)
}

// oldLayout reports whether n has a unit only the old layout has: a journal holds the status,
// objectives and Parts alone.
func oldLayout(n *note.Note) bool {
	if n.Next != nil || n.CarryOver != nil || n.Rituals != nil || n.Bosun != nil || n.Process != nil {
		return true
	}
	return slices.ContainsFunc(n.Projects, func(p *note.Project) bool { return p.Remains != nil })
}

// candidate is an open item of the old note, on its way to being a record.
type candidate struct {
	line     int // where it is in the note, for the order
	from     string
	oldID    string
	kind     record.Kind
	state    note.State
	title    string
	summary  string
	repo     string
	ref      tracker.Ref
	tier     string
	route    string
	cost     string
	sent     *note.Sent
	verdict  string // a carry-over row's, as written
	prompt   *note.Prompt
	dispatch *note.Dispatch
	checkbox bool   // a manual action: a record with a done checkbox
	rank     int    // its place in Next, 0 for none
	srcNote  string // the note oldID is in, when not the one migrated: a carry-over row's link
	id       string
}

// describe names the candidate for an error.
func (c *candidate) describe() string {
	switch {
	case c.oldID != "":
		return "^" + c.oldID
	case c.title != "":
		return strconv.Quote(c.title)
	}
	return "line " + strconv.Itoa(c.line)
}

func (c *candidate) hasRef() bool { return c.ref != (tracker.Ref{}) }

// find is the record this item has already, nil when none: by its ref, else by its id.
func (c *candidate) find(tx *record.Tx) (*record.Record, error) {
	var r *record.Record
	var err error
	if c.hasRef() {
		r, err = tx.ByRef(c.ref)
	} else {
		r, err = tx.Get(c.id)
	}
	if errors.Is(err, record.ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// record is the candidate as a new record. A record with a ref leaves its id to the store.
func (c *candidate) record(created string) (*record.Record, error) {
	r := &record.Record{
		State: c.state, Kind: c.kind, Title: c.title, Repo: c.repo, Ref: c.ref, Tier: c.tier, Route: c.route,
		Next: c.rank, Created: created,
	}
	r.SetSummary(c.summary)
	if !c.hasRef() {
		r.ID = c.id
	}
	if c.dispatch != nil {
		r.Pane, r.WS = c.dispatch.Pane, c.dispatch.Workspace
	}
	if c.checkbox {
		r.Checkbox = true
	}
	var body strings.Builder
	switch {
	case c.oldID != "" && c.srcNote != "":
		body.WriteString("Migrated from [[" + c.srcNote + "#^" + c.oldID + "]], carried over in [[" + created + "]].\n")
	case c.oldID != "":
		body.WriteString("Migrated from [[" + created + "#^" + c.oldID + "]].\n")
	default:
		body.WriteString("Migrated from [[" + created + "]].\n")
	}
	if c.cost != "" {
		body.WriteString("\nCost: " + c.cost + ".\n")
	}
	if s := c.sent; s != nil {
		line := "Sent to " + s.To + ", **" + s.Status + "**"
		if s.Note != "" {
			line += ", " + s.Note
		}
		body.WriteString("\n" + line + ".\n")
	}
	if c.verdict != "" {
		body.WriteString("\nLast verdict on its carry-over row: " + c.verdict + ".\n")
	}
	r.Body = body.String()
	return r, nil
}

func (c *candidate) report(r *record.Record) MigratedRecord {
	return MigratedRecord{Old: c.oldID, ID: r.ID, Kind: string(r.Kind), State: r.State.String(), Title: r.Title, Ref: refString(r), From: c.from}
}

func (c *candidate) note(ids map[string]string, id string) {
	if c.oldID != "" {
		ids[c.oldID] = id
	}
}

// migrationCandidates are the open items of n, in note order: its work items in buckets,
// Parts, Rituals and Bosun; the lines led by a state icon; the unticked manual actions, Next's
// and Process's included; the Process entries; and the carry-over rows still open. Objectives
// are not items: day_open carries them. A Next line that links an item or a manual action
// ranks that item's record, and a Next checkbox with no id is the manual action itself. It
// returns what it could not read.
func migrationCandidates(n *note.Note) ([]candidate, []string) {
	var cs []candidate
	var warns []string
	warn := func(format string, a ...any) { warns = append(warns, fmt.Sprintf(format, a...)) }

	fromItem := func(it *note.Item, repo, from string, kind record.Kind) {
		if !open(it.Icon) {
			return
		}
		s, _ := note.StateOf(it.Icon)
		c := candidate{
			line: it.Line, from: from, oldID: it.ID, kind: kind, state: s,
			title: cmp.Or(note.Unescape(it.Bare), it.ID), repo: repo, tier: it.Tier, route: it.Route, cost: it.Cost,
			sent: it.Sent, prompt: it.Prompt, dispatch: it.Dispatch,
		}
		if strings.HasPrefix(it.ID, note.BosunPrefix) {
			c.kind = record.KindEvent
		} else if strings.HasPrefix(it.ID, note.RitualPrefix) {
			c.kind = record.KindRitual
		}
		_, c.summary = note.SplitSummary(it.Title)
		c.summary = strings.TrimSpace(note.Unescape(c.summary))
		if it.Ref != "" {
			ref, err := note.ParseRef(it.Ref, "")
			if err != nil {
				warn("^%s: its ref %q is not read: %v", it.ID, it.Ref, err)
			} else {
				c.ref = ref
			}
		}
		c.takeRepo()
		cs = append(cs, c)
	}
	fromEntry := func(e note.Entry, repo, from string, kind record.Kind) {
		if !open(e.Icon) {
			return
		}
		s, _ := note.StateOf(e.Icon)
		c := candidate{line: e.Line, from: from, state: s, repo: repo, kind: kind}
		head, summary := note.SplitSummary(e.Text)
		c.summary = strings.TrimSpace(note.Unescape(summary))
		c.title = note.Unescape(head)
		if ref, rest, ok := note.TitleRef(head); ok {
			c.ref, c.title = ref, note.Unescape(rest)
			if c.title == "" {
				c.title = note.Unescape(head)
			}
		}
		c.takeRepo()
		cs = append(cs, c)
	}

	for _, p := range n.Projects {
		for _, pt := range p.Parts {
			for _, it := range pt.Items {
				fromItem(it, p.Repo, fmt.Sprintf("Part %d of %s", pt.N, p.Repo), "")
			}
		}
		if p.Remains == nil {
			continue
		}
		for _, b := range p.Remains.Buckets {
			kind := bucketKind(b.Name)
			for _, it := range b.Items {
				fromItem(it, p.Repo, b.Name, kind)
			}
			for _, e := range b.Entries {
				fromEntry(e, p.Repo, b.Name, kind)
			}
		}
	}
	if n.Rituals != nil {
		for _, it := range n.Rituals.Items {
			fromItem(it, "", note.RitualsSection, record.KindRitual)
		}
	}
	if n.Bosun != nil {
		for _, it := range n.Bosun.Items {
			fromItem(it, "", note.BosunSection, record.KindEvent)
		}
	}

	itemIDs := map[string]bool{}
	for _, a := range n.Actions {
		if a.ID != "" {
			itemIDs[a.ID] = true
		}
	}
	nextByRef := map[string]int{}
	nextByLine := map[int]int{}
	if n.Next != nil {
		for i, it := range n.Next.Items {
			if it.Ref != "" {
				nextByRef[it.Ref] = i + 1
			}
			nextByLine[it.Line] = i + 1
		}
	}
	paired := map[int]bool{} // Next lines whose checkbox is collected through what they link
	if n.Next != nil {
		for _, it := range n.Next.Items {
			if it.Ref != "" && (itemIDs[it.Ref] || n.Item(it.Ref) != nil) {
				paired[it.Line] = true
			}
		}
	}
	for _, a := range n.Actions {
		if a.Checked || paired[a.Line] {
			continue
		}
		c := candidate{line: a.Line, oldID: a.ID, kind: record.KindAction, state: note.Todo, checkbox: true, from: "Next"}
		head := note.Action(a.Text)
		c.title = note.Unescape(head)
		if _, rest, ok := strings.Cut(a.Text, " · "); ok && head != a.Text {
			c.cost, _, _ = strings.Cut(rest, " · ")
		}
		if p := projectAt(n, a.Start); p != nil {
			c.repo = p.Repo
			c.from = "Part of " + p.Repo
			if b := bucketAt(p, a.Start); b != nil {
				c.from = b.Name
			}
		} else if n.Process != nil && within(a.Span, n.Process.Span) {
			c.from = note.ProcessSection
		} else if n.Next == nil || !within(a.Span, n.Next.Span) {
			c.from = "note"
		}
		cs = append(cs, c)
	}
	if n.Process != nil {
		for _, e := range n.Process.Entries {
			cs = append(cs, candidate{line: e.Line, from: note.ProcessSection, kind: record.KindDecision, state: note.Todo,
				title: note.Unescape(e.Text)})
		}
	}
	if n.CarryOver != nil {
		for _, row := range n.CarryOver.Rows {
			if !row.Open() {
				continue
			}
			if row.Ref != "" && (n.Item(row.Ref) != nil || itemIDs[row.Ref]) {
				continue // the item itself is in this note
			}
			if c, ok := fromCarryOver(row); ok {
				cs = append(cs, c)
			}
		}
	}

	slices.SortStableFunc(cs, func(a, b candidate) int { return cmp.Compare(a.line, b.line) })
	// A Next line ranks what it links: dense ranks, in Next's order.
	type ranked struct{ idx, at int }
	var rs []ranked
	for i := range cs {
		c := &cs[i]
		if at, ok := nextByRef[c.oldID]; ok && c.oldID != "" {
			rs = append(rs, ranked{i, at})
		} else if c.checkbox && c.oldID == "" {
			if at, ok := nextByLine[c.line]; ok {
				rs = append(rs, ranked{i, at})
			}
		}
	}
	slices.SortStableFunc(rs, func(a, b ranked) int { return cmp.Compare(a.at, b.at) })
	for k, r := range rs {
		cs[r.idx].rank = k + 1
	}
	return cs, warns
}

// kindOf is the kind of an item whose bucket has none of its own: an issue with a ref,
// otherwise a decision.
func kindOf(hasRef bool) record.Kind {
	if hasRef {
		return record.KindIssue
	}
	return record.KindDecision
}

// bucketKind is the kind of the records of a bucket: *Decisions for you* decision, *Triage*
// triage, *Your actions* action, *Sent to other repos* send. *Agent queue*, *Waiting* and
// *Outside input: chase* have none of their own: "", which takeRepo settles from the ref.
func bucketKind(name string) record.Kind {
	switch name {
	case "Decisions for you":
		return record.KindDecision
	case note.TriageBucket:
		return record.KindTriage
	case note.ActionsBucket:
		return record.KindAction
	case note.SentBucket:
		return record.KindSend
	}
	return ""
}

// takeRepo settles a candidate once its ref is read: the repo of a candidate with none is its
// ref's, a kind it has none of is an issue with a ref and a decision without, and a manual
// action has a checkbox.
func (c *candidate) takeRepo() {
	if c.kind == "" {
		c.kind = kindOf(c.hasRef())
	}
	if c.repo == "" && c.ref.Repo != "" {
		c.repo = c.ref.Repo
	}
	if c.kind == record.KindAction {
		c.checkbox = true
	}
}

// fromCarryOver reads an open carry-over row: its item cell as written by the old day_open,
// `<item> (<repo>) [[<note>#^<id>|^<id>]]`, and its state cell, `<icon> <STATE> in <bucket>`,
// `<STATE>, manual action in <bucket>` or the text an earlier note gave.
func fromCarryOver(row note.CarryOverRow) (candidate, bool) {
	uncell := func(s string) string { return strings.ReplaceAll(s, `\|`, "|") } // a table cell's escaped pipe
	c := candidate{line: row.Line, from: "carry-over", state: note.Todo, verdict: strings.TrimSpace(uncell(row.Verdict))}
	item := uncell(row.Item)
	if row.Ref != "" {
		if i := strings.LastIndex(item, " [["); i >= 0 {
			item = item[:i]
		}
	}
	item = strings.TrimSpace(item)
	if i := strings.LastIndex(item, " ("); i >= 0 && strings.HasSuffix(item, ")") {
		if repo := item[i+2 : len(item)-1]; note.ValidRepo(repo) {
			c.repo, item = repo, item[:i]
		}
	}
	head, summary := note.SplitSummary(item)
	c.title = note.Unescape(head)
	c.summary = strings.TrimSpace(note.Unescape(summary))
	if ref, rest, ok := note.TitleRef(head); ok {
		c.ref = ref
		if rest != "" {
			c.title = note.Unescape(rest)
		}
	}
	if strings.TrimSpace(c.title) == "" {
		return candidate{}, false
	}
	if row.Ref != "" {
		c.oldID, c.srcNote = row.Ref, row.RefNote
	}
	state := strings.TrimSpace(uncell(row.State))
	text := state
	if icon, rest, ok := leadingIcon(state); ok {
		if s, ok := note.StateOf(icon); ok {
			c.state, text = s, rest
		}
	}
	first, rest, _ := strings.Cut(text, " ")
	first = strings.TrimSuffix(first, ",")
	if s, err := note.ParseState(first); err == nil {
		c.state, text = s, rest
	}
	if strings.HasPrefix(text, "manual action") || strings.Contains(state, ", manual action") {
		c.checkbox = true
	}
	if c.state == note.Done || c.state == note.Dropped {
		return candidate{}, false
	}
	// What is left of the state cell is the item's state as an earlier note gave it.
	text = strings.TrimSpace(text)
	if i := strings.Index(text, " in "); i >= 0 && slices.Contains(note.BucketNames, text[i+4:]) || strings.HasPrefix(text, "manual action") || strings.EqualFold(text, "open") {
		text = ""
	}
	if c.summary == "" {
		c.summary = note.Unescape(text)
	}
	if c.checkbox {
		c.kind = record.KindAction
	}
	c.takeRepo()
	return c, true
}

// leadingIcon cuts the state icon that starts s, and the space after it.
func leadingIcon(s string) (note.Icon, string, bool) {
	for _, i := range []note.Icon{note.IconTodo, note.IconInProgress, note.IconInReview, note.IconWaiting, note.IconDone, note.IconDropped} {
		if rest, ok := strings.CutPrefix(s, string(i)); ok {
			return i, strings.TrimSpace(rest), true
		}
	}
	return "", s, false
}

// fill gives c what it lacks from o, an item it replaces: its prompt, dispatch marker, tier,
// route, cost, summary, repo and rank, so a later row does not lose what an earlier item held.
func (c *candidate) fill(o candidate) {
	if c.prompt == nil {
		c.prompt = o.prompt
	}
	if c.dispatch == nil {
		c.dispatch = o.dispatch
	}
	if c.sent == nil {
		c.sent = o.sent
	}
	c.tier, c.route = cmp.Or(c.tier, o.tier), cmp.Or(c.route, o.route)
	c.cost, c.summary, c.repo = cmp.Or(c.cost, o.cost), cmp.Or(c.summary, o.summary), cmp.Or(c.repo, o.repo)
	if c.rank == 0 {
		c.rank = o.rank
	}
}

// mergeRefs keeps, of the candidates with one ref, the later (ADR 0021: one ref has one
// record), and reports each it dropped. The kept one takes what it lacks from the dropped
// (fill).
func mergeRefs(cs []candidate) ([]candidate, []MergedItem) {
	last := map[string]int{}
	for i, c := range cs {
		if c.hasRef() {
			last[strings.ToLower(c.ref.String())] = i
		}
	}
	out := cs[:0:0]
	merged := []MergedItem{}
	for i, c := range cs {
		if c.hasRef() {
			if k := last[strings.ToLower(c.ref.String())]; k != i {
				merged = append(merged, MergedItem{Old: c.oldID, Title: c.title, Ref: c.ref.String(), Into: cs[k].describe()})
				cs[k].fill(c)
				continue
			}
		}
		out = append(out, c)
	}
	return out, merged
}

// renumber makes the ranks of cs dense again, 1 to n in their order, after a merge dropped some.
func renumber(cs []candidate) {
	var idx []int
	for i, c := range cs {
		if c.rank > 0 {
			idx = append(idx, i)
		}
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(cs[a].rank, cs[b].rank) })
	for k, i := range idx {
		cs[i].rank = k + 1
	}
}

// assignIDs gives each candidate with no ref its id: the slug of its old id, else of its
// title, made unique among the items of the note with a numeric suffix, in note order, so a
// second run names them as the first did. A ref's record takes its id from the store.
func assignIDs(cs []candidate) {
	used := map[string]bool{}
	for i := range cs {
		c := &cs[i]
		if c.hasRef() {
			continue
		}
		base := record.Slug(c.oldID)
		if base == "" {
			base = record.Slug(c.title)
		}
		if base == "" {
			base = "item-" + strconv.Itoa(c.line)
		}
		if len(base) > 90 {
			base = strings.TrimRight(base[:90], "-")
		}
		id := base
		for k := 2; used[id]; k++ {
			id = base + "-" + strconv.Itoa(k)
		}
		used[id] = true
		c.id = id
	}
}
