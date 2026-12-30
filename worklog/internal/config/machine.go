package config

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/placement"
)

// Machine is a [machine.<name>] table (ADR 0033): a computer runs may go to. None by default.
type Machine struct {
	// Rex is the label of the host whose rex server reaches it. "" is this machine, the main one,
	// which one table at most is.
	Rex string `toml:"rex"`
	// Capabilities is what it declares it has, each one of Config.Capabilities. Preflight and every dispatch
	// check that they are there (dispatch.MachinePreflight); a check never adds one.
	Capabilities []string `toml:"capabilities"`
	// Max is the most runs with an agent running (vocab.AgentRunning) a fresh dispatch may bring it
	// to, whatever their environments; 0 is no cap.
	Max int `toml:"max"`
	// WorkspaceRoot is the directory there that holds its runs' checkouts, as Dispatch.WorkspaceRoot is on
	// this machine, whose own table has none: an absolute path, as nothing here knows that machine's home.
	// A dispatch there is refused without it.
	WorkspaceRoot string `toml:"workspace_root"`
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

// Elsewhere reports whether a run whose record keeps machine is on another machine than this one. A name
// that is not configured is: which machine it was is not known, and this one's disk and panes are then
// not to be taken for that run's.
func (c Config) Elsewhere(machine string) bool {
	m, ok := c.Machine[machine]
	return machine != "" && (!ok || m.Rex != "")
}

// CanGoElsewhere is why a run on harness, isolated as kind, cannot work on another machine, nil when it
// can. Its tokens are minted here by its account's minters. In a playpen its proxy authenticates the agent;
// on the bare host the agent is handed them in its environment, which claude alone reads them from.
func (c Config) CanGoElsewhere(harness, kind string) error {
	h := c.Harness[harness]
	a := c.Account[h.AccountName()]
	switch {
	case h.Kind == quota.KindAntigravity && kind == KindHost:
		return fmt.Errorf("harness %s cannot run on another machine's bare host: one of kind %s gets its token from playpen's proxy, never from its environment", harness, h.Kind)
	case !boxedKind(h.Kind):
		return fmt.Errorf("harness %s cannot run on another machine: one of kind %s cannot be handed a minted token", harness, h.Kind)
	case noProgram(a.ModelMinter) || noProgram(a.GitHubMinter):
		return fmt.Errorf("harness %s cannot run on another machine: account.%s needs both model_minter and github_minter, for the tokens it is handed there", harness, h.AccountName())
	}
	return nil
}

// BuiltElsewhere is the kinds of environment that another machine than this one can give a run.
func BuiltElsewhere() []string { return []string{KindPlaypen, KindHost} }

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

// NewRuns is what a new run of a project may get: the one place that knows that a project with a GitHub
// identity never gets a run outside a boundary, whose agent would work as its machine's default login.
type NewRuns struct {
	Repo string // the project, or the owner table
	// Isolations is those of Config.Isolations the run may get, in order. Nil leaves it to the run's
	// harness; empty but not nil is none, when the project accepts the bare host alone and may not have it.
	Isolations []string
	// Bounded is true when the run must work inside a boundary, whatever the project accepts.
	Bounded bool

	cfg Config
}

// NewRuns is what a new run of the project or owner table repo may get.
func (c Config) NewRuns(repo string) NewRuns {
	n := NewRuns{Repo: repo, Isolations: c.Isolations(repo), Bounded: c.Projects.Project(repo).IdentityName() != "", cfg: c}
	if n.Bounded {
		n.Isolations = slices.DeleteFunc(slices.Clone(n.Isolations), func(kind string) bool { return kind == KindHost })
	}
	return n
}

// Accepted is n with all that the project accepts, as if it had no identity.
func (n NewRuns) Accepted() NewRuns {
	n.Isolations, n.Bounded = n.cfg.Isolations(n.Repo), false
	return n
}

// On reports whether the run may start on harness, isolated as kind, "" for as the harness says.
func (n NewRuns) On(kind, harness string) bool {
	switch kind {
	case "":
		return !n.Bounded || n.cfg.CanBox(n.Repo, harness)
	case KindHost:
		return !n.Bounded
	}
	return n.cfg.BoxableIn(kind, harness)
}

// None reports whether the project accepts isolations and its new runs may get none of them.
func (n NewRuns) None() bool { return n.Isolations != nil && len(n.Isolations) == 0 }

// Placed reports whether a new run of repo is given its machine and isolation by package placement:
// with neither machines nor an `isolation`, its environment or its harness alone says where it works.
func (c Config) Placed(repo string) bool {
	return c.Machined(repo) || c.Projects.Project(repo).Isolation != nil
}

// Candidate is the machine called name as package placement takes it, with nothing running and
// answering. This machine with no name has all a machine can have but what nobody said of it: its
// system and its architecture. Runs start only on the harnesses a machine declares; one that declares
// none has not said, and may start them on any. Another machine than this one has only those that can go
// there, in each kind of environment (CanGoElsewhere).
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
	out := placement.Machine{Name: name, Capabilities: m.Capabilities, Harnesses: declared, Max: m.Max, Answers: true}
	if m.Rex != "" {
		out.Only = map[string][]string{}
		for _, kind := range BuiltElsewhere() {
			out.Only[kind] = slices.DeleteFunc(slices.Clone(declared), func(h string) bool { return c.CanGoElsewhere(h, kind) != nil })
		}
		out.Harnesses = slices.DeleteFunc(slices.Clone(declared), func(h string) bool {
			return !slices.ContainsFunc(BuiltElsewhere(), func(kind string) bool { return slices.Contains(out.Only[kind], h) })
		})
	}
	return out
}

// bareHere reports whether a new run of repo may be given this machine's bare host: NewRuns has it
// and this machine is in its pool and offers it. Its needs are not looked at, so it holds for a project
// whose runs a playpen here takes first.
func (c Config) bareHere(repo string) bool {
	return slices.Contains(c.NewRuns(repo).Isolations, KindHost) && slices.ContainsFunc(c.Pool(repo), func(name string) bool {
		return !c.Elsewhere(name) && slices.Contains(c.Candidate(name).Capabilities, KindHost)
	})
}

// bareElsewhere reports whether a new run of repo may be given a bare host, and only another machine's.
func (c Config) bareElsewhere(repo string) bool {
	return slices.Contains(c.NewRuns(repo).Isolations, KindHost) && !c.bareHere(repo)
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
		case m.WorkspaceRoot != "" && m.Rex == "":
			return fmt.Errorf("%s.workspace_root is for a machine with a rex host: this one's is dispatch.workspace_root", at)
		case m.WorkspaceRoot != "" && (!path.IsAbs(m.WorkspaceRoot) || path.Clean(m.WorkspaceRoot) != m.WorkspaceRoot || m.WorkspaceRoot == "/"):
			return fmt.Errorf("%s.workspace_root %q: want the absolute path of a directory on that machine, with no ~, .. or trailing slash", at, m.WorkspaceRoot)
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
		if st := cfg.StagesFor(key); (st.Rework != nil || st.Review != nil) && cfg.bareHere(key) {
			return fmt.Errorf("%s: its runs have stages, and its isolation lists %q, which this machine, in its pool, offers: a run on this machine's host publishes its own work and goes through none. "+
				"Set stages = {} (and no publish.review, its deprecated form), leave %[2]q out of the isolation or of this machine's capabilities, or have a pool of other machines alone", at, KindHost)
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
