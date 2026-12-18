package note

import "strings"

// RitualUnit is a ritual's work item in *Rituals* (ADR 0019): its id is RitualID(Name), its title
// the name, its scope and its action as text.
type RitualUnit struct {
	Name    string
	Scope   string // global, harness:<name> or project:<owner/repo>
	Action  string // the action as text, as markdown: an argv in a code span, or the sentence
	Icon    Icon   // its state: ⬜ while due, ✅ once its check passes
	Summary string // why it is due, or that its check passed; "" for none
	Run     bool   // the action is an argv: its title ends with a ▶ button that runs it (RunLabel)
}

// RunLabel is the ▶ label of a ritual whose action is an argv: the button's text after the ▶.
const RunLabel = "run"

// ritualSeps are the separators a one-line title may not hold; an action that does is rewritten.
var ritualSeps = strings.NewReplacer(SummarySep, " - ", fieldSep, " - ")

func (r Renderer) ritualItem(u RitualUnit) (ItemUnit, error) {
	action := strings.Join(strings.Fields(ritualSeps.Replace(u.Action)), " ")
	title := u.Name + " (" + u.Scope + "): " + action
	if u.Run {
		// The button's URI runs `worklog send` on the item, which routes a ritual's id to
		// `worklog ritual`. A vault with no Shell commands id has no button, and no label in
		// italics either: the action is already on the line.
		b, err := r.button(RunLabel, RitualID(u.Name))
		if err != nil {
			return ItemUnit{}, err
		}
		if b != "" {
			title += " " + b
		}
	}
	return ItemUnit{ID: RitualID(u.Name), Icon: u.Icon, Summary: u.Summary, Title: title}, nil
}

// RitualItem renders a ritual's list line, `- <icon> <name> (<scope>): <action> [▶ run](<uri>) — <summary> ^ritual-<name>`,
// the button only for an argv action on a vault with a Shell commands id.
func (r Renderer) RitualItem(u RitualUnit) ([]byte, error) {
	it, err := r.ritualItem(u)
	if err != nil {
		return nil, err
	}
	return r.Item(it)
}

// RitualTitle renders a ritual's title line from its icon on, as a rewrite of an item's Head
// writes it (ItemTitle).
func (r Renderer) RitualTitle(u RitualUnit) ([]byte, error) {
	it, err := r.ritualItem(u)
	if err != nil {
		return nil, err
	}
	return r.ItemTitle(it)
}

// RitualsSection renders a `## Rituals` section holding list, its lines, to add to a note that
// lacks one.
func (r Renderer) RitualsSection(list []byte) []byte {
	return []byte("## " + RitualsSection + "\n\n" + string(list))
}
