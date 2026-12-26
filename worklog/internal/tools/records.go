package tools

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The work-item tools act on records (ADR 0021, spec §4.5): one note per work item,
// `items/<id>.md`, its state and everything a view shows in frontmatter. Each takes the
// vault-wide lock through record.Store.Mutate and commits once, with the day's journal in the
// same commit when it writes it.

// RecordView is a record as the tools return it.
type RecordView struct {
	ID          string        `json:"id" jsonschema:"the record's id, its file name without .md"`
	Path        string        `json:"path" jsonschema:"its file in the vault, items/<id>.md; link it as [[items/<id>|label]]"`
	Link        string        `json:"link" jsonschema:"its wikilink for a journal Part, [[items/<id>|<title or id>]]"`
	State       string        `json:"state" jsonschema:"TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED; any state but TODO claims its issue"`
	Title       string        `json:"title,omitempty"`
	Repo        string        `json:"repo,omitempty" jsonschema:"its project, owner/repo"`
	Ref         string        `json:"ref,omitempty" jsonschema:"the issue it is about, owner/repo#N, <workspace>/<TEAM>-<N> or beadwork:owner/repo/<task>"`
	Batch       string        `json:"batch,omitempty" jsonschema:"the id of the batch it is a member of, whose agent works it"`
	Tier        string        `json:"tier,omitempty"`
	Route       string        `json:"route,omitempty"`
	Labels      []string      `json:"labels,omitempty"`
	Summary     string        `json:"summary,omitempty" jsonschema:"the PR, commit, evidence or reason of its last transition, plain prose: its URLs are pr and links"`
	PR          string        `json:"pr,omitempty"`
	Links       []string      `json:"links,omitempty" jsonschema:"the other URLs its summary linked, in order"`
	Next        int           `json:"next,omitempty" jsonschema:"its rank in Next, 1 first; absent when it is not in Next"`
	Run         string        `json:"run,omitempty" jsonschema:"its ▶ URL; absent without a prompt, or on a vault with no Shell commands id"`
	Kind        string        `json:"kind,omitempty" jsonschema:"what the record is: issue, batch, decision, triage, action, ritual, event or send"`
	Action      bool          `json:"action,omitempty" jsonschema:"a manual action: it has a done checkbox, and only the user ticks it"`
	Done        bool          `json:"done,omitempty" jsonschema:"a manual action's checkbox is ticked"`
	Created     string        `json:"created,omitempty"`
	Closed      string        `json:"closed,omitempty"`
	Reopened    string        `json:"reopened,omitempty" jsonschema:"when its issue was reopened on the tracker, as bosun last answered by reopening it"`
	Prompt      *PromptView   `json:"prompt,omitempty" jsonschema:"its qm-prompt block"`
	Dispatch    *DispatchView `json:"dispatch,omitempty" jsonschema:"its dispatch marker, absent when it has none"`
	Phase       string        `json:"phase,omitempty" jsonschema:"how far its worker's run has got: working, question, stuck, stalled, exited, refused-report, awaiting, review, refused or published; absent with no run"`
	Stage       string        `json:"stage,omitempty" jsonschema:"which agent's turn the run is at: implement, rework, review, respond or publish; absent with no run"`
	Rework      string        `json:"rework,omitempty" jsonschema:"what became of the run's rework: reworked, kept-first or refused, with why; absent with none or while it works"`
	ReviewRound int           `json:"review_round,omitempty" jsonschema:"how many reviewers the run has been given"`
	Branches    []string      `json:"branches,omitempty" jsonschema:"a sandboxed run's branches the publisher pushed, bottom of the stack first"`
}

// RecordWritten is what every record write returns besides the records it changed.
type RecordWritten struct {
	Path      string `json:"path" jsonschema:"the record's file, absolute"`
	Changed   bool   `json:"changed" jsonschema:"false when everything already read so and nothing was written"`
	Committed bool   `json:"committed" jsonschema:"the files were committed as one jj change"`
	Skipped   string `json:"skipped,omitempty" jsonschema:"why the change was not committed"`
}

func recordWritten(path string, res engine.FilesResult) RecordWritten {
	return RecordWritten{Path: path, Changed: res.Changed, Committed: res.Committed, Skipped: res.Skipped}
}

// recordView is r as the tools return it.
func recordView(r *record.Record) (RecordView, error) {
	v := RecordView{
		ID: r.ID, Path: record.Dir + "/" + r.ID + ".md", Link: recordLink(r), State: r.State.String(), Title: r.Title,
		Repo: r.Repo, Ref: refString(r), Batch: r.Batch, Tier: r.Tier, Route: r.Route, Labels: r.Labels, Summary: r.Summary,
		PR: r.PR, Links: r.Links, Next: r.Next, Run: r.Run, Kind: string(r.Kind), Action: r.Kind == record.KindAction, Done: r.Done, Created: r.Created, Closed: r.Closed, Reopened: r.Reopened,
		Phase: string(r.Phase), Stage: string(r.Stage), ReviewRound: r.ReviewRound, Branches: r.Branches,
	}
	if rw := r.Rework; rw != nil && rw.Outcome != "" {
		v.Rework = rw.Outcome
		if rw.Reason != "" {
			v.Rework += ": " + rw.Reason
		}
	}
	if r.Pane != "" || r.WS != "" || r.Model != "" || r.Harness != "" {
		v.Dispatch = &DispatchView{Pane: r.Pane, Ws: r.WS, Model: r.Model, Harness: r.Harness}
	}
	p, err := r.Prompt()
	if err != nil {
		return RecordView{}, fmt.Errorf("%s: %w", r.ID, err)
	}
	if p != nil {
		v.Prompt = &PromptView{To: p.To, Body: p.Body}
	}
	return v, nil
}

func recordViews(rs []*record.Record) ([]RecordView, error) {
	out := make([]RecordView, 0, len(rs))
	for _, r := range rs {
		v, err := recordView(r)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func refString(r *record.Record) string {
	if r.Ref == (tracker.Ref{}) {
		return ""
	}
	return r.Ref.String()
}

// recordLink is the wikilink of r, `[[items/<id>|<label>]]`, the label its title, else its id,
// without the characters a wikilink's alias cannot hold.
func recordLink(r *record.Record) string {
	label := strings.TrimSpace(strings.NewReplacer("|", " ", "[", " ", "]", " ", "\n", " ").Replace(r.Title))
	if label == "" {
		label = r.ID
	}
	return "[[" + record.Dir + "/" + r.ID + "|" + label + "]]"
}

// closed reports whether r is finished: DONE or DROPPED, or a manual action whose box is ticked.
func closed(r *record.Record) bool { return !r.Open() || r.Done }

// records is the store of the configured vault.
func (d Deps) records() *record.Store { return &record.Store{Engine: d.engine(), Now: d.Now} }

// dayOf is date, YYYY-MM-DD, or today (UTC) when it is "".
func (d Deps) dayOf(date string) (string, error) {
	if date == "" {
		return d.today().Format(time.DateOnly), nil
	}
	if !note.IsDate(date) {
		return "", fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	return date, nil
}

// openRecords lists the records that are not finished, ranked ones first, by rank, then by
// repo and id. An unreadable record is skipped and joined into the error, as record.Store.List
// says.
func openRecords(s *record.Store) ([]*record.Record, error) {
	rs, err := s.List(func(r *record.Record) bool { return !closed(r) })
	slices.SortStableFunc(rs, func(a, b *record.Record) int {
		switch {
		case a.Next != 0 && b.Next != 0:
			return a.Next - b.Next
		case a.Next != 0:
			return -1
		case b.Next != 0:
			return 1
		}
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.ID, b.ID))
	})
	return rs, err
}

var errNoRecord = errors.New("no such record")

// noRecord is the error for an id no record has.
func noRecord(id string) error { return fmt.Errorf("%w: %s", errNoRecord, id) }

// getRecord reads record id in tx, wrapping record.ErrNotFound with the id.
func getRecord(tx *record.Tx, id string) (*record.Record, error) {
	r, err := tx.Get(id)
	if errors.Is(err, record.ErrNotFound) {
		return nil, noRecord(id)
	}
	return r, err
}
