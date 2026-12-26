// Package record is the worklog's store of work items: one note per item, `items/<id>.md` in
// the vault, its state and everything a view shows in YAML frontmatter, its `qm-prompt` block
// and free notes in the body (ADR 0021, spec §4a). Reading is direct; every write goes through
// the engine as one mutation, which may include the day's journal.
package record

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// The frontmatter keys of a record, in the order a new record writes them.
const (
	KeyState      = "state"
	KeyKind       = "kind"
	KeyTitle      = "title"
	KeyRepo       = "repo"
	KeyRef        = "ref"
	KeyBatch      = "batch"
	KeyTier       = "tier"
	KeyRoute      = "route"
	KeyLabels     = "labels"
	KeySummary    = "summary"
	KeyPR         = "pr"
	KeyLinks      = "links"
	KeyNext       = "next"
	KeyRun        = "run"
	KeyPane       = "pane"
	KeyOldPanes   = "old_panes"
	KeyWS         = "ws"
	KeyModel      = "model"
	KeyHarness    = "harness"
	KeySession    = "session"
	KeyAccount    = "account"
	KeyReport     = "report"
	KeyPhase      = "phase"
	KeyStage      = "stage"
	KeyRework     = "rework"
	KeySpareWS    = "spare_ws"
	KeyRound      = "review_round"
	KeyRecs       = "recommendations"
	KeyEarlier    = "earlier_recommendations"
	KeyDecisions  = "decisions"
	KeyGate       = "gate"
	KeyStopped    = "reviewer_stopped"
	KeyBranch     = "branches"
	KeyForced     = "forced"
	KeyFollow     = "followups"
	KeyBlocked    = "blocked"
	KeyUnattended = "unattended"
	KeyLeftTriage = vocab.KeyLeftTriage
	KeyAcked      = vocab.KeyAcked
	KeySince      = "waiting_since"
	KeyCreated    = "created"
	KeyClosed     = "closed"
	KeyChanged    = "changed"
	KeyReopen     = "reopened"
	KeyDone       = "done"
)

// AwaitsPublisher reports whether r's reported changes wait on the publisher: awaiting
// publication, or a reviewer's recommendations.
func (r *Record) AwaitsPublisher() bool {
	return r.Phase == PhaseAwaiting || r.Phase == PhaseReview
}

// Kind is what a record is, the `kind` property a view filters on (ADR 0021).
type Kind = vocab.Kind

// The kinds a record has, [vocab]'s.
const (
	KindIssue    = vocab.KindIssue
	KindBatch    = vocab.KindBatch
	KindDecision = vocab.KindDecision
	KindTriage   = vocab.KindTriage
	KindAction   = vocab.KindAction
	KindRitual   = vocab.KindRitual
	KindEvent    = vocab.KindEvent
	KindSend     = vocab.KindSend
)

// Record is one work item. Its fields are its frontmatter's known keys; every other key, its
// order and its comments are kept by Bytes as they were read (the developer adds properties in
// Obsidian). A Record is a value to edit and hand back to a write: it holds no file.
type Record struct {
	ID string // the file name without `.md`; set by Parse, Get and Create

	State   note.State  // required
	Kind    Kind        // what the record is; Create defaults it to KindIssue for a record with a ref
	Title   string      //
	Repo    string      // owner/repo the work is in
	Ref     tracker.Ref // the issue, zero for a record with none
	Batch   string      // the id of the batch the issue is a member of, "" for none (ADR 0023)
	Tier    string
	Route   string
	Labels  []string
	Summary string // plain prose: SetSummary writes it
	PR      string // the PR's URL or `owner/repo#N`, as written
	// Links are the other URLs the summary linked, in the order they appeared.
	Links []string
	Next  int    // the rank in *Next*; 0 is not ranked
	Run   string // the ▶ URL
	Pane  string // the dispatch marker: the pane last sent to; SetPane changes it
	// OldPanes are the panes of triage agents the record no longer uses, whose tabs refresh has
	// yet to close (ADR 0027).
	OldPanes []string
	WS       string // the dispatch marker: a fresh dispatch's workspace
	Model    string // the model the record's worker runs on, by its config name (ADR 0024); "" before a send
	Harness  string // the harness it runs through, by its config name
	// Session is the id of the claude session of a fresh dispatch's worker, which a later dispatch
	// on the same channel and checkout resumes (spec §9.2); "" for a harness of another kind,
	// antigravity too.
	Session string
	// Account is the account that session was started on, "" for none. An antigravity worker has one
	// and no Session: it marks that the checkout has a conversation to continue.
	Account string
	// Report is the hex SHA-256 of the last report file refresh applied from a sandboxed worker
	// (ADR 0025), so the same file is not applied twice.
	Report string
	// Phase is how far the run has got, "" for none. The run package writes it (ADR 0028).
	Phase Phase
	// Stage is which agent's turn the run is at, "" for none. The run package writes it, as it
	// does Phase (ADR 0029).
	Stage Stage
	// Rework is the run's rework (ADR 0029), or the settled one of a run before it, nil for none.
	// The run package writes it.
	Rework *publish.Rework
	// SpareWS is the run's other checkout beside WS, the one a rework left unused, which refresh
	// removes once the run is published or the record finished. A claim keeps it.
	SpareWS string
	// ReviewRound is how many reviewers the run has been given, 0 for none: what caps the loop of
	// review and respond. Recommendations are those of every round of this run, with what was done with each. The run
	// package writes both.
	ReviewRound     int
	Recommendations []publish.ReviewItem
	// Earlier are the recommendations of the record's runs before this one, oldest first and at
	// most maxEarlier: a claim moves them here. The PR's body lists them, and nothing else reads
	// them, so they count in no loop.
	Earlier []publish.ReviewItem
	// Decisions are those the run put to a model (ADR 0030), in the order asked. The run package
	// writes them.
	Decisions []publish.Decision
	// Gate is the gate that refused a run in PhaseRefused, and ReviewerStopped why its reviewer
	// stopped with no recommendations when that is the refusal; no other phase has either.
	Gate            string
	ReviewerStopped string
	// Branches are the branches the publisher pushed for the record's run, bottom of the stack
	// first: a later report of the run may update them, and no one else's (spec §9.2).
	Branches []string
	// Forced are the publisher gates passed by `--force` on the run's last publish, in gate order;
	// cleared when a later publish passes every gate or when the record closes (spec §9.2).
	Forced []string
	// Followups are the issues a sandboxed worker's reports suggested beside its ticket, as
	// the publisher filed them or has yet to (spec §9.2).
	Followups []Followup
	// Blocked is set by refresh while the agent in Pane waits at a prompt.
	Blocked bool
	// Unattended records that the agent in Pane was started unattended (task_dispatch with
	// unattended: true, or a sandboxed run's rework, review or respond stage).
	Unattended bool
	// LeftTriage records that refresh closed this `triage` record because its issue left triage,
	// so refresh reopens it when the issue needs triage again (spec §4.5).
	LeftTriage bool
	// Acked records that refresh has read a reply to this `send` record (spec §4.5).
	Acked bool
	// WaitingSince is when the record started to wait on the developer (see settle), "" while it
	// does not.
	WaitingSince string
	Created      string // YYYY-MM-DD
	Closed       string // YYYY-MM-DD
	// Changed is the last day, YYYY-MM-DD, a write changed the record while it was open, one of
	// housekeeping keys alone aside (housekeepingOnly): put stamps it. "" for a record no such write has changed since it was
	// created TODO.
	Changed string
	// Reopened is the time, RFC 3339, of the reopening on the tracker that bosun last answered by
	// reopening the record, so that one reopening starts the issue once; "" for none.
	Reopened string
	Done     bool // a manual-action record's checkbox; written when true or when the key exists
	// Checkbox is the `done` key's presence, so Done is written even when false. Decode sets it
	// from the key; a new action record sets it. What makes a record an action is its Kind.
	Checkbox bool

	// Body is everything after the frontmatter: the prompt block and free notes. Edit it with
	// SetPrompt and DropPrompt, or splice it by hand.
	Body string

	props []property // properties outside the known keys, set by SetProperty and written after them

	doc *yaml.Node // the frontmatter as read; nil for a record not read from a file
	raw []byte     // the frontmatter's text between the fences, as read
	eol string     // the opening fence's line end
}

// The errors a read wraps.
var (
	ErrNoFrontmatter = errors.New("no frontmatter")
	ErrFrontmatter   = errors.New("bad frontmatter")
)

// Parse reads the record id from src: a leading `---` YAML block and the body after it.
func Parse(id string, src []byte) (*Record, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	open := lineEnd(src, 0)
	if open == 0 || !isFence(src[:open]) {
		return nil, fmt.Errorf("%s: %w: the file must open with `---`", id, ErrNoFrontmatter)
	}
	closeAt, end := -1, 0
	for off := open; off < len(src); off = end {
		end = lineEnd(src, off)
		if isFence(src[off:end]) {
			closeAt = off
			break
		}
	}
	if closeAt < 0 {
		return nil, fmt.Errorf("%s: %w: it opens with `---` and never closes", id, ErrNoFrontmatter)
	}
	r := &Record{ID: id, raw: src[open:closeAt], Body: string(src[end:])}
	r.eol = string(src[len(bytes.TrimRight(src[:open], "\r\n")):open])
	var doc yaml.Node
	if err := yaml.Unmarshal(r.raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", id, ErrFrontmatter, err)
	}
	if len(doc.Content) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	m := doc.Content[0]
	if m.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: %w: want `key: value` lines", id, ErrFrontmatter)
	}
	r.doc = &doc
	if err := r.decode(m); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", id, ErrFrontmatter, err)
	}
	return r, nil
}

func (r *Record) decode(m *yaml.Node) (err error) {
	str := func(key string) string {
		if v := value(m, key); v != nil && v.Kind == yaml.ScalarNode && v.Tag != "!!null" {
			return v.Value
		}
		return ""
	}
	stateName := str(KeyState)
	if r.State, err = note.ParseState(stateName); err != nil {
		return fmt.Errorf("%s: %w", KeyState, err)
	}
	if r.Kind = Kind(str(KeyKind)); r.Kind != "" && !r.Kind.Valid() {
		return fmt.Errorf("%s: %q is not a kind, want one of %v", KeyKind, r.Kind, vocab.Kinds())
	}
	r.Title, r.Repo, r.Tier, r.Route = str(KeyTitle), str(KeyRepo), str(KeyTier), str(KeyRoute)
	r.Summary, r.PR, r.Run, r.Pane, r.WS = str(KeySummary), str(KeyPR), str(KeyRun), str(KeyPane), str(KeyWS)
	r.Model, r.Harness = str(KeyModel), str(KeyHarness)
	r.Session, r.Account = str(KeySession), str(KeyAccount)
	r.Report = str(KeyReport)
	r.Gate, r.ReviewerStopped = str(KeyGate), str(KeyStopped)
	if r.Phase = Phase(str(KeyPhase)); r.Phase != "" && !r.Phase.Valid() {
		return fmt.Errorf("%s: %q is not a phase, want one of %v", KeyPhase, r.Phase, vocab.Phases())
	}
	if r.Stage = Stage(str(KeyStage)); r.Stage != "" && !r.Stage.Valid() {
		return fmt.Errorf("%s: %q is not a stage, want one of %v", KeyStage, r.Stage, vocab.Stages())
	}
	if s := str(KeyRound); s != "" {
		if r.ReviewRound, err = strconv.Atoi(s); err != nil || r.ReviewRound < 0 {
			return fmt.Errorf("%s: %q is not a number of rounds", KeyRound, s)
		}
	}
	r.SpareWS = str(KeySpareWS)
	if v := value(m, KeyRework); v != nil && !isNull(v) {
		if err := v.Decode(&r.Rework); err != nil {
			return fmt.Errorf("%s: want a mapping of the rework", KeyRework)
		}
	}
	if v := value(m, KeyRecs); v != nil && !isNull(v) {
		if err := v.Decode(&r.Recommendations); err != nil {
			return fmt.Errorf("%s: want a list of recommendations", KeyRecs)
		}
	}
	if v := value(m, KeyEarlier); v != nil && !isNull(v) {
		if err := v.Decode(&r.Earlier); err != nil {
			return fmt.Errorf("%s: want a list of recommendations", KeyEarlier)
		}
	}
	if v := value(m, KeyDecisions); v != nil && !isNull(v) {
		if err := v.Decode(&r.Decisions); err != nil {
			return fmt.Errorf("%s: want a list of the run's decisions", KeyDecisions)
		}
	}
	r.Created, r.Closed, r.Batch = str(KeyCreated), str(KeyClosed), str(KeyBatch)
	r.Changed, r.Reopened = str(KeyChanged), str(KeyReopen)
	if s := str(KeyRef); s != "" {
		if r.Ref, err = tracker.ParseRef(s, ""); err != nil {
			return fmt.Errorf("%s: %w", KeyRef, err)
		}
	}
	if s := str(KeyNext); s != "" {
		if r.Next, err = strconv.Atoi(s); err != nil || r.Next < 1 {
			return fmt.Errorf("%s: %q is not a rank, want a positive integer or nothing", KeyNext, s)
		}
	}
	r.WaitingSince = str(KeySince)
	// Anything but true is false: refresh writes these keys, and rewrites them.
	r.Blocked = str(KeyBlocked) == "true"
	r.Unattended = str(KeyUnattended) == "true"
	r.LeftTriage = str(KeyLeftTriage) == "true"
	r.Acked = str(KeyAcked) == "true"
	r.Checkbox = value(m, KeyDone) != nil
	if s := str(KeyDone); s != "" {
		if r.Done, err = strconv.ParseBool(s); err != nil {
			return fmt.Errorf("%s: %q is not true or false", KeyDone, s)
		}
	}
	if r.Labels, err = list(m, KeyLabels); err != nil {
		return err
	}
	if r.OldPanes, err = list(m, KeyOldPanes); err != nil {
		return err
	}
	if r.Links, err = list(m, KeyLinks); err != nil {
		return err
	}
	if r.Branches, err = list(m, KeyBranch); err != nil {
		return err
	}
	if r.Forced, err = list(m, KeyForced); err != nil {
		return err
	}
	if r.Phase == "" {
		r.meantPhase(str(KeyOldPublish))
	}
	has := func(key string) bool { v := value(m, key); return v != nil && !isNull(v) }
	r.meantFlags(has(KeyLeftTriage), has(KeyAcked))
	r.Followups, err = followups(m)
	return err
}

// list reads key, a list of words or one word; nil when absent.
func list(m *yaml.Node, key string) ([]string, error) {
	var out []string
	if v := value(m, key); v != nil {
		switch {
		case v.Kind == yaml.SequenceNode:
			for _, c := range v.Content {
				if c.Kind != yaml.ScalarNode {
					return nil, fmt.Errorf("%s: want a list of words", key)
				}
				out = append(out, c.Value)
			}
		case v.Kind == yaml.ScalarNode && v.Tag != "!!null":
			out = []string{v.Value}
		}
	}
	return out, nil
}

// Bytes is the record's file: the frontmatter, then Body. A record read from a file whose
// fields are as read comes back byte for byte; otherwise only the keys that changed are
// rewritten, in place, and unknown keys, their order and their comments stay. A new record
// writes its keys in the order of the Key constants, leaving out the empty ones.
func (r *Record) Bytes() ([]byte, error) {
	if r.State < note.Todo || r.State > note.Dropped {
		return nil, fmt.Errorf("%s: %w: state %s", r.ID, ErrFrontmatter, r.State)
	}
	if r.Kind != "" && !r.Kind.Valid() {
		return nil, fmt.Errorf("%s: %w: kind %q, want one of %v", r.ID, ErrFrontmatter, r.Kind, vocab.Kinds())
	}
	if r.Phase != "" && !r.Phase.Valid() {
		return nil, fmt.Errorf("%s: %w: phase %q, want one of %v", r.ID, ErrFrontmatter, r.Phase, vocab.Phases())
	}
	if r.Stage != "" && !r.Stage.Valid() {
		return nil, fmt.Errorf("%s: %w: stage %q, want one of %v", r.ID, ErrFrontmatter, r.Stage, vocab.Stages())
	}
	if r.Next < 0 {
		return nil, fmt.Errorf("%s: next %d: want a positive rank or 0", r.ID, r.Next)
	}
	for _, l := range r.Labels {
		if l == "" {
			return nil, fmt.Errorf("%s: empty label", r.ID)
		}
	}
	doc, fresh := r.doc, r.doc == nil
	if fresh {
		doc = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	m := doc.Content[0]
	changed := false
	set := func(c bool) { changed = changed || c }
	set(setStr(m, KeyState, r.State.String(), false))
	set(setStr(m, KeyKind, string(r.Kind), false))
	set(setStr(m, KeyTitle, r.Title, false))
	set(setStr(m, KeyRepo, r.Repo, false))
	ref := ""
	if r.Ref != (tracker.Ref{}) {
		ref = r.Ref.String()
	}
	set(setStr(m, KeyRef, ref, false))
	set(setStr(m, KeyBatch, r.Batch, false))
	set(setStr(m, KeyTier, r.Tier, false))
	set(setStr(m, KeyRoute, r.Route, false))
	set(setList(m, KeyLabels, r.Labels))
	set(setStr(m, KeySummary, r.Summary, false))
	set(setStr(m, KeyPR, r.PR, false))
	set(setList(m, KeyLinks, r.Links))
	set(setNext(m, r.Next))
	set(setStr(m, KeyRun, r.Run, false))
	set(setStr(m, KeyPane, r.Pane, false))
	set(setList(m, KeyOldPanes, r.OldPanes))
	set(setStr(m, KeyWS, r.WS, false))
	set(setStr(m, KeyModel, r.Model, false))
	set(setStr(m, KeyHarness, r.Harness, false))
	set(setStr(m, KeySession, r.Session, false))
	set(setStr(m, KeyAccount, r.Account, false))
	set(setStr(m, KeyReport, r.Report, false))
	set(setStr(m, KeyPhase, string(r.Phase), false))
	set(setStr(m, KeyOldPublish, "", false))
	set(setStr(m, KeyStage, string(r.Stage), false))
	set(setInt(m, KeyRound, r.ReviewRound))
	set(setRework(m, r.Rework))
	set(setStr(m, KeySpareWS, r.SpareWS, false))
	set(setItems(m, KeyRecs, r.Recommendations))
	set(setItems(m, KeyEarlier, r.Earlier))
	set(setItems(m, KeyDecisions, r.Decisions))
	set(setStr(m, KeyGate, r.Gate, false))
	set(setStr(m, KeyStopped, r.ReviewerStopped, false))
	set(setList(m, KeyBranch, r.Branches))
	set(setList(m, KeyForced, r.Forced))
	set(setFollowups(m, r.Followups))
	set(setBool(m, KeyBlocked, r.Blocked))
	set(setBool(m, KeyUnattended, r.Unattended))
	set(setFlag(m, KeyLeftTriage, r.LeftTriage, r.oldLeftTriage()))
	set(setFlag(m, KeyAcked, r.Acked, r.oldAcked()))
	set(setStr(m, KeySince, r.WaitingSince, false))
	set(setStr(m, KeyCreated, r.Created, true))
	set(setStr(m, KeyClosed, r.Closed, true))
	set(setStr(m, KeyChanged, r.Changed, true))
	set(setStr(m, KeyReopen, r.Reopened, false))
	set(setDone(m, r.Done, r.Checkbox))
	for _, p := range r.props {
		set(setStr(m, p.key, p.val, false))
	}

	var out bytes.Buffer
	eol := r.eol
	if eol == "" {
		eol = "\n"
	}
	out.WriteString("---" + eol)
	if !fresh && !changed {
		out.Write(r.raw)
	} else {
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(doc); err != nil {
			return nil, fmt.Errorf("%s: %w: %w", r.ID, ErrFrontmatter, err)
		}
		if err := enc.Close(); err != nil {
			return nil, fmt.Errorf("%s: %w: %w", r.ID, ErrFrontmatter, err)
		}
		text := buf.Bytes()
		if eol != "\n" {
			text = bytes.ReplaceAll(text, []byte("\n"), []byte(eol))
		}
		out.Write(text)
		// The doc now reads as the fields do: a second call must write what this one did, not
		// the text the record was read with.
		r.raw = bytes.Clone(text)
	}
	out.WriteString("---" + eol)
	out.WriteString(r.Body)
	return out.Bytes(), nil
}

// SetPane makes pane the record's, "" for none. The pane it replaces joins OldPanes when it was
// a triage agent's: of a record of kind triage with no ws. So a caller that changes the kind or
// the ws of a record calls it first. The new pane leaves OldPanes.
func (r *Record) SetPane(pane string) {
	if r.Kind == KindTriage && r.WS == "" && r.Pane != "" && !slices.Contains(r.OldPanes, r.Pane) {
		r.OldPanes = append(r.OldPanes, r.Pane)
	}
	if pane != r.Pane {
		r.Blocked = false
	}
	r.Pane = pane
	r.DropOldPane(pane)
}

// DropOldPane takes pane out of OldPanes.
func (r *Record) DropOldPane(pane string) {
	r.OldPanes = slices.DeleteFunc(r.OldPanes, func(p string) bool { return p == pane })
}

// property is a key outside the schema, written as a string.
type property struct{ key, val string }

// SetProperty sets key, a property outside the record's known keys, to the string val: a write
// puts it after the known keys of a new record, or in place when the file has it, and keeps
// every other unknown key as it was. An empty val removes it. The migration writes `was` this
// way, the id a record had in the old note. A known key is refused: its field sets it.
func (r *Record) SetProperty(key, val string) error {
	switch key {
	case KeyState, KeyKind, KeyTitle, KeyRepo, KeyRef, KeyBatch, KeyTier, KeyRoute, KeyLabels, KeySummary, KeyPR, KeyLinks,
		KeyNext, KeyRun, KeyPane, KeyOldPanes, KeyWS, KeyModel, KeyHarness, KeySession, KeyAccount, KeyReport, KeyPhase, KeyStage, KeyRework, KeySpareWS, KeyRound, KeyRecs, KeyEarlier, KeyDecisions, KeyOldPublish, KeyGate, KeyStopped, KeyBranch, KeyForced, KeyFollow, KeyBlocked, KeyUnattended, KeyLeftTriage, KeyAcked, KeySince, KeyCreated, KeyClosed, KeyChanged, KeyReopen, KeyDone:
		return fmt.Errorf("%s: %q is a known key: set the record's field", r.ID, key)
	case "":
		return fmt.Errorf("%s: a property needs a name", r.ID)
	}
	for i := range r.props {
		if r.props[i].key == key {
			r.props[i].val = val
			return nil
		}
	}
	r.props = append(r.props, property{key, val})
	return nil
}

// Prompt is the record's prompt block, nil when the body has none.
func (r *Record) Prompt() (*note.Prompt, error) { return note.FindPrompt([]byte(r.Body), r.ID) }

// SetPrompt writes the prompt block, `to` being a project's owner/repo or a workspace label: it
// replaces the callout the body has, else appends one after the body's text. The rest of the
// body is kept byte for byte.
func (r *Record) SetPrompt(to, text string) error {
	unit, err := note.RenderPrompt(r.ID, note.PromptUnit{To: to, Body: text})
	if err != nil {
		return err
	}
	old, err := r.Prompt()
	if err != nil {
		return err
	}
	body := []byte(r.Body)
	if old != nil {
		r.Body = string(note.Replace(body, old.Span, []byte(unit)))
		return nil
	}
	if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
		body = append(body, '\n')
	}
	if len(bytes.TrimSpace(body)) > 0 {
		body = append(body, '\n')
	}
	r.Body = string(append(body, unit...))
	return nil
}

// DropPrompt removes the prompt block, and reports whether there was one.
func (r *Record) DropPrompt() (bool, error) {
	old, err := r.Prompt()
	if err != nil || old == nil {
		return false, err
	}
	body := note.Remove([]byte(r.Body), old.Span)
	r.Body = string(body)
	return true, nil
}

// Open reports whether the record is not finished, `DONE` or `DROPPED`.
func (r *Record) Open() bool { return !vocab.Terminal(r.State.String()) }

// Claimed reports whether the record claims its issue (vocab.Record.Claimed). It is not whether a
// dispatch may claim the record, which CheckClaim answers.
func (r *Record) Claimed() bool { return r.shared().Claimed() }

// shared is what the predicates the worklog shares with bosun read of r.
func (r *Record) shared() vocab.Record {
	return vocab.Record{State: r.State.String(), Kind: r.Kind, Phase: r.Phase, Done: r.Done}
}

// AgentRunning reports whether r has a fresh dispatch's agent running (vocab.AgentRunning).
func (r *Record) AgentRunning() bool { return vocab.AgentRunning(r.State.String(), r.WS, r.Phase) }

// Clone is a deep copy, for an edit that may be dropped.
func (r *Record) Clone() *Record {
	c := *r
	c.Labels = slices.Clone(r.Labels)
	c.OldPanes = slices.Clone(r.OldPanes)
	c.Links = slices.Clone(r.Links)
	c.Branches = slices.Clone(r.Branches)
	c.Forced = slices.Clone(r.Forced)
	c.Followups = slices.Clone(r.Followups)
	c.Recommendations = slices.Clone(r.Recommendations)
	c.Earlier = slices.Clone(r.Earlier)
	c.Decisions = slices.Clone(r.Decisions)
	if r.Rework != nil {
		rw := *r.Rework
		c.Rework = &rw
	}
	c.props = slices.Clone(r.props)
	if r.doc != nil {
		d := cloneNode(r.doc)
		c.doc = d
	}
	return &c
}

func cloneNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, x := range n.Content {
		c.Content[i] = cloneNode(x)
	}
	return &c
}

// Frontmatter node editing.

// value is the value node of key in mapping m, nil when absent.
func value(m *yaml.Node, key string) *yaml.Node {
	if i := keyIndex(m, key); i >= 0 {
		return m.Content[i+1]
	}
	return nil
}

func keyIndex(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

func remove(m *yaml.Node, i int) { m.Content = slices.Delete(m.Content, i, i+2) }

func appendKey(m *yaml.Node, key string, v *yaml.Node) {
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
}

func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.Tag == "!!null" }

// setScalar makes the key's value the scalar val of tag, keeping the key's place and comments,
// and a quoted style. It reports whether it changed the node. An existing scalar whose text is
// val is left as written: its quoting, and a number's or date's form.
func setScalar(m *yaml.Node, key, val, tag string) bool {
	i := keyIndex(m, key)
	if i < 0 {
		appendKey(m, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: val})
		return true
	}
	v := m.Content[i+1]
	if v.Kind == yaml.ScalarNode && !isNull(v) && v.Value == val {
		return false
	}
	style := yaml.Style(0)
	if v.Kind == yaml.ScalarNode && v.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0 && tag == "!!str" {
		style = v.Style & (yaml.SingleQuotedStyle | yaml.DoubleQuotedStyle)
	}
	*v = yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: val, Style: style,
		HeadComment: v.HeadComment, LineComment: v.LineComment, FootComment: v.FootComment}
	return true
}

// setStr sets a string property; "" removes it, unless it is already empty or null. A date is
// written as a plain YAML date, as Obsidian's date property reads it.
func setStr(m *yaml.Node, key, val string, date bool) bool {
	i := keyIndex(m, key)
	if val == "" {
		if i < 0 || isNull(m.Content[i+1]) || m.Content[i+1].Kind == yaml.ScalarNode && m.Content[i+1].Value == "" {
			return false
		}
		remove(m, i)
		return true
	}
	tag := "!!str"
	if date {
		if _, err := time.Parse(time.DateOnly, val); err == nil {
			tag = "!!timestamp"
		}
	}
	return setScalar(m, key, val, tag)
}

func setNext(m *yaml.Node, n int) bool { return setInt(m, KeyNext, n) }

// setInt writes a positive number, and removes the key for 0.
func setInt(m *yaml.Node, key string, n int) bool {
	i := keyIndex(m, key)
	if n == 0 {
		if i < 0 || isNull(m.Content[i+1]) {
			return false
		}
		remove(m, i)
		return true
	}
	return setScalar(m, key, strconv.Itoa(n), "!!int")
}

// setBool writes `key: true`, and removes the key when false.
func setBool(m *yaml.Node, key string, val bool) bool {
	if val {
		return setScalar(m, key, "true", "!!bool")
	}
	return setStr(m, key, "", false)
}

// setFlag writes a migrated boolean key like setBool, except an explicit `false` already in m is
// kept when the summary still carries the old prefix so re-reading does not infer `true`.
func setFlag(m *yaml.Node, key string, val, oldPrefix bool) bool {
	if !val && oldPrefix && keyIndex(m, key) >= 0 {
		return setScalar(m, key, "false", "!!bool")
	}
	return setBool(m, key, val)
}

// setDone writes the checkbox when true, when the record is a manual action (checkbox) or when
// the key is there.
func setDone(m *yaml.Node, done, checkbox bool) bool {
	if i := keyIndex(m, KeyDone); i < 0 && !done && !checkbox {
		return false
	}
	return setScalar(m, KeyDone, strconv.FormatBool(done), "!!bool")
}

// setList writes key as a list of words, removing it when vals is empty; false when it is so already.
func setList(m *yaml.Node, key string, vals []string) bool {
	i := keyIndex(m, key)
	if len(vals) == 0 {
		if i < 0 || isNull(m.Content[i+1]) || m.Content[i+1].Kind == yaml.SequenceNode && len(m.Content[i+1].Content) == 0 {
			return false
		}
		remove(m, i)
		return true
	}
	if i >= 0 {
		v := m.Content[i+1]
		if v.Kind == yaml.SequenceNode && len(v.Content) == len(vals) {
			same := true
			for k, c := range v.Content {
				same = same && c.Kind == yaml.ScalarNode && c.Value == vals[k]
			}
			if same {
				return false
			}
		}
		if v.Kind == yaml.ScalarNode && len(vals) == 1 && v.Value == vals[0] {
			return false
		}
	}
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, l := range vals {
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: l})
	}
	if i < 0 {
		appendKey(m, key, seq)
		return true
	}
	if old := m.Content[i+1]; old.Kind == yaml.SequenceNode {
		seq.Style = old.Style & yaml.FlowStyle
		seq.HeadComment, seq.LineComment, seq.FootComment = old.HeadComment, old.LineComment, old.FootComment
	}
	m.Content[i+1] = seq
	return true
}

// isFence reports whether line, with its line end, is a frontmatter `---` fence.
func isFence(line []byte) bool {
	return string(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))) == "---"
}

// lineEnd is the offset after the line starting at off, its line end included.
func lineEnd(src []byte, off int) int {
	if i := bytes.IndexByte(src[off:], '\n'); i >= 0 {
		return off + i + 1
	}
	return len(src)
}

// Followup is one issue a sandboxed worker's report suggested (spec §9.2). Its Title is as
// filed, the publisher's text rules applied.
type Followup struct {
	// Key names the report and the follow-up's place in it.
	Key   string `yaml:"key"`
	Repo  string `yaml:"repo"`
	Title string `yaml:"title"`
	URL   string `yaml:"url,omitempty"` // the issue, once filed
	// Body is the issue's, kept until it is filed; "" for one that is never filed.
	Body string `yaml:"body,omitempty"`
	// Pending says the filing, or its link in the record's PR, is still owed.
	Pending bool `yaml:"pending,omitempty"`
}

func followups(m *yaml.Node) ([]Followup, error) {
	v := value(m, KeyFollow)
	if v == nil || isNull(v) {
		return nil, nil
	}
	var out []Followup
	if err := v.Decode(&out); err != nil {
		return nil, fmt.Errorf("%s: want a list of follow-ups", KeyFollow)
	}
	return out, nil
}

// setFollowups writes key followups, removing it when vals is empty; false when it is so already.
func setFollowups(m *yaml.Node, vals []Followup) bool {
	old, err := followups(m)
	return setStructs(m, KeyFollow, vals, err == nil && slices.Equal(old, vals))
}

// setItems writes key, a list of mappings, as setFollowups does.
func setItems[T comparable](m *yaml.Node, key string, vals []T) bool {
	var old []T
	v := value(m, key)
	same := (v == nil || isNull(v) || v.Decode(&old) == nil) && slices.Equal(old, vals)
	return setStructs(m, key, vals, same)
}

// setRework writes rw as a mapping, removing the key for nil. Its text is double-quoted, as
// setStructs writes an agent's.
func setRework(m *yaml.Node, rw *publish.Rework) bool {
	i := keyIndex(m, KeyRework)
	if rw == nil {
		if i < 0 {
			return false
		}
		remove(m, i)
		return true
	}
	if v := value(m, KeyRework); v != nil && !isNull(v) {
		var old publish.Rework
		if v.Decode(&old) == nil && old == *rw {
			return false
		}
	}
	var n yaml.Node
	if err := n.Encode(rw); err != nil {
		return false // a plain struct always encodes
	}
	for k := 1; k < len(n.Content); k += 2 {
		n.Content[k].Style = yaml.DoubleQuotedStyle
	}
	if i < 0 {
		appendKey(m, KeyRework, &n)
	} else {
		m.Content[i+1] = &n
	}
	return true
}

// setStructs writes key as a list of mappings, removing it when vals is empty, and nothing when
// same says it reads so already. Every text is double-quoted: it is an agent's, and yaml's block
// scalars do not take all of it.
func setStructs[T any](m *yaml.Node, key string, vals []T, same bool) bool {
	if same {
		return false
	}
	i := keyIndex(m, key)
	if len(vals) == 0 {
		if i < 0 {
			return false
		}
		remove(m, i)
		return true
	}
	var seq yaml.Node
	if err := seq.Encode(vals); err != nil {
		return false // a slice of plain structs always encodes
	}
	for _, item := range seq.Content {
		for k := 1; k < len(item.Content); k += 2 {
			if item.Content[k].Tag == "!!str" {
				item.Content[k].Style = yaml.DoubleQuotedStyle
			}
		}
	}
	if i < 0 {
		appendKey(m, key, &seq)
	} else {
		m.Content[i+1] = &seq
	}
	return true
}
