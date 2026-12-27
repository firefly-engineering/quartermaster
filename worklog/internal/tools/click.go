package tools

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// Clicked is what Click did for one ▶ or dashboard action.
type Clicked struct {
	Text     string // what `worklog send` prints
	Prompted bool   // an unsandboxed session agent was prompted (not a jump, ritual, review or choice)
}

// Click is `worklog send`, what every ▶ and choice of the dashboard runs (spec §9.1): it does what
// clickVerb says item, a record's id with the choice made of it, if any, asks for, and says what it
// did. Any web page can open a ▶'s URI, so each way checks the vault, the date and the id.
func (d Deps) Click(ctx context.Context, vault, date, item string) (Clicked, error) {
	id, choice := record.CutChoice(item)
	r, err := d.records().Get(id) // which reads nothing for what is no id
	if err != nil {
		r = nil
	}
	verb, err := clickVerb(choice, r)
	if err != nil {
		return Clicked{}, err
	}
	switch verb {
	case viewmodel.VerbRitual:
		own, err := d.vault()
		switch {
		case err != nil:
			return Clicked{}, err
		case !note.IsDate(date):
			return Clicked{}, fmt.Errorf("not a date: %q", date)
		case !send.SameDir(vault, own):
			return Clicked{}, fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
		}
		name, _ := r.RitualName()
		opened, err := d.RitualOpen(ctx, date, name)
		if err != nil {
			return Clicked{}, err
		}
		return Clicked{Text: opened.String()}, nil
	case viewmodel.VerbJump:
		out, jumped, err := d.ClickJump(ctx, vault, date, id)
		if err != nil {
			return Clicked{}, err
		}
		if jumped {
			return Clicked{Text: fmt.Sprintf("jumped to %s (%s)", out.Item, out.Pane)}, nil
		}
		// Its pane is gone: the send it otherwise is.
	case viewmodel.VerbSend, viewmodel.VerbDiscuss, viewmodel.VerbReview:
	default:
		out, err := d.Choose(ctx, vault, date, id, choice)
		return Clicked{Text: out}, err
	}
	sent, err := d.Sender().Send(ctx, vault, date, id)
	if err != nil {
		return Clicked{}, err
	}
	return Clicked{Text: sent.String(), Prompted: !sent.Review}, nil
}

// clickVerb is what a click on record r, with choice made of it, does. r is nil when it cannot be
// read, and a send then says what is wrong. The first action of a row of the dashboard's view
// model says the same beforehand.
func clickVerb(choice record.Choice, r *record.Record) (viewmodel.Verb, error) {
	if choice != "" {
		return viewmodel.Verb(choice), nil // Choose refuses one r does not have
	}
	if r == nil {
		return viewmodel.VerbSend, nil
	}
	if _, ok := r.RitualName(); ok {
		return viewmodel.VerbRitual, nil
	}
	if r.JumpsToPane() {
		return viewmodel.VerbJump, nil
	}
	return send.Verb(r)
}
