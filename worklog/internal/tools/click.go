package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// Click is `worklog send`, what every ▶ and choice of the dashboard runs (spec §9.1): it does what
// clickVerb says item, a record's id with the choice made of it, if any, asks for, and says what it
// did. Any web page can open a ▶'s URI, so each way checks the vault, the date and the id.
func (d Deps) Click(ctx context.Context, vault, date, item string) (string, error) {
	id, choice := record.CutChoice(item)
	r, err := d.records().Get(id) // which reads nothing for what is no id
	if err != nil {
		r = nil
	}
	verb, err := clickVerb(id, choice, r)
	if err != nil {
		return "", err
	}
	switch verb {
	case viewmodel.VerbRitual:
		own, err := d.vault()
		switch {
		case err != nil:
			return "", err
		case !note.IsDate(date):
			return "", fmt.Errorf("not a date: %q", date)
		case record.CheckID(id) != nil:
			return "", fmt.Errorf("not a record id: %q", id)
		case !send.SameDir(vault, own):
			return "", fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
		}
		opened, err := d.RitualOpen(ctx, date, strings.TrimPrefix(id, note.RitualPrefix))
		if err != nil {
			return "", err
		}
		return opened.String(), nil
	case viewmodel.VerbJump:
		out, jumped, err := d.ClickJump(ctx, vault, date, id)
		if err != nil {
			return "", err
		}
		if jumped {
			return fmt.Sprintf("jumped to %s (%s)", out.Item, out.Pane), nil
		}
		// Its pane is gone: the send it otherwise is.
	case viewmodel.VerbSend, viewmodel.VerbDiscuss, viewmodel.VerbReview:
	default:
		return d.Choose(ctx, vault, date, id, choice)
	}
	sent, err := d.Sender().Send(ctx, vault, date, id)
	if err != nil {
		return "", err
	}
	return sent.String(), nil
}

// clickVerb is what a click on record id, with choice made of it, does. r is the record, nil when
// it cannot be read: a ritual's action needs none, and a send then says what is wrong. The first
// action of a row of the dashboard's view model says the same beforehand.
func clickVerb(id string, choice record.Choice, r *record.Record) (viewmodel.Verb, error) {
	switch {
	case choice != "":
		return viewmodel.Verb(choice), nil // Choose refuses one r does not have
	case strings.HasPrefix(id, note.RitualPrefix) && (r == nil || r.Kind == record.KindRitual):
		return viewmodel.VerbRitual, nil // the id alone is also that of an issue of a repo named ritual-*
	case r == nil:
		return viewmodel.VerbSend, nil
	case r.JumpsToPane():
		return viewmodel.VerbJump, nil
	}
	return send.Verb(r)
}
