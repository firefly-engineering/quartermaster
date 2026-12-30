package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	var p viewmodel.Profile
	res, err := d.engine().MutateFiles(ctx, d.today().Format(time.DateOnly), "profile",
		func(r engine.Reader) (engine.Plan, error) {
			cur, _, err := r.Read(dashboard.ProjectsFile)
			if err != nil {
				return engine.Plan{}, err
			}
			chosen, unread := dashboard.ChosenProfile(cur)
			if in.Set == "" {
				if unread != nil {
					return engine.Plan{}, unread
				}
				p = viewmodel.ProfileOf(d.Config, chosen)
				return engine.Plan{Headline: "read"}, nil
			}
			p = viewmodel.ProfileOf(d.Config, in.Set)
			plan := engine.Plan{Headline: in.Set}
			if unread != nil || chosen != in.Set { // a value that is no text is replaced as any other
				next, err := dashboard.SetProfile(cur, in.Set)
				if err != nil {
					return engine.Plan{}, err
				}
				plan.Writes = append(plan.Writes, engine.Write{Rel: dashboard.ProjectsFile, Src: next})
			}
			// Obsidian's page says it at once, and not only from bosun's next pulse on.
			if page, existed, err := r.Read(dashboard.PageFile); err != nil {
				return engine.Plan{}, err
			} else if existed && d.Config.Shows(config.Obsidian) {
				if next, changed := dashboard.PageWithProfile(page, d.profileLine(p)); changed {
					plan.Writes = append(plan.Writes, engine.Write{Rel: dashboard.PageFile, Src: next})
				}
			}
			return plan, nil
		})
	if err != nil {
		return ProfileOutput{}, fmt.Errorf("profile: %w", err)
	}
	return ProfileOutput{Profile: p.InForce, Projects: append([]string{}, d.Config.Profile[p.InForce].Projects...),
		Choices: p.Choices, Unknown: p.Unknown, Committed: res.Committed, Skipped: res.Skipped}, nil
}

// chosenProfile is the profile Projects.md names, "" when it names none or there is no file.
func (d Deps) chosenProfile() (string, error) {
	vault, err := d.vault()
	if err != nil {
		return "", err
	}
	src, err := os.ReadFile(filepath.Join(vault, dashboard.ProjectsFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return dashboard.ChosenProfile(src)
}

// profileLine is the pulse's line about p, whose links are ▶s' (spec §9.1), none in a vault that can run
// no ▶.
func (d Deps) profileLine(p viewmodel.Profile) string {
	uri := func(string) string { return "" }
	if vault, err := d.vault(); err == nil {
		if run, err := d.ritualRunURL(vault, d.today().Format(time.DateOnly)); err == nil && run != nil {
			uri = func(choice string) string { return run(viewmodel.ProfileItem(choice)) }
		}
	}
	return dashboard.ProfileLine(p, uri)
}

// clickProfile makes choice for a link of the page, after the checks of every ▶.
func (d Deps) clickProfile(ctx context.Context, vault, date, choice string) (string, error) {
	own, err := d.vault()
	switch {
	case err != nil:
		return "", err
	case !note.IsDate(date):
		return "", fmt.Errorf("not a date: %q", date)
	case !send.SameDir(vault, own):
		return "", fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
	case choice == "":
		return "", errors.New("no profile named")
	}
	out, err := d.profile(ctx, ProfileInput{Set: choice})
	if err != nil {
		return "", err
	}
	return "bosun's profile: " + viewmodel.ProfileOf(d.Config, out.Profile).String(), nil
}
