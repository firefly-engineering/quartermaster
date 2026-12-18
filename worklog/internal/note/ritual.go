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
}

// ritualSeps are the separators a one-line title may not hold; an action that does is rewritten.
var ritualSeps = strings.NewReplacer(SummarySep, " - ", fieldSep, " - ")

func (u RitualUnit) item() ItemUnit {
	action := strings.Join(strings.Fields(ritualSeps.Replace(u.Action)), " ")
	return ItemUnit{
		ID: RitualID(u.Name), Icon: u.Icon, Summary: u.Summary,
		Title: u.Name + " (" + u.Scope + "): " + action,
	}
}

// RitualItem renders a ritual's list line, `- <icon> <name> (<scope>): <action> — <summary> ^ritual-<name>`.
func (r Renderer) RitualItem(u RitualUnit) ([]byte, error) { return r.Item(u.item()) }

// RitualTitle renders a ritual's title line from its icon on, as a rewrite of an item's Head
// writes it (ItemTitle).
func (r Renderer) RitualTitle(u RitualUnit) ([]byte, error) { return r.ItemTitle(u.item()) }

// RitualsSection renders a `## Rituals` section holding list, its lines, to add to a note that
// lacks one.
func (r Renderer) RitualsSection(list []byte) []byte {
	return []byte("## " + RitualsSection + "\n\n" + string(list))
}
