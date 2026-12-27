package config

import (
	"fmt"
	"slices"
)

// Surface is a way the developer sees the dashboard and acts on it (ADR 0031). The `attention` tool
// is one no config turns off.
type Surface string

// The surfaces a config turns on.
const (
	Obsidian Surface = "obsidian" // the generated files, the day sections and the records' ▶ links
	Terminal Surface = "terminal" // `worklog dash`
)

// Surfaces are the surfaces a config may name.
func Surfaces() []Surface { return []Surface{Obsidian, Terminal} }

// Unstated are the surfaces that are on with no key: the two there were before there was one, so
// that an older config behaves as it did. The set is closed: a surface added later is no default,
// and is on only where a config names it (ADR 0031).
func Unstated() []Surface { return []Surface{Obsidian, Terminal} }

// Dashboard is the `[dashboard]` table.
type Dashboard struct {
	// Surfaces are the surfaces that are on. Nil, the key absent, is Unstated; empty is none.
	Surfaces []Surface `toml:"surfaces"`
}

// Shows reports whether surface s is on.
func (c Config) Shows(s Surface) bool {
	on := c.Dashboard.Surfaces
	if on == nil {
		on = Unstated()
	}
	return slices.Contains(on, s)
}

// CheckSurface is why what belongs to surface s is refused, nil when s is on.
func (c Config) CheckSurface(s Surface) error {
	if c.Shows(s) {
		return nil
	}
	return fmt.Errorf("the %s surface is off: [dashboard] surfaces in the config does not list %q", s, s)
}

func validateSurfaces(d Dashboard) error {
	for i, s := range d.Surfaces {
		if !slices.Contains(Surfaces(), s) {
			return fmt.Errorf("dashboard.surfaces: %q is no surface: want one of %q", s, Surfaces())
		}
		if slices.Contains(d.Surfaces[:i], s) {
			return fmt.Errorf("dashboard.surfaces: %q is listed twice", s)
		}
	}
	return nil
}
