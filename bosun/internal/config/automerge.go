package config

import (
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/bosun/internal/glob"
)

// AutoMerge is a project's auto-merge policy (ADR 0016): the gates every PR of a stack must
// pass, besides those that need no setting. A project with no [projects."o/r".auto_merge]
// table is never auto-merged.
type AutoMerge struct {
	Deny     []string `toml:"deny"`      // no changed path may match one (glob, ** spans directories)
	Allow    []string `toml:"allow"`     // when set, every changed path must match one
	MaxFiles int      `toml:"max_files"` // per PR, required
	MaxLines int      `toml:"max_lines"` // lines added plus deleted, per PR, required
}

// validate reports why a is not a policy.
func (a AutoMerge) validate() error {
	var errs []error
	if a.MaxFiles < 1 {
		errs = append(errs, errors.New("max_files: want 1 or more"))
	}
	if a.MaxLines < 1 {
		errs = append(errs, errors.New("max_lines: want 1 or more"))
	}
	for key, globs := range map[string][]string{"deny": a.Deny, "allow": a.Allow} {
		for _, g := range globs {
			if err := glob.Check(g); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
			}
		}
	}
	return errors.Join(errs...)
}
