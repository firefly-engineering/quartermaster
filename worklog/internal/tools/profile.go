package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// ProfileInput is profile's input.
type ProfileInput struct {
	Set string `json:"set,omitempty" jsonschema:"the choice to make: a profile's name, none or off; absent, nothing is written. Only when the developer asks for it"`
}

// ProfileOutput is profile's result.
type ProfileOutput struct {
	Profile   string   `json:"profile" jsonschema:"the choice in force: a profile's name, none (every project ranks alike) or off (bosun starts nothing new)"`
	Projects  []string `json:"projects" jsonschema:"the projects of the profile in force, each owner/repo or <owner>/*; empty for none and off"`
	Choices   []string `json:"choices" jsonschema:"every choice there is: the config's profiles, none and off"`
	Unknown   string   `json:"unknown,omitempty" jsonschema:"the profile Projects.md names that the config does not have, which is read as none"`
	Committed bool     `json:"committed" jsonschema:"a choice made was committed as one jj change"`
	Skipped   string   `json:"skipped,omitempty" jsonschema:"why it was not committed"`
}

// profile reads what the developer chose that bosun works on, in Projects.md, or makes the choice
// in.Set. It is bosun's only way to it, as projectsActive is to the projects switched off.
func (d Deps) profile(ctx context.Context, in ProfileInput) (ProfileOutput, error) {
	if _, err := d.vault(); err != nil {
		return ProfileOutput{}, err
	}
	choices := viewmodel.ProfileOf(d.Config, "").Choices
	if in.Set != "" && !slices.Contains(choices, in.Set) {
		return ProfileOutput{}, fmt.Errorf("profile: %q is no choice: want one of %s", in.Set, strings.Join(choices, ", "))
	}
	chosen, res, err := d.choose(ctx, d.engine(), choice{verb: "profile", read: dashboard.ChosenProfile, set: dashboard.SetProfile,
		page: func(page, _ []byte) ([]byte, bool) {
			return dashboard.PageWithProfile(page, d.profileLine(viewmodel.ProfileOf(d.Config, in.Set)))
		}}, in.Set)
	if err != nil {
		return ProfileOutput{}, err
	}
	p := viewmodel.ProfileOf(d.Config, chosen)
	return ProfileOutput{Profile: p.InForce, Projects: append([]string{}, d.Config.Profile[p.InForce].Projects...),
		Choices: p.Choices, Unknown: p.Unknown, Committed: res.Committed, Skipped: res.Skipped}, nil
}

// choice is a property of Projects.md the developer chooses with a verb.
type choice struct {
	verb string
	read func(projects []byte) (string, error)
	set  func(projects []byte, name string) ([]byte, error)
	page func(page, projects []byte) ([]byte, bool) // Dashboard.md, saying the choice made in projects
}

// choose is what Projects.md names for c or, when set is not "", makes that choice, through e.
func (d Deps) choose(ctx context.Context, e *engine.Engine, c choice, set string) (chosen string, res engine.FilesResult, err error) {
	res, err = e.MutateFiles(ctx, d.today().Format(time.DateOnly), c.verb,
		func(r engine.Reader) (engine.Plan, error) {
			cur, _, err := r.Read(dashboard.ProjectsFile)
			if err != nil {
				return engine.Plan{}, err
			}
			was, unread := c.read(cur)
			if set == "" {
				chosen = was
				return engine.Plan{Headline: "read"}, unread
			}
			chosen = set
			plan := engine.Plan{Headline: set}
			if unread != nil || was != set { // a value that is no text is replaced as any other
				if cur, err = c.set(cur, set); err != nil {
					return engine.Plan{}, err
				}
				plan.Writes = append(plan.Writes, engine.Write{Rel: dashboard.ProjectsFile, Src: cur})
			}
			// Obsidian's page says it at once, and not only from bosun's next pulse on.
			if page, existed, err := r.Read(dashboard.PageFile); err != nil {
				return engine.Plan{}, err
			} else if existed && d.Config.Shows(config.Obsidian) {
				if next, changed := c.page(page, cur); changed {
					plan.Writes = append(plan.Writes, engine.Write{Rel: dashboard.PageFile, Src: next})
				}
			}
			return plan, nil
		})
	if err != nil {
		return "", res, fmt.Errorf("%s: %w", c.verb, err)
	}
	return chosen, res, nil
}

// profileLine is the pulse's line about p.
func (d Deps) profileLine(p viewmodel.Profile) string {
	return dashboard.ProfileLine(p, d.choiceURI(viewmodel.ProfileItem))
}

// choiceURI gives a choice's link, a ▶'s (spec §9.1) that hands `worklog send` its item, "" in a vault
// that can run no ▶.
func (d Deps) choiceURI(item func(choice string) string) func(choice string) string {
	if vault, err := d.vault(); err == nil {
		if run, err := d.ritualRunURL(vault, d.today().Format(time.DateOnly)); err == nil && run != nil {
			return func(choice string) string { return run(item(choice)) }
		}
	}
	return func(string) string { return "" }
}

// clickProfile makes choice for a link of the page, after the checks of every ▶.
func (d Deps) clickProfile(ctx context.Context, vault, date, choice string) (string, error) {
	if err := d.checkChoice(vault, date, choice); err != nil {
		return "", err
	}
	out, err := d.profile(ctx, ProfileInput{Set: choice})
	if err != nil {
		return "", err
	}
	return "bosun's profile: " + viewmodel.ProfileOf(d.Config, out.Profile).String(), nil
}

// checkChoice refuses a link of the page that names another vault, no date or no choice.
func (d Deps) checkChoice(vault, date, choice string) error {
	own, err := d.vault()
	switch {
	case err != nil:
		return err
	case !note.IsDate(date):
		return fmt.Errorf("not a date: %q", date)
	case !send.SameDir(vault, own):
		return fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
	case choice == "":
		return errors.New("no choice named")
	}
	return nil
}
