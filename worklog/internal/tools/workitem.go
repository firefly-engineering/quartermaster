package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// PromptInput is a work item's prompt block.
type PromptInput struct {
	To   string `json:"to" jsonschema:"the project whose session it goes to, owner/repo, whose workspace is opened if need be; or a workspace label, only looked up"`
	Text string `json:"text" jsonschema:"the self-contained prompt"`
}

// ItemUpsertInput is item_upsert's input: a work item is a record. There is no bucket. The
// record's id is derived from its ref when it has one; a record with no ref names its own.
// Creating needs a title. An update changes only the fields given: a field left out stays, and
// an explicit null clears a ref, tier, route or prompt (a labels list of [] clears the labels).
// It never moves the record's state (item_transition does, and reopen for a finished one) or its
// rank (next_set does).
type ItemUpsertInput struct {
	Date   string       `json:"date,omitempty" jsonschema:"the journal's date, YYYY-MM-DD, which names the commit and a new record's created date; today (UTC) when absent"`
	ID     string       `json:"id,omitempty" jsonschema:"the record's id: lowercase letters, digits and -, a slug. Needed for a record with no ref; with a ref it is derived (quartermaster-268), and when given must be that one"`
	Repo   string       `json:"repo,omitempty" jsonschema:"the project the work is in, owner/repo; a GitHub or beadwork ref's own repo, or the project that tracks a Jira ref's, when absent on create; unchanged when absent"`
	Ref    *string      `json:"ref,omitempty" jsonschema:"the issue it is about, owner/repo#N, or #N in repo, or a Linear issue, <workspace>/<TEAM>-<N>, or a Jira ticket, jira:<site>/<KEY>-<N>, or beadwork:owner/repo/<task>. It names the record, so it cannot change; null clears it, keeping the id"`
	Title  string       `json:"title,omitempty" jsonschema:"one line; needed to create"`
	Tier   *string      `json:"tier,omitempty" jsonschema:"the class of its work, from the worklog skill's tier table, as: design; picks the harness its prompts go to. null clears it"`
	Route  *string      `json:"route,omitempty" jsonschema:"the next skill that moves it, as: /implement. null clears it"`
	Kind   string       `json:"kind,omitempty" jsonschema:"what the record is: issue, batch, decision, triage, ritual, event or send (a manual action is action_upsert's). A new record with a ref is an issue when absent; one with no ref needs it. Unchanged when absent on update, and refused on a record that is not TODO"`
	Labels []string     `json:"labels,omitempty" jsonschema:"the issue's own labels, replacing them; [] clears them"`
	Prompt *PromptInput `json:"prompt,omitempty" jsonschema:"the prompt starting the record sends, written as its qm-prompt block; sets run, its ▶ link in Obsidian, when that surface is on and the vault has a Shell commands id. null drops the prompt"`
	Body   string       `json:"body,omitempty" jsonschema:"its free notes: the body outside the prompt block, replacing what it held; unchanged when absent"`
	State  string       `json:"state,omitempty" jsonschema:"a new record's state, TODO when absent; item_transition moves an existing one"`
	Reopen bool         `json:"reopen,omitempty" jsonschema:"bring a finished record (DONE or DROPPED, not a manual action), or a triage one WAITING because its agent stalled or exited, back to TODO with nothing of its last run: no summary, closed date, marker, report or phase; pr and branches stay only while the PR is open; a triage record also drops its tier, route and prompt. Refused for any other record"`

	Unattended bool   `json:"unattended,omitempty" jsonschema:"reopen is bosun's, not the developer's: only a DONE issue or triage record; never set it by hand"`
	Reopened   string `json:"reopened,omitempty" jsonschema:"with unattended reopen: when the issue was reopened on its tracker, RFC 3339, kept on the record; never set it by hand"`

	// null holds the fields given as an explicit JSON null, which decodes as an absent one does.
	null struct{ prompt, ref, tier, route bool }
}

// UnmarshalJSON decodes in, refusing unknown fields, and tells an explicit null prompt, ref,
// tier or route from an absent one, which decode alike into a nil pointer.
func (in *ItemUpsertInput) UnmarshalJSON(b []byte) error {
	type plain ItemUpsertInput // in's fields, without this method
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*plain)(in)); err != nil {
		return err
	}
	var raw struct{ Prompt, Ref, Tier, Route json.RawMessage }
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	isNull := func(m json.RawMessage) bool { return string(m) == "null" }
	in.null.prompt, in.null.ref, in.null.tier, in.null.route = isNull(raw.Prompt), isNull(raw.Ref), isNull(raw.Tier), isNull(raw.Route)
	return nil
}

// ItemUpsertOutput is item_upsert's result.
type ItemUpsertOutput struct {
	RecordWritten
	Created  bool       `json:"created" jsonschema:"the record is new"`
	Record   RecordView `json:"record"`
	Warnings []string   `json:"warnings,omitempty" jsonschema:"one line each: what the record as written lacks, as a TODO record with a /… route and no prompt, so starting it cannot send that command; the write went through"`
}

// itemUpsert creates a record, or updates the one the ref or id names.
func (d Deps) itemUpsert(ctx context.Context, in ItemUpsertInput) (ItemUpsertOutput, error) {
	return d.itemUpsertWith(ctx, in, d.router())
}

// itemUpsertWith is itemUpsert reading a reopened record's PR from trk, which tests stand a fake in.
func (d Deps) itemUpsertWith(ctx context.Context, in ItemUpsertInput, trk tracker.Tracker) (ItemUpsertOutput, error) {
	date, err := d.dayOf(in.Date)
	if err != nil {
		return ItemUpsertOutput{}, err
	}
	var ref tracker.Ref
	if in.Ref != nil && *in.Ref != "" {
		if ref, err = note.ParseRef(*in.Ref, in.Repo); err != nil {
			return ItemUpsertOutput{}, err
		}
	}
	if in.ID != "" {
		if err := record.CheckID(in.ID); err != nil {
			return ItemUpsertOutput{}, err
		}
	}
	if err := checkTier(in.Tier); err != nil {
		return ItemUpsertOutput{}, err
	}
	kind, err := parseKind(in.Kind)
	if err != nil {
		return ItemUpsertOutput{}, err
	}
	state := note.Todo
	if in.State != "" {
		if state, err = note.ParseState(in.State); err != nil {
			return ItemUpsertOutput{}, err
		}
	}
	vault, err := d.vault()
	if err != nil {
		return ItemUpsertOutput{}, err
	}
	cmdID, err := d.shellCommandID(vault)
	if err != nil {
		return ItemUpsertOutput{}, err
	}
	s := d.records()
	var out ItemUpsertOutput
	var id, pr string
	var prOpen bool
	by := record.ByDeveloper
	if in.Unattended {
		by = record.ByBosun
	}
	if in.Reopened != "" {
		if _, err := time.Parse(time.RFC3339, in.Reopened); err != nil || !in.Reopen || !in.Unattended {
			return ItemUpsertOutput{}, fmt.Errorf("reopened %q: want an RFC 3339 time, with reopen and unattended", in.Reopened)
		}
	}
	if in.Reopen {
		if pr, prOpen, err = reopenPR(ctx, s, in, ref, by, trk); err != nil {
			return ItemUpsertOutput{}, err
		}
	}
	res, err := s.Mutate(ctx, date, "item_upsert", func(tx *record.Tx) (string, error) {
		out = ItemUpsertOutput{}
		r, err := findForUpsert(tx, in, ref)
		if err != nil {
			return "", err
		}
		out.Created = r == nil
		verb := "update "
		if out.Created {
			verb = "create "
			if r, err = newRecord(d.Config.Projects, in, ref, state, kind, date); err != nil {
				return "", err
			}
		} else if in.State != "" {
			return "", fmt.Errorf("%s exists: item_transition moves it, item_upsert keeps its state", r.ID)
		} else if r.Kind == record.KindAction {
			return "", fmt.Errorf("%s is a manual action: action_upsert writes it", r.ID)
		}
		if in.Reopen {
			if out.Created {
				return "", errors.New("reopen: there is no such record yet")
			}
			if err := r.CheckReopen(by); err != nil {
				return "", err
			}
			if r.PR != "" && r.PR != pr {
				return "", fmt.Errorf("%s: its pr changed meanwhile: reopen it again", r.ID)
			}
			if err := r.Reopen(by, prOpen); err != nil {
				return "", err
			}
			// The batch's pull request, merged, would finish the ticket again.
			if r.Ref.Jira() && r.Batch != "" {
				if b, err := tx.Get(r.Batch); err == nil && !b.Open() {
					r.Batch = ""
				} else if err != nil && !errors.Is(err, record.ErrNotFound) {
					return "", err
				}
			}
			if in.Reopened != "" {
				r.Reopened = in.Reopened
			}
		}
		if err := applyFields(r, in, ref); err != nil {
			return "", err
		}
		if out.Created || in.Repo != "" {
			if err := d.Config.Projects.CheckRepo(r.Ref, r.Repo); err != nil {
				return "", err
			}
		}
		if out.Created {
			err = tx.Create(r)
			if err == nil && in.ID != "" && r.ID != in.ID {
				err = fmt.Errorf("id %q: the ref names the record %s", in.ID, r.ID)
			}
			if err != nil {
				return "", err
			}
		}
		// A prompt block names its record, so a new record gets its id first.
		if err := applyPrompt(r, in); err != nil {
			return "", err
		}
		d.setRun(r, cmdID, date)
		if err := tx.Update(r); err != nil {
			return "", err
		}
		id = r.ID
		if out.Record, err = recordView(r); err != nil {
			return "", err
		}
		if w := noPrompt(r, out.Record.Prompt != nil); w != "" {
			out.Warnings = []string{w}
		}
		return verb + r.ID, nil
	})
	if err != nil {
		return ItemUpsertOutput{}, err
	}
	out.RecordWritten = recordWritten(s.Path(id), res)
	return out, nil
}

// reopenPR reads the record a reopen names, before the vault's lock, and whether its pr is still
// open, which decides if the reopened record keeps it. pr is "" for a record with none, or one
// that names no pull request, or that by cannot reopen, which the mutation refuses.
func reopenPR(ctx context.Context, s *record.Store, in ItemUpsertInput, ref tracker.Ref, by record.Requester, trk tracker.Tracker) (pr string, open bool, err error) {
	var r *record.Record
	if ref != (tracker.Ref{}) {
		r, err = s.ByRef(ref)
	} else {
		r, err = s.Get(in.ID)
	}
	if errors.Is(err, record.ErrNotFound) {
		return "", false, nil // the mutation says so
	}
	if err != nil || r.PR == "" || r.CheckReopen(by) != nil {
		return "", false, err
	}
	p, ok := tracker.RefFromURL(r.PR)
	if !ok {
		if p, err = note.ParseRef(r.PR, r.Repo); err != nil {
			return r.PR, false, nil
		}
	}
	is, err := trk.Issue(ctx, p)
	switch {
	case errors.Is(err, tracker.ErrNotFound):
		return r.PR, false, nil
	case err != nil:
		return "", false, fmt.Errorf("%s: not reopened: whether its pr %s is still open cannot be read: %w", r.ID, r.PR, err)
	}
	return r.PR, is.State == tracker.Open, nil
}

// findForUpsert is the record the input names, nil when it has none yet.
func findForUpsert(tx *record.Tx, in ItemUpsertInput, ref tracker.Ref) (*record.Record, error) {
	var r *record.Record
	var err error
	switch {
	case ref != (tracker.Ref{}):
		r, err = tx.ByRef(ref)
		switch {
		case err == nil && in.ID != "" && in.ID != r.ID:
			return nil, fmt.Errorf("id %q: the ref names the record %s", in.ID, r.ID)
		case errors.Is(err, record.ErrNotFound) && in.ID != "":
			if other, gerr := tx.Get(in.ID); gerr == nil {
				return nil, fmt.Errorf("%s is the record of %s: a ref names the record and cannot change", in.ID, refString(other))
			}
		}
	case in.ID != "":
		r, err = tx.Get(in.ID)
	default:
		return nil, errors.New("item_upsert needs a ref, or an id for an item with none")
	}
	if errors.Is(err, record.ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// newRecord is the record in describes, which does not exist yet.
func newRecord(projects config.Projects, in ItemUpsertInput, ref tracker.Ref, state note.State, kind record.Kind, date string) (*record.Record, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("a new record needs a title")
	}
	r := &record.Record{ID: in.ID, State: state, Kind: kind, Created: date, Title: strings.TrimSpace(in.Title)}
	if ref == (tracker.Ref{}) {
		if in.ID == "" {
			return nil, errors.New("a record with no ref needs an id")
		}
		if _, err := record.SlugID(in.ID); err != nil {
			return nil, err
		}
	}
	r.Ref = ref
	if in.Repo == "" {
		r.Repo = cmp.Or(ref.Repo, projects.JiraRepo(ref))
	}
	return r, nil
}

// parseKind is the kind item_upsert's input names: "" for none, never `action`, which only
// action_upsert writes.
func parseKind(s string) (record.Kind, error) {
	k := record.Kind(s)
	switch {
	case k == "":
		return "", nil
	case k == record.KindAction:
		return "", errors.New("kind action: action_upsert writes manual actions")
	case !k.Valid():
		return "", fmt.Errorf("kind %q: want one of %v", s, vocab.Kinds())
	}
	return k, nil
}

// applyFields writes the fields in gives onto r, but its prompt.
func applyFields(r *record.Record, in ItemUpsertInput, ref tracker.Ref) error {
	if in.Repo != "" {
		if !note.ValidRepo(in.Repo) {
			return fmt.Errorf("repo %q: want owner/repo", in.Repo)
		}
		r.Repo = in.Repo
	}
	switch {
	case in.null.ref:
		r.Ref = tracker.Ref{}
	case ref != (tracker.Ref{}) && r.Ref != (tracker.Ref{}) && !strings.EqualFold(ref.String(), r.Ref.String()):
		return fmt.Errorf("%s: its ref is %s: a ref names the record and cannot change", r.ID, r.Ref)
	}
	if t := strings.TrimSpace(in.Title); t != "" {
		if strings.ContainsAny(t, "\r\n") {
			return fmt.Errorf("title %q: want one line", t)
		}
		cleaned, err := cleanTitle(t, r.Ref)
		if err != nil {
			return err
		}
		r.Title = cleaned
	}
	if in.null.tier {
		r.Tier = ""
	} else if in.Tier != nil && *in.Tier != "" {
		r.Tier = *in.Tier
	}
	if in.null.route {
		r.Route = ""
	} else if in.Route != nil && *in.Route != "" {
		r.Route = *in.Route
	}
	if in.Kind != "" {
		if r.Kind != "" && r.Kind != record.Kind(in.Kind) && r.State != note.Todo {
			fix := "its kind changes only while it is TODO"
			if !r.Open() {
				fix += ": reopen it (reopen: true) in the same call or first"
			}
			return fmt.Errorf("%s is a %s %s record: %s", r.ID, r.State, r.Kind, fix)
		}
		// A triage's agent is of no use to another kind: refresh closes its tab.
		if r.Kind == record.KindTriage && record.Kind(in.Kind) != record.KindTriage && r.WS == "" {
			r.SetPane("", "")
		}
		r.Kind = record.Kind(in.Kind)
	}
	if in.Labels != nil {
		r.Labels = slices.Clone(in.Labels)
	}
	if in.Body != "" {
		if err := setNotes(r, in.Body); err != nil {
			return err
		}
	}
	return nil
}

// cleanTitle removes a leading link pointing to ref (and its `: ` / ` — ` separator) from title,
// refusing a title that would be left empty.
func cleanTitle(title string, ref tracker.Ref) (string, error) {
	if ref == (tracker.Ref{}) {
		return title, nil
	}
	linkRef, rest, ok := note.TitleRef(title)
	if !ok || !strings.EqualFold(linkRef.String(), ref.String()) {
		return title, nil
	}
	if rest == "" {
		return "", fmt.Errorf("title %q: empty after dropping the leading link to %s", title, ref)
	}
	return rest, nil
}

// applyPrompt writes the prompt in gives onto r, or drops it.
func applyPrompt(r *record.Record, in ItemUpsertInput) error {
	switch {
	case in.null.prompt:
		if _, err := r.DropPrompt(); err != nil {
			return err
		}
	case in.Prompt != nil:
		if in.Prompt.To == "" || strings.TrimSpace(in.Prompt.Text) == "" {
			return errors.New("a prompt needs to and text")
		}
		return r.SetPrompt(in.Prompt.To, in.Prompt.Text)
	}
	return nil
}

// checkTier refuses a tier outside the skill's tier table.
func checkTier(tier *string) error {
	if tier == nil || *tier == "" {
		return nil
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return err
	}
	if !slices.Contains(tiers, *tier) {
		return fmt.Errorf("unknown tier %q: want one of %s", *tier, strings.Join(tiers, ", "))
	}
	return nil
}

// setNotes replaces the free notes of r, its body but the prompt block, which stays at the end.
func setNotes(r *record.Record, notes string) error {
	p, err := r.Prompt()
	if err != nil {
		return err
	}
	text := strings.TrimRight(notes, "\n") + "\n"
	if p != nil {
		text += "\n" + r.Body[p.Start:p.End]
	}
	r.Body = text
	return nil
}

// setRun gives r the ▶ link it needs when it has none and is open: every open record has an
// action (ADR 0022), a prompt's or, with none, a discussion's. A link is kept once made, a
// finished record's too (history), and one made before Obsidian's surface was turned off; with no
// command id (shellCommandID), or no vault name, none is made.
func (d Deps) setRun(r *record.Record, cmdID, date string) {
	if r.Run == "" && r.Open() && cmdID != "" && d.Config.Vault.Name != "" {
		r.Run = note.RunURL(d.Config.Vault.Name, cmdID, date, r.ID)
	}
}

// backfillRun gives every open record of tx with no ▶ link one (setRun), and reports how many
// it changed: the records written before every open record had an action. It leaves those of the projects skips has.
func (d Deps) backfillRun(tx *record.Tx, cmdID, date string, skips func(repo string) bool) (int, error) {
	// A record that does not read is skipped: refresh warns of it already.
	recs, _ := tx.List(func(r *record.Record) bool { return r.Open() && r.Run == "" && !skips(r.Repo) })
	n := 0
	for _, r := range recs {
		if d.setRun(r, cmdID, date); r.Run == "" {
			continue
		}
		if err := tx.Update(r); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// backfillPhase stores the phase of every record of tx that waits with none though its summary says
// one (record.OwesPhase), and reports how many it changed. Until then its worker's next report is
// not read, and nothing else is sure to write the record. It leaves those of the projects skips has.
func backfillPhase(tx *record.Tx, skips func(repo string) bool) (int, error) {
	// A record that does not read is skipped: refresh warns of it already.
	recs, _ := tx.List(func(r *record.Record) bool { return r.OwesPhase() && !skips(r.Repo) })
	for n, r := range recs {
		if err := tx.Update(r); err != nil { // the write settles the phase
			return n, err
		}
	}
	return len(recs), nil
}

// noPrompt is the warning for a record that is TODO and routed to a slash command but has no
// prompt: its send would run that command, and with no prompt it only starts a discussion.
func noPrompt(r *record.Record, prompt bool) string {
	if r.State != note.Todo || prompt || !strings.HasPrefix(r.Route, "/") {
		return ""
	}
	return fmt.Sprintf("%s is TODO with route %s and no prompt: starting it cannot send that command", r.ID, r.Route)
}

// ItemTransitionInput is item_transition's input.
type ItemTransitionInput struct {
	Date    string `json:"date,omitempty" jsonschema:"the journal's date, YYYY-MM-DD, which names the commit, a close date and the journal part files into; today (UTC) when absent"`
	Item    string `json:"item" jsonschema:"the record's id"`
	To      string `json:"to" jsonschema:"the state to move it to: TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED; its own state, in any state, rewrites only its summary"`
	Summary string `json:"summary,omitempty" jsonschema:"one line: the PR URL, commit, evidence or reason; needed to wait, to drop, to complete from IN_PROGRESS or WAITING, and to move to its own state; the last one stays when absent. Stored as plain prose, its URLs moved to pr and links. A manual action has none"`
	Part    int    `json:"part,omitempty" jsonschema:"the Part N of the record's project in the journal of date, which gets a line linking the record, [[items/<id>|label]], in the same commit; the Part must exist (part_write writes it); a Part that links the record already is left as it is"`
}

// PartLink is the journal Part a transition linked a record into.
type PartLink struct {
	Repo   string `json:"repo" jsonschema:"the record's project, whose Part it is"`
	Part   int    `json:"part"`
	Linked bool   `json:"linked" jsonschema:"a line was added; false when the Part linked the record already"`
	Line   string `json:"line,omitempty" jsonschema:"the line added"`
}

// ItemTransitionOutput is item_transition's result.
type ItemTransitionOutput struct {
	RecordWritten
	From string     `json:"from" jsonschema:"the state it left"`
	To   string     `json:"to" jsonschema:"the state it is in"`
	Item RecordView `json:"item"`
	Part *PartLink  `json:"part,omitempty" jsonschema:"the Part it was linked into, absent without part"`
}

// itemTransition moves a record through spec §4.3, or ticks a manual action.
func (d Deps) itemTransition(ctx context.Context, in ItemTransitionInput) (ItemTransitionOutput, error) {
	to, err := note.ParseState(in.To)
	if err != nil {
		return ItemTransitionOutput{}, err
	}
	date, err := d.dayOf(in.Date)
	if err != nil {
		return ItemTransitionOutput{}, err
	}
	summary := strings.TrimSpace(in.Summary)
	if strings.ContainsAny(summary, "\r\n") {
		return ItemTransitionOutput{}, fmt.Errorf("%s: summary %q: want one line", in.Item, summary)
	}
	if in.Part < 0 {
		return ItemTransitionOutput{}, fmt.Errorf("part %d: want 1 or more", in.Part)
	}
	s := d.records()
	var out ItemTransitionOutput
	res, err := s.Mutate(ctx, date, "item_transition", func(tx *record.Tx) (string, error) {
		out = ItemTransitionOutput{}
		r, err := getRecord(tx, in.Item)
		if err != nil {
			return "", err
		}
		from := r.State
		if r.Done {
			from = note.Done
		}
		out.From, out.To = from.String(), to.String()
		if err := transition(r, to, summary, in.Part != 0, date); err != nil {
			return "", fmt.Errorf("%s: %w", r.ID, err)
		}
		if err := tx.Update(r); err != nil {
			return "", err
		}
		headline := r.ID + " " + from.String() + " to " + to.String()
		if summary != "" {
			headline += ": " + summary
		}
		if in.Part != 0 {
			if out.Part, err = d.linkIntoPart(tx, r, date, in.Part); err != nil {
				return "", err
			}
			headline += ", into Part " + strconv.Itoa(in.Part)
		}
		out.Item, err = recordView(r)
		return headline, err
	})
	if err != nil {
		return ItemTransitionOutput{}, err
	}
	out.RecordWritten = recordWritten(s.Path(in.Item), res)
	return out, nil
}

// transition moves r to state to with summary (spec §4.3). A move that closes it sets its
// closed date and takes it out of Next; a manual action can only be ticked, with no summary.
// filing is a move whose Part links the record: a DONE or DROPPED record moved to its own state
// then needs no summary, as it has nothing to rewrite.
func transition(r *record.Record, to note.State, summary string, filing bool, date string) error {
	if r.Kind == record.KindAction {
		switch {
		case to != note.Done:
			return fmt.Errorf("it is a manual action: it can only be ticked (DONE), not moved to %s", to)
		case summary != "":
			return errors.New("it is a manual action: a checkbox has no summary to write")
		case r.Done:
			return fmt.Errorf("%w: DONE to DONE, a ticked box has no summary to rewrite", note.ErrIllegalTransition)
		}
		r.Tick(date)
		return nil
	}
	from := r.State
	if filing && from == to && (to == note.Done || to == note.Dropped) {
		// A restated finish links the record only: it has nothing to rewrite.
		if summary != "" {
			r.SetSummary(summary)
		}
		if r.Closed == "" {
			r.Closed = date
		}
		r.Next = 0
		return nil
	}
	return r.Move(to, summary, date)
}

// linkIntoPart queues the edit of the journal that appends r's link to Part number of its
// project. A record with no project has no Part to go in.
func (d Deps) linkIntoPart(tx *record.Tx, r *record.Record, date string, number int) (*PartLink, error) {
	if r.Repo == "" {
		return nil, fmt.Errorf("%s has no repo, so it has no project Part to go in: give no part", r.ID)
	}
	link := &PartLink{Repo: r.Repo, Part: number}
	err := tx.Journal(func(n *note.Note, src []byte) ([]byte, error) {
		*link = PartLink{Repo: r.Repo, Part: number}
		if n == nil {
			if today := d.today().Format(time.DateOnly); date != today {
				return nil, noJournalErr(date, today)
			}
			// A freshly opened journal holds no project sections or Parts yet.
			return nil, fmt.Errorf("the journal has no section for %s: part_write needs one", r.Repo)
		}
		p := projectOf(n, r.Repo)
		if p == nil {
			return nil, fmt.Errorf("the journal has no section for %s: part_write needs one", r.Repo)
		}
		pt := partOf(p, number)
		if pt == nil {
			return nil, fmt.Errorf("%s: %w: %s has no Part %d; part_write writes it first", r.ID, ErrNoPart, r.Repo, number)
		}
		body := string(src[pt.Start:pt.End])
		if strings.Contains(body, "[["+record.Dir+"/"+r.ID+"|") || strings.Contains(body, "[["+record.Dir+"/"+r.ID+"]]") {
			return src, nil
		}
		line := "- " + string(r.State.Icon()) + " " + recordLink(r)
		if r.Summary != "" {
			line += " — " + r.Summary
		}
		link.Linked, link.Line = true, line
		return appendLine(src, pt.End, pt.Lists, []byte(line+"\n")), nil
	})
	return link, err
}

// ActionUpsertInput is action_upsert's input.
type ActionUpsertInput struct {
	Date string `json:"date,omitempty" jsonschema:"the journal's date, YYYY-MM-DD, which names the commit and a new record's created date; today (UTC) when absent"`
	ID   string `json:"id" jsonschema:"the manual action's id: lowercase letters, digits and -, unique among the records"`
	Text string `json:"text,omitempty" jsonschema:"what only the user can do, one line; needed to create, unchanged when absent"`
	Repo string `json:"repo,omitempty" jsonschema:"its project, owner/repo; unchanged when absent"`
}

// ActionUpsertOutput is action_upsert's result.
type ActionUpsertOutput struct {
	RecordWritten
	Created bool       `json:"created" jsonschema:"the manual action is new"`
	Action  RecordView `json:"action" jsonschema:"the record, with action true and its done checkbox as it was"`
}

// actionUpsert creates a manual action, a record with a `done` checkbox, or rewords or moves
// one. It never ticks or unticks one: item_transition ticks it, and nothing unticks it (spec §4.4).
func (d Deps) actionUpsert(ctx context.Context, in ActionUpsertInput) (ActionUpsertOutput, error) {
	date, err := d.dayOf(in.Date)
	if err != nil {
		return ActionUpsertOutput{}, err
	}
	if _, err := record.SlugID(in.ID); err != nil {
		return ActionUpsertOutput{}, err
	}
	text := strings.TrimSpace(in.Text)
	if strings.ContainsAny(text, "\r\n") {
		return ActionUpsertOutput{}, fmt.Errorf("text %q: want one line", text)
	}
	if in.Repo != "" && !note.ValidRepo(in.Repo) {
		return ActionUpsertOutput{}, fmt.Errorf("repo %q: want owner/repo", in.Repo)
	}
	s := d.records()
	var out ActionUpsertOutput
	res, err := s.Mutate(ctx, date, "action_upsert", func(tx *record.Tx) (string, error) {
		out = ActionUpsertOutput{}
		r, err := tx.Get(in.ID)
		switch {
		case errors.Is(err, record.ErrNotFound):
			if text == "" {
				return "", errors.New("a new manual action needs its text")
			}
			out.Created = true
			r = &record.Record{ID: in.ID, State: note.Todo, Title: text, Repo: in.Repo, Kind: record.KindAction, Created: date, Checkbox: true}
			err = tx.Create(r)
		case err != nil:
			return "", err
		case r.Kind != record.KindAction:
			return "", fmt.Errorf("%s is a work item, not a manual action: item_upsert writes it", r.ID)
		default:
			if text != "" {
				r.Title = text
			}
			if in.Repo != "" {
				r.Repo = in.Repo
			}
			err = tx.Update(r)
		}
		if err != nil {
			return "", err
		}
		out.Action, err = recordView(r)
		verb := "update "
		if out.Created {
			verb = "create "
		}
		return verb + r.ID, err
	})
	if err != nil {
		return ActionUpsertOutput{}, err
	}
	out.RecordWritten = recordWritten(s.Path(in.ID), res)
	return out, nil
}

// maxNext is how many records Next holds at most (GLOSSARY.md, the skill's layout).
const maxNext = 5

// NextSetInput is next_set's input.
type NextSetInput struct {
	Date string   `json:"date,omitempty" jsonschema:"the journal's date, YYYY-MM-DD, which names the commit; today (UTC) when absent"`
	IDs  []string `json:"ids" jsonschema:"the records to do next, in the order to take them, at most five: they get the ranks 1..n and every other record loses its rank; empty clears Next. A finished record cannot be ranked"`
}

// NextSetOutput is next_set's result.
type NextSetOutput struct {
	RecordWritten
	Next     []RecordView `json:"next" jsonschema:"Next as written, by rank"`
	Cleared  []string     `json:"cleared" jsonschema:"the ids of the records that held a rank and no longer do"`
	Warnings []string     `json:"warnings,omitempty" jsonschema:"one line each: a record in Next that is TODO with a /… route and no prompt, so starting it cannot send that command; or a file of items/ that is no record and was skipped; the write went through"`
}

// nextSet writes the ranks of Next: 1..n on the named records, in order, and none on any other
// record, in one commit.
func (d Deps) nextSet(ctx context.Context, in NextSetInput) (NextSetOutput, error) {
	date, err := d.dayOf(in.Date)
	if err != nil {
		return NextSetOutput{}, err
	}
	if len(in.IDs) > maxNext {
		return NextSetOutput{}, fmt.Errorf("%d records: Next holds at most %d", len(in.IDs), maxNext)
	}
	seen := map[string]bool{}
	for _, id := range in.IDs {
		if seen[id] {
			return NextSetOutput{}, fmt.Errorf("%s is listed twice", id)
		}
		seen[id] = true
	}
	s := d.records()
	var out NextSetOutput
	res, err := s.Mutate(ctx, date, "next_set", func(tx *record.Tx) (string, error) {
		out = NextSetOutput{Next: []RecordView{}, Cleared: []string{}}
		all, lerr := tx.List(nil)
		if lerr != nil {
			out.Warnings = append(out.Warnings, "skipped: "+lerr.Error())
		}
		ranked := make([]*record.Record, len(in.IDs))
		for _, r := range all {
			if i := slices.Index(in.IDs, r.ID); i >= 0 {
				ranked[i] = r
			} else if r.Next != 0 {
				out.Cleared = append(out.Cleared, r.ID)
				r.Next = 0
				if err := tx.Update(r); err != nil {
					return "", err
				}
			}
		}
		for i, id := range in.IDs {
			r := ranked[i]
			if r == nil {
				return "", noRecord(id)
			}
			if closed(r) {
				return "", fmt.Errorf("%s is %s: a finished record cannot be in Next", id, r.State)
			}
			r.Next = i + 1
			if err := tx.Update(r); err != nil {
				return "", err
			}
			v, err := recordView(r)
			if err != nil {
				return "", err
			}
			out.Next = append(out.Next, v)
			if w := noPrompt(r, v.Prompt != nil); w != "" {
				out.Warnings = append(out.Warnings, w)
			}
		}
		slices.Sort(out.Cleared)
		return "Next: " + strings.Join(in.IDs, ", "), nil
	})
	if err != nil {
		return NextSetOutput{}, err
	}
	p := ""
	if len(in.IDs) > 0 {
		p = s.Path(in.IDs[0])
	}
	out.RecordWritten = recordWritten(p, res)
	return out, nil
}
