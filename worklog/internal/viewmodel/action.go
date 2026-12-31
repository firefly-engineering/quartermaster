package viewmodel

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Verb is what an action does with its record.
type Verb string

// The verbs.
const (
	VerbSend     Verb = "send"                    // its prompt goes to an agent
	VerbDiscuss  Verb = "discuss"                 // it has no prompt: an agent is asked to discuss it
	VerbReview        = Verb(record.ChoiceReview) // a tab reviews its PR, or its run before that is published (record.ToReview)
	VerbJump     Verb = "jump"                    // focus goes to its pane
	VerbRitual   Verb = "ritual"                  // a tab runs the ritual's action
	VerbSendBack      = Verb(record.ChoiceSendBack)
	VerbAnswer   Verb = "answer"  // the triage that asked is told the answer
	VerbProfile  Verb = "profile" // bosun is to work on the choice that is its Label (Profile.Row)
	VerbView     Verb = "view"    // the views are to show the choice that is its Label (View.Row)
)

// Label is v in words.
func (v Verb) Label() string { return record.Choice(v).Label() }

// Item is what `worklog send` is handed to do v with record id: the id, and the choice after it
// when v is to send a run back (record.CutChoice). For any other verb send decides what to do from the
// record as it is by then (spec §9.1).
func (v Verb) Item(id string) string {
	if v == VerbSendBack {
		return id + record.Choice(v).Suffix()
	}
	return id
}

// Action is something the developer can do from a row: a verb and its record.
type Action struct {
	Verb  Verb
	ID    string // the record's, ProfileID or ViewID
	Label string // the verb in words, the route a send takes, or the choice made
}

// NeedsText reports whether the action takes a text of the developer's.
func (a Action) NeedsText() bool { return a.Verb == VerbAnswer }

// Command is the arguments of the `worklog` command line that does a, its write dated date
// (YYYY-MM-DD). vault is the path of the vault a was read from, which `worklog send` checks
// against the configured one. flags carries any --config and --vault overrides, before the first
// positional argument of either `send` or `note`. text is what an action that NeedsText is told,
// one line, and "" for any other.
func (a Action) Command(vault string, flags config.Flags, date, text string) ([]string, error) {
	text = strings.TrimSpace(text)
	switch {
	case !a.NeedsText() && text != "":
		return nil, fmt.Errorf("%s of %s takes no text", a.Verb, a.ID)
	case a.Verb == VerbProfile || a.Verb == VerbView: // each a verb of `worklog note` by its own name
		in, err := json.Marshal(map[string]string{"set": a.Label})
		if err != nil {
			return nil, err
		}
		return flags.Command("note", string(a.Verb), string(in)), nil
	case !a.NeedsText():
		return flags.Command("send", vault, date, a.Verb.Item(a.ID)), nil
	case text == "":
		return nil, errors.New("an answer needs a text")
	case strings.ContainsAny(text, "\r\n"):
		return nil, errors.New("an answer is one line")
	}
	in, err := json.Marshal(map[string]string{
		"date": date, "item": a.ID, "to": note.Waiting.String(), "summary": tracker.TriageAnswerPrefix + " " + text,
	})
	if err != nil {
		return nil, err
	}
	return flags.Command("note", "transition", string(in)), nil
}

// actions are what the developer can do with r, the first being what its ▶ does. They are told
// apart as `worklog send` does at click time (tools.Deps.Click), which a test there checks.
func actions(r *record.Record, rituals []config.Ritual) []Action {
	if !r.Open() {
		return nil
	}
	of := func(v Verb) Action { return Action{Verb: v, ID: r.ID, Label: v.Label()} }
	if name, ok := r.RitualName(); ok {
		// One whose action is a sentence has nothing to run.
		if slices.ContainsFunc(rituals, func(c config.Ritual) bool { return c.Name == name && len(c.Action.Argv) > 0 }) {
			return []Action{of(VerbRitual)}
		}
		return nil
	}
	if choices := r.Choices(); len(choices) > 0 {
		out := make([]Action, len(choices))
		for i, c := range choices {
			out[i] = of(Verb(c))
		}
		return out
	}
	var out []Action
	prompt, err := r.Prompt()
	switch {
	case r.JumpsToPane():
		out = append(out, of(VerbJump))
	case r.Reviewable():
		out = append(out, of(VerbReview))
	case prompt == nil && err == nil:
		out = append(out, of(VerbDiscuss))
	default: // a prompt that does not parse too: the send says what is wrong with it
		send := of(VerbSend)
		if r.Route != "" {
			send.Label = r.Route
		}
		out = append(out, send)
	}
	if answerable(r) {
		out = append(out, of(VerbAnswer))
	}
	return out
}

// answerable reports whether r is a triage that asked, whose answer bosun hands to the next
// (docs/bosun.md, "Once per state"). One with no ref asks which repo its issue is in, which a
// label on the issue answers.
func answerable(r *record.Record) bool {
	return r.Kind == record.KindTriage && r.State == note.Waiting && r.Phase == record.PhaseQuestion && r.Ref != (tracker.Ref{})
}
