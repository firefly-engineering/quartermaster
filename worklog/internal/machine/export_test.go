package machine

import "slices"

// NixOSAt is m, one of Local or Remote, whose programs are looked up in dir where m would look in NixOSPath,
// which a test cannot fill.
func NixOSAt(m Machine, dir string) Machine {
	at := func(system []string) []string {
		system = slices.Clone(system)
		if i := slices.Index(system, NixOSPath); i >= 0 {
			system[i] = dir
		}
		return system
	}
	switch m := m.(type) {
	case local:
		m.system = at(m.system)
		return m
	case remote:
		m.system = at(m.system)
		return m
	}
	panic("neither a Local nor a Remote")
}
