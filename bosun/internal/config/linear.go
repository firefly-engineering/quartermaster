package config

import (
	"errors"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// LinearSource says which Linear issues belong to a project: those of one team, optionally
// narrowed to one Linear project.
type LinearSource struct {
	Team    string  `toml:"team"`    // <workspace>/<TEAM>, such as acme/ENG
	Project *string `toml:"project"` // the Linear project's name; nil: every project of the team
}

func (l LinearSource) validate() error {
	if _, _, err := tracker.ParseTeam(l.Team); err != nil {
		return err
	}
	if l.Project != nil && *l.Project == "" {
		return errors.New("project is empty: omit it to take every project of the team")
	}
	return nil
}

// movedLinear refuses a project's `linear` key in bosun.toml: the Linear team is declared once,
// in the worklog's config, and bosun reads it from the worklog.
type movedLinear map[string]any

// UnmarshalTOML implements toml.Unmarshaler.
func (movedLinear) UnmarshalTOML(any) error {
	return errors.New("linear: moved to worklog.toml: declare it there, as projects.\"<owner>/<repo>\".linear = { team, project }; bosun reads it from the worklog")
}
