package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// claimedByHand is the summary of a claim that gave none.
const claimedByHand = "claimed by hand"

// ClaimInput is claim's input.
type ClaimInput struct {
	Date    string `json:"date,omitempty" jsonschema:"the journal date that names the commit and a new record's created date, YYYY-MM-DD; today (UTC) when absent"`
	Ref     string `json:"ref,omitempty" jsonschema:"the issue to claim, owner/repo#N, a Linear <workspace>/<TEAM>-<N> or a private task beadwork:owner/repo/<task>; its record is created, titled from the tracker, when it has none; give it or item, not both"`
	Item    string `json:"item,omitempty" jsonschema:"the record to claim, by id; give it or ref, not both"`
	Repo    string `json:"repo,omitempty" jsonschema:"the project of a record created for a ref that names none (a Linear issue), owner/repo; a GitHub or beadwork ref's own repo when absent"`
	Summary string `json:"summary,omitempty" jsonschema:"the record's summary once claimed; 'claimed by hand' when absent"`
}

// ClaimOutput is claim's result.
type ClaimOutput struct {
	RecordWritten
	Item    string `json:"item" jsonschema:"the record claimed, now IN_PROGRESS, with no pane and no workspace"`
	Created bool   `json:"created" jsonschema:"the ref had no record, and claim created it"`
	Members int    `json:"members,omitempty" jsonschema:"a batch: how many of its members moved with it"`
}

// claim takes a work item's lock for work started by hand (spec §9.2): the move to IN_PROGRESS a
// dispatch makes, with no pane and no workspace, and the record created first when a ref has none.
func (d Deps) claim(ctx context.Context, in ClaimInput) (ClaimOutput, error) {
	return d.claimWith(ctx, in, d.router())
}

// claimWith is claim reading a new record's title from trk, which tests stand a fake in.
func (d Deps) claimWith(ctx context.Context, in ClaimInput, trk tracker.Tracker) (ClaimOutput, error) {
	if (in.Ref == "") == (in.Item == "") {
		return ClaimOutput{}, errors.New("give ref or item, not both")
	}
	date, err := d.dayOf(in.Date)
	if err != nil {
		return ClaimOutput{}, err
	}
	var ref tracker.Ref
	if in.Item != "" {
		if err := record.CheckID(in.Item); err != nil {
			return ClaimOutput{}, fmt.Errorf("not a record id: %q", in.Item)
		}
	} else if ref, err = note.ParseRef(in.Ref, in.Repo); err != nil {
		return ClaimOutput{}, err
	}
	if _, err := d.vault(); err != nil {
		return ClaimOutput{}, err
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		summary = claimedByHand
	}
	s := d.records()
	// The title is read before the vault's lock, from a read of the records: only a ref with
	// none needs the tracker.
	title := ""
	if in.Item == "" {
		if _, err := s.ByRef(ref); errors.Is(err, record.ErrNotFound) {
			is, err := trk.Issue(ctx, ref)
			if err != nil {
				return ClaimOutput{}, fmt.Errorf("%s has no record, and its title cannot be read: %w", ref, err)
			}
			if title = strings.TrimSpace(is.Title); title == "" {
				return ClaimOutput{}, fmt.Errorf("%s has no title", ref)
			}
		} else if err != nil {
			return ClaimOutput{}, err
		}
	}
	var out ClaimOutput
	var id string
	res, err := s.Mutate(ctx, date, "claim", func(tx *record.Tx) (string, error) {
		out = ClaimOutput{}
		var r *record.Record
		var err error
		if in.Item != "" {
			if r, err = tx.Get(in.Item); errors.Is(err, record.ErrNotFound) {
				return "", fmt.Errorf("no record %s", in.Item)
			}
		} else if r, err = tx.ByRef(ref); errors.Is(err, record.ErrNotFound) {
			if title == "" { // the record vanished between the read and the lock
				return "", fmt.Errorf("%s has no record: claim it again", ref)
			}
			r = &record.Record{State: note.Todo, Kind: record.KindIssue, Created: date, Title: title, Ref: ref, Repo: in.Repo}
			if r.Repo == "" {
				r.Repo = ref.Repo
			}
			if err = tx.Create(r); err == nil {
				out.Created = true
			}
		}
		if err != nil {
			return "", err
		}
		// A finished triage is no claim on its issue (ADR 0027): working it by hand makes the record
		// the issue's.
		if r.Kind == record.KindTriage && r.State == note.Done {
			if err := r.Reopen(record.ByClaim, false); err != nil {
				return "", err
			}
			r.Kind = record.KindIssue
			if err := tx.Update(r); err != nil {
				return "", err
			}
		}
		switch r.Kind {
		case record.KindDecision, record.KindTriage, record.KindAction, record.KindRitual, record.KindEvent:
			return "", fmt.Errorf("%s is a %s, not work to claim", r.ID, r.Kind)
		}
		prev, err := tx.Claim(r.ID, summary, date, func(*record.Record) {})
		if err != nil {
			return "", fmt.Errorf("not claimed: %w", err)
		}
		id, out.Members = r.ID, len(prev)-1
		return "claim " + r.ID, nil
	})
	if err != nil {
		return ClaimOutput{}, err
	}
	out.Item = id
	out.RecordWritten = recordWritten(s.Path(id), res)
	return out, nil
}
