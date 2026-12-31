package viewmodel

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// ViewID is what the actions of the view filter's row name in place of a record, as ProfileID does.
const ViewID = "the dashboard's view"

// View is the view filter: the profile whose projects alone the dashboard's views show, and what else
// the developer may choose. It is a choice of its own, which bosun never reads: Profile is bosun's.
type View struct {
	InForce string   // one of Choices, none when Unread
	Unread  bool     // Projects.md could not be read for it
	Unknown string   // the profile chosen that the config lacks, read as none; "" when it has it
	Choices []string // the config's profiles, sorted, then none
	Hidden  int      // the rows with a Why it keeps out of the page's sections, all of which Model.Waits has

	projects []string // the profile's
}

// ViewOf is the view filter in force when chosen is what Projects.md names, "" for nothing.
func ViewOf(cfg config.Config, chosen string) View {
	v := View{InForce: chosen, Choices: append(slices.Sorted(maps.Keys(cfg.Profile)), vocab.ProfileNone)}
	if !slices.Contains(v.Choices, chosen) {
		v.InForce, v.Unknown = vocab.ProfileNone, chosen
	}
	v.projects = cfg.Profile[v.InForce].Projects
	return v
}

// Has reports whether the views show the records of project repo, "" for those with none.
func (v View) Has(repo string) bool {
	return v.InForce == vocab.ProfileNone || repo == "" || vocab.InProfile(v.projects, repo)
}

// Moot reports whether there is nothing to say of v: no profile to choose, and none asked for.
func (v View) Moot() bool { return len(v.Choices) == 1 && !v.Unread && v.Unknown == "" }

// String is the filter in force and what it does.
func (v View) String() string {
	switch {
	case v.Unread:
		return "not readable in Projects.md, every project shown"
	case v.Unknown != "":
		return fmt.Sprintf("%s, every project shown: the config has no profile %q", v.InForce, v.Unknown)
	case v.InForce == vocab.ProfileNone:
		return v.InForce + ", every project shown"
	}
	return v.InForce + ", only its projects shown"
}

// Pulse is what the pulse says of v: String, and how much of what waits it hides.
func (v View) Pulse() string {
	if v.Hidden == 0 {
		return v.String()
	}
	return fmt.Sprintf("%s, %d waiting rows hidden", v, v.Hidden)
}

// Row is the filter as a row that offers each choice, as Profile.Row is bosun's profile.
func (v View) Row() Row {
	r := Row{ID: ViewID, Title: "whose records the views show", Summary: "In force: " + v.String()}
	for _, c := range v.Choices {
		r.Actions = append(r.Actions, Action{Verb: VerbView, ID: ViewID, Label: c})
	}
	return r
}

// viewItem is to the view filter what profileItem is to the profile.
const viewItem = "view_"

// ViewItem is what `worklog send` is handed to have the views show choice.
func ViewItem(choice string) string { return viewItem + choice }

// CutView is the view that item chooses, ok false when it chooses none.
func CutView(item string) (choice string, ok bool) { return strings.CutPrefix(item, viewItem) }
