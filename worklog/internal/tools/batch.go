package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// BatchUpsertInput is batch_upsert's input: a batch whole, so a call states what it is, never
// what changes.
type BatchUpsertInput struct {
	Date    string   `json:"date,omitempty" jsonschema:"the journal's date, YYYY-MM-DD, which names the commit and a new record's created date; today (UTC) when absent"`
	ID      string   `json:"id" jsonschema:"the batch's id: lowercase letters, digits and -, a slug; it names the batch's checkout and branch too"`
	Repo    string   `json:"repo" jsonschema:"the project the batch runs in, owner/repo: every member's"`
	Title   string   `json:"title" jsonschema:"one line"`
	Tier    string   `json:"tier,omitempty" jsonschema:"the class of its work, from the worklog skill's tier table; picks the harness it runs on; none when absent"`
	Prompt  string   `json:"prompt" jsonschema:"the self-contained prompt its agent gets, as: /mass-implement owner/repo #1 #2"`
	Members []string `json:"members" jsonschema:"the ids of the issue records it runs, all of them: each gets batch set to id, and a record that was a member and is not listed loses it"`
}

// BatchUpsertOutput is batch_upsert's result.
type BatchUpsertOutput struct {
	RecordWritten
	Created bool         `json:"created" jsonschema:"the batch is new"`
	Record  RecordView   `json:"record"`
	Members []RecordView `json:"members" jsonschema:"the members as written, in the order given"`
}

// batchUpsert writes a batch record and the `batch` key of its members in one mutation (ADR
// 0023). It moves no state: task_dispatch claims the batch and its members.
func (d Deps) batchUpsert(ctx context.Context, in BatchUpsertInput) (BatchUpsertOutput, error) {
	date, err := d.dayOf(in.Date)
	if err != nil {
		return BatchUpsertOutput{}, err
	}
	if _, err := record.SlugID(in.ID); err != nil {
		return BatchUpsertOutput{}, err
	}
	title := strings.TrimSpace(in.Title)
	switch {
	case !note.ValidRepo(in.Repo):
		return BatchUpsertOutput{}, fmt.Errorf("repo %q: want owner/repo", in.Repo)
	case title == "" || strings.ContainsAny(title, "\r\n"):
		return BatchUpsertOutput{}, fmt.Errorf("title %q: want one line", title)
	case strings.TrimSpace(in.Prompt) == "":
		return BatchUpsertOutput{}, errors.New("a batch needs a prompt")
	case len(in.Members) == 0:
		return BatchUpsertOutput{}, errors.New("a batch needs members")
	}
	for i, id := range in.Members {
		if slices.Contains(in.Members[:i], id) {
			return BatchUpsertOutput{}, fmt.Errorf("%s is listed twice", id)
		}
	}
	if err := checkTier(&in.Tier); err != nil {
		return BatchUpsertOutput{}, err
	}
	vault, err := d.vault()
	if err != nil {
		return BatchUpsertOutput{}, err
	}
	cmdID, err := d.shellCommandID(vault)
	if err != nil {
		return BatchUpsertOutput{}, err
	}
	s := d.records()
	var out BatchUpsertOutput
	res, err := s.Mutate(ctx, date, "batch_upsert", func(tx *record.Tx) (string, error) {
		out = BatchUpsertOutput{}
		verb := "update "
		b, err := tx.Get(in.ID)
		switch {
		case errors.Is(err, record.ErrNotFound):
			out.Created, verb = true, "create "
			b = &record.Record{ID: in.ID, State: note.Todo, Kind: record.KindBatch, Created: date}
			if err := tx.Create(b); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case b.Kind != record.KindBatch:
			return "", fmt.Errorf("%s is of kind %s, not a batch", b.ID, b.Kind)
		default:
			// A running or finished batch is what its agent was told: it does not change.
			if err := b.CheckClaim(); err != nil {
				return "", err
			}
			if err := dropMembers(tx, in); err != nil {
				return "", err
			}
		}
		b.Title, b.Repo, b.Tier = title, in.Repo, in.Tier
		if err := b.SetPrompt(in.Repo, in.Prompt); err != nil {
			return "", err
		}
		d.setRun(b, cmdID, date)
		if err := tx.Update(b); err != nil {
			return "", err
		}
		for _, id := range in.Members {
			m, err := getRecord(tx, id)
			if err != nil {
				return "", err
			}
			if err := joinable(tx, b, m); err != nil {
				return "", err
			}
			m.Batch = b.ID
			if err := tx.Update(m); err != nil {
				return "", err
			}
			v, err := recordView(m)
			if err != nil {
				return "", err
			}
			out.Members = append(out.Members, v)
		}
		out.Record, err = recordView(b)
		return verb + b.ID + ": " + strings.Join(in.Members, ", "), err
	})
	if err != nil {
		return BatchUpsertOutput{}, err
	}
	out.RecordWritten = recordWritten(s.Path(in.ID), res)
	return out, nil
}

// dropMembers clears `batch` on the members of the batch that in no longer lists.
func dropMembers(tx *record.Tx, in BatchUpsertInput) error {
	old, err := tx.List(record.InBatch(in.ID))
	if err != nil {
		return fmt.Errorf("the members of %s: %w", in.ID, err)
	}
	for _, m := range old {
		if slices.Contains(in.Members, m.ID) {
			continue
		}
		m.Batch = ""
		if err := tx.Update(m); err != nil {
			return err
		}
	}
	return nil
}

// joinable reports why m cannot be a member of the batch b, nil when it can: it is an issue of
// b's project, free for b to claim, and in no other batch that is still open.
func joinable(tx *record.Tx, b, m *record.Record) error {
	switch {
	case m.Kind != record.KindIssue && m.Kind != "" || m.Ref == (tracker.Ref{}):
		return fmt.Errorf("%s is no issue's record: a batch runs issues", m.ID)
	case !strings.EqualFold(m.Repo, b.Repo):
		return fmt.Errorf("%s is in the project %q, and %s runs in %s", m.ID, m.Repo, b.ID, b.Repo)
	}
	// CheckMember trusts the members a batch dispatched before has; one that joins it now is new.
	if m.Batch != b.ID && m.Claimed() {
		return fmt.Errorf("%s is %s, so it cannot join %s: %w", m.ID, m.State, b.ID, record.ErrClaimed)
	}
	if m.Batch != "" && m.Batch != b.ID {
		other, err := tx.Get(m.Batch)
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			return err
		}
		if err == nil && other.Open() {
			return fmt.Errorf("%s is in the batch %s, which is %s", m.ID, other.ID, other.State)
		}
	}
	return b.CheckMember(m)
}
