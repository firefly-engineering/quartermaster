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
