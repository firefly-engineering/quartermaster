package config

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/placement"
)

// Machine is a [machine.<name>] table (ADR 0033): a computer runs may go to. None by default.
type Machine struct {
	// Rex is the label of the host whose rex server reaches it. "" is this machine, the main one,
	// which one table at most is.
	Rex string `toml:"rex"`
	// Capabilities is what it declares it has, each one of Config.Capabilities. Nothing probes it.
	Capabilities []string `toml:"capabilities"`
	// Max is the most runs with an agent running (vocab.AgentRunning) a fresh dispatch may bring it
	// to, whatever their environments; 0 is no cap.
	Max int `toml:"max"`
}

// DefaultNeedsLabelPrefix is the built-in `[dispatch] needs_label_prefix`.
const DefaultNeedsLabelPrefix = "needs:"

// Capabilities is every capability a machine may declare and a project may need: the closed list of
// package environment, then the configured harnesses, sorted.
func (c Config) Capabilities() []string {
	return append(environment.Capabilities(), slices.Sorted(maps.Keys(c.Harness))...)
}

// MainMachine is the name of the configured machine that is this one, "" when none is.
func (c Config) MainMachine() string {
	for name, m := range c.Machine {
		if m.Rex == "" {
			return name
		}
	}
	return ""
}

// Pool is the machines repo's runs may go to, in the project's order: this one alone, by its name or
// "" for none, when the project lists none.
func (c Config) Pool(repo string) []string {
	if pool := c.Projects.Project(repo).Pool; len(pool) > 0 {
		return pool
	}
	return []string{c.MainMachine()}
}

// Machined reports whether the machines of repo's runs are configured ones, whose capabilities and
// caps then hold. Otherwise every run works on this machine, and an environment's own max caps it.
func (c Config) Machined(repo string) bool { return c.Pool(repo)[0] != "" }

// Isolations is the kinds of environment repo accepts, in order: its `isolation`, else that of the
// environment it names. Nil leaves it to each run's harness.
func (c Config) Isolations(repo string) []string {
	p := c.Projects.Project(repo)
	if p.Isolation != nil {
		return p.Isolation
	}
	if e, ok := c.Environment[p.Environment]; ok {
		return []string{e.Kind}
	}
	return nil
}

// Placed reports whether a new run of repo is given its machine and isolation by package placement:
// with neither machines nor an `isolation`, its environment or its harness alone says where it works.
func (c Config) Placed(repo string) bool {
	return c.Machined(repo) || c.Projects.Project(repo).Isolation != nil
}

// Candidate is the machine called name as package placement takes it, with nothing running and
// answering. This machine with no name has all a machine can have but what nobody said of it: its
// system and its architecture. Runs start only on the harnesses a machine declares; one that declares
// none has not said, and may start them on any.
func (c Config) Candidate(name string) placement.Machine {
	all := slices.Sorted(maps.Keys(c.Harness))
	if name == "" {
		had := append([]string{environment.NeedNix}, environment.Kinds()...)
		return placement.Machine{Capabilities: append(had, all...), Harnesses: all, Answers: true}
	}
	m := c.Machine[name]
	declared := slices.DeleteFunc(slices.Clone(all), func(h string) bool { return !slices.Contains(m.Capabilities, h) })
	if len(declared) == 0 {
		declared = all
	}
	return placement.Machine{Name: name, Capabilities: m.Capabilities, Harnesses: declared, Max: m.Max, Answers: true}
}

// ClaimOf is what a run of repo isolated as kind is claimed in: the environment its project names
// when it is of that kind, else the default playpen, or none for the host.
func (c Config) ClaimOf(repo, kind string) string {
	if name, _ := c.EnvironmentOf(repo); name != "" && c.Environment[name].Kind == kind {
		return name
	}
	if kind == KindHost {
		return environment.None
	}
	return environment.BySandbox
}

// validateMachines checks [machine] and every project's pool and isolation: names that are
// configured, capabilities and isolations that are known, and what each names listed once. Whether a
// pool can give a project what it needs is left to `config check` and the dispatch.
func validateMachines(cfg Config) error {
	hosts := map[string]string{} // the machine reached by each rex label
	known := cfg.Capabilities()
	for _, name := range slices.Sorted(maps.Keys(cfg.Machine)) {
		at, m := "machine."+strconv.Quote(name), cfg.Machine[name]
		switch other, twice := hosts[m.Rex]; {
		case !validHarnessName(name):
			return fmt.Errorf("%s: a machine name must match [a-z][a-z0-9_-]*", at)
		case strings.HasPrefix(m.Rex, "-") || strings.ContainsFunc(m.Rex, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
			return fmt.Errorf("%s.rex %q: want the label of a rex host", at, m.Rex)
		case twice && m.Rex == "":
			return fmt.Errorf("%s.rex is not set, nor is machine.%q.rex: one machine alone is this one", at, other)
		case twice:
			return fmt.Errorf("%s.rex %q: machine.%q is that host already", at, m.Rex, other)
		case m.Max < 0:
			return fmt.Errorf("%s.max is %d: want 0 (no cap) or more", at, m.Max)
		}
		hosts[m.Rex] = name
		if err := oneOf(at+".capabilities", "a capability", m.Capabilities, known); err != nil {
			return err
		}
	}
	if len(cfg.Machine) > 0 {
		for _, c := range environment.Capabilities() {
			if _, ok := cfg.Harness[c]; ok {
				return fmt.Errorf("harness.%s: %q is a capability of a machine already: rename the harness, as each is one by its name", c, c)
			}
		}
	}
	for _, key := range cfg.Projects.Keys() {
		p, at := cfg.Projects.Project(key), "projects."+strconv.Quote(key)
		for i, name := range p.Pool {
			if _, ok := cfg.Machine[name]; !ok {
				return fmt.Errorf("%s.pool: %q names no [machine.%s] table", at, name, name)
			}
			if slices.Contains(p.Pool[:i], name) {
				return fmt.Errorf("%s.pool: %q is listed twice", at, name)
			}
		}
		if p.Isolation == nil {
			continue
		}
		if len(p.Isolation) == 0 {
			return fmt.Errorf("%s.isolation is empty: list the isolations its runs may have, or leave the key out", at)
		}
		if err := oneOf(at+".isolation", "an isolation", p.Isolation, environment.Kinds()); err != nil {
			return err
		}
		if slices.Contains(p.Isolation, KindVM) && cfg.Environment[p.Environment].Kind != KindVM {
			return fmt.Errorf("%s.isolation: %q needs the project's environment to name one of that kind, whose guests it is", at, KindVM)
		}
		if st := cfg.StagesFor(key); slices.Contains(p.Isolation, KindHost) && (st.Rework != nil || st.Review != nil) {
			return fmt.Errorf("%s: its runs have stages, which only a run inside a boundary goes through, and its isolation lists %q: set stages = {} (and no publish.review, its deprecated form) or leave it out", at, KindHost)
		}
	}
	return nil
}

// oneOf checks that each of items, the list at key at, is one of known, once. what names an item.
func oneOf(at, what string, items, known []string) error {
	for i, item := range items {
		if !slices.Contains(known, item) {
			return fmt.Errorf("%s: %q is not %s the worklog knows; want one of %s", at, item, what, strings.Join(known, ", "))
		}
		if slices.Contains(items[:i], item) {
			return fmt.Errorf("%s: %q is listed twice", at, item)
		}
	}
	return nil
}

// deprecatedMax is a warning for each environment with a cap, which is its machine's to have.
func deprecatedMax(cfg Config) []string {
	var out []string
	main := cfg.MainMachine()
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		if cfg.Environment[name].Max == 0 {
			continue
		}
		does := "it still caps the runs on this machine, as no [machine.<name>] is this one"
		if main != "" {
			does = "nothing reads it"
		}
		out = append(out, fmt.Sprintf("environment.%s.max is deprecated: a machine's cap takes its place, whatever the environments there; set machine.%s.max instead (%s)",
			name, cmp.Or(main, "<name>"), does))
	}
	return out
}
