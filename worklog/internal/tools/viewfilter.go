package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// ViewInput is view's input.
type ViewInput struct {
	Set string `json:"set,omitempty" jsonschema:"the choice to make: a profile's name or none; absent, nothing is written. Only when the developer asks for it"`
}

// ViewOutput is view's result.
type ViewOutput struct {
	View      string   `json:"view" jsonschema:"the view filter in force: a profile's name, or none (every project is shown)"`
	Projects  []string `json:"projects" jsonschema:"the projects shown, each owner/repo or <owner>/*, beside the records with no project; empty for none"`
	Choices   []string `json:"choices" jsonschema:"every choice there is: the config's profiles and none"`
	Unknown   string   `json:"unknown,omitempty" jsonschema:"what Projects.md names that is no profile of the config, which is read as none"`
	Committed bool     `json:"committed" jsonschema:"a choice made was committed as one jj change"`
	Skipped   string   `json:"skipped,omitempty" jsonschema:"why it was not committed"`
}

// view reads whose records the developer has the dashboard show, in Projects.md, or makes the choice
// in.Set. It is nothing to bosun, whose choice is profile's.
func (d Deps) view(ctx context.Context, in ViewInput) (ViewOutput, error) {
	if _, err := d.vault(); err != nil {
		return ViewOutput{}, err
	}
	choices := viewmodel.ViewOf(d.Config, "").Choices
	if in.Set != "" && !slices.Contains(choices, in.Set) {
		return ViewOutput{}, fmt.Errorf("view: %q is no choice: want one of %s", in.Set, strings.Join(choices, ", "))
	}
	e := d.engine()
	e.Wrote = nil // a write of Projects.md wakes bosun, which this changes nothing for
	chosen, res, err := d.choose(ctx, e, choice{verb: "view", read: dashboard.ChosenView, set: dashboard.SetView,
		page: func(page, projects []byte) ([]byte, bool) {
			rs, _ := d.records().List(nil) // one that cannot be read is in no view, so it is not hidden
			vin := viewmodel.In{Records: rs, Config: d.Config}
			takeProjects(&vin, projects)
			return dashboard.PageWithView(page, d.viewLine(viewmodel.Of(vin).View))
		}}, in.Set)
	if err != nil {
		return ViewOutput{}, err
	}
	v := viewmodel.ViewOf(d.Config, chosen)
	return ViewOutput{View: v.InForce, Projects: append([]string{}, d.Config.Profile[v.InForce].Projects...),
		Choices: v.Choices, Unknown: v.Unknown, Committed: res.Committed, Skipped: res.Skipped}, nil
}

// viewLine is the pulse's line about v.
func (d Deps) viewLine(v viewmodel.View) string {
	return dashboard.ViewLine(v, d.choiceURI(viewmodel.ViewItem))
}

// clickView makes choice for a link of the page, as clickProfile does.
func (d Deps) clickView(ctx context.Context, vault, date, choice string) (string, error) {
	if err := d.checkChoice(vault, date, choice); err != nil {
		return "", err
	}
	out, err := d.view(ctx, ViewInput{Set: choice})
	if err != nil {
		return "", err
	}
	return "the dashboard's view: " + viewmodel.ViewOf(d.Config, out.View).String(), nil
}
