package config

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Profile is a `[profile.<name>]` table: the projects the developer wants bosun to work on first when
// they choose it (docs/bosun.md, "Profiles"), and whose records alone the dashboard shows when they
// choose that (spec §4.6).
type Profile struct {
	Projects []string `toml:"projects"` // owner/repo, or <owner>/* for every repo of the owner
}

func validateProfiles(cfg Config) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.Profile)) {
		if !validHarnessName(name) {
			return fmt.Errorf("profile.%s: a profile name must match [a-z][a-z0-9_-]*", strconv.Quote(name))
		}
		if name == vocab.ProfileNone || name == vocab.ProfileOff {
			return fmt.Errorf("profile.%s: %q is a choice of its own, beside the profiles: rename it", name, name)
		}
		projects := cfg.Profile[name].Projects
		if len(projects) == 0 {
			return fmt.Errorf("profile.%s: lists no projects", name)
		}
		for _, p := range projects {
			if _, ok := wildcardOwner(p); !ok && !validRef(p) {
				return fmt.Errorf("profile.%s: projects: %q: want owner/repo or <owner>/*", name, p)
			}
		}
	}
	return nil
}
