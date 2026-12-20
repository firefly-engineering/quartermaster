package config

import "maps"

// Without is c with the projects named in repos left out, and the sorted repos of those that
// were c's projects. The config stays the allow-list: a name that is not one of c's projects
// is ignored, never added. c itself is left as it was.
func (c Config) Without(repos []string) (Config, []string) {
	var dropped []string
	out := c
	out.Projects = maps.Clone(c.Projects)
	for _, r := range repos {
		if _, ok := out.Projects[r]; ok {
			delete(out.Projects, r)
			dropped = append(dropped, r)
		}
	}
	return out, dropped
}
