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
	// MaxBy is, by the kind of environment, the same for the runs in one of that kind alone, beside Max: a
	// run needs a place under both. A kind with no entry, or 0, has no cap of its own.
	MaxBy map[string]int `toml:"max_by"`
	// WorkspaceRoot is the directory there that holds its runs' checkouts, as Dispatch.WorkspaceRoot is on
	// this machine, whose own table has none: an absolute path, as nothing here knows that machine's home.
	// A dispatch there is refused without it.
	WorkspaceRoot string `toml:"workspace_root"`
	// PlaypenCommand is the playpen executable of every playpen launch there, whatever its environment: a name
	// on that machine's PATH, or an absolute path. Empty is the one here, an absolute path by its name alone.
	// This machine's own table has none. PlaypenOn reads it.
	PlaypenCommand string `toml:"playpen_command"`
	// Harness is what a sandboxed launch there has of its own, by the harness's name. This machine's own table
	// has none: a harness's sandbox_command and sandbox_toolchain are its. Sandboxed reads it.
	Harness map[string]MachineHarness `toml:"harness"`
}

// MachineHarness is a [machine.<name>.harness.<harness>] table: what Harness's keys of the same names say
// of this machine, for another one.
type MachineHarness struct {
	// SandboxCommand is the program of a sandboxed launch there: a name on that machine's PATH, or an absolute
	// path. Empty is the name of the one here.
	SandboxCommand string `toml:"sandbox_command"`
	// SandboxToolchain is absolute paths there that the policy grants read-only beside the program.
	SandboxToolchain []string `toml:"sandbox_toolchain"`
}

// DefaultNeedsLabelPrefix is the built-in `[dispatch] needs_label_prefix`.
const DefaultNeedsLabelPrefix = "needs:"

// Capabilities is every capability a machine may declare and a project may need: the closed list of
// package environment, then the configured harnesses, sorted.
func (c Config) Capabilities() []string {
	return append(environment.Capabilities(), slices.Sorted(maps.Keys(c.Harness))...)
}

// Declares reports whether the table of the machine called name has all of capabilities.
func (c Config) Declares(name string, capabilities ...string) bool {
	return !slices.ContainsFunc(capabilities, func(x string) bool { return !slices.Contains(c.Machine[name].Capabilities, x) })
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
	case h.Kind == quota.KindAntigravity && kind == KindContainer:
		return fmt.Errorf("harness %s cannot run in a container: one of kind %s starts through a wrapper that names a program of the machine", harness, h.Kind)
	case !boxedKind(h.Kind):
		return fmt.Errorf("harness %s cannot run on another machine: one of kind %s cannot be handed a minted token", harness, h.Kind)
	case noProgram(a.ModelMinter) || noProgram(a.GitHubMinter):
		return fmt.Errorf("harness %s cannot run on another machine: account.%s needs both model_minter and github_minter, for the tokens it is handed there", harness, h.AccountName())
	}
	return nil
}

// Sandboxed is the program a sandboxed launch of harness runs on machine, and the paths its policy grants
// read-only beside it. Another machine than this one has those its own table names: with no program there it
// is looked up by its name, and no path of this machine is ever another's.
func (c Config) Sandboxed(machine, harness string) (program string, toolchain []string) {
	h := c.Harness[harness]
	if !c.Elsewhere(machine) {
		return h.SandboxProgram(), h.SandboxToolchain
	}
	there := c.Machine[machine].Harness[harness]
	return cmp.Or(there.SandboxCommand, h.SandboxName()), there.SandboxToolchain
}

// PlaypenOn is the playpen executable of a launch on machine in the playpen environment called name, "" for the
// default one. Another machine than this one has the one its own table names, whatever the environment; with none
// it is PlaypenCommand's, an absolute path by its name alone.
func (c Config) PlaypenOn(machine, name string) string {
	command := c.PlaypenCommand(name)
	if !c.Elsewhere(machine) {
		return command
	}
	if path.IsAbs(command) {
		command = path.Base(command)
	}
	return cmp.Or(c.Machine[machine].PlaypenCommand, command)
}

// ByNameElsewhere is a warning for each playpen executable, and each harness, that a sandboxed launch on another
// machine looks up by its name, though it is an absolute path here, which may not be what was meant.
func (c Config) ByNameElsewhere() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Machine)) {
		if !c.Elsewhere(name) || !c.launchesPlaypen(name) {
			continue
		}
		if c.Machine[name].PlaypenCommand == "" {
			warn := func(key, env, here string) {
				if path.IsAbs(here) {
					out = append(out, fmt.Sprintf("%s %s is this machine's alone: a launch on machine %s looks up %s on the PATH there; set machine.%s.playpen_command to say which",
						key, here, name, c.PlaypenOn(name, env), name))
				}
			}
			warn("playpen.command", "", c.Playpen.Command)
			for _, env := range slices.Sorted(maps.Keys(c.Environment)) {
				warn("environment."+env+".command", env, c.Environment[env].Command)
			}
		}
		if !c.Declares(name, KindPlaypen) {
			continue // the harness of a container is its image's
		}
		for _, h := range c.Candidate(name).HarnessesIn(KindPlaypen) {
			here := c.Harness[h].SandboxProgram()
			if !path.IsAbs(here) || c.Machine[name].Harness[h].SandboxCommand != "" {
				continue
			}
			program, _ := c.Sandboxed(name, h)
			out = append(out, fmt.Sprintf("harness %s: its sandboxed program %s is this machine's alone: a launch on machine %s looks up %s on the PATH there; set machine.%s.harness.%s.sandbox_command to say which",
				h, here, name, program, name, h))
		}
	}
	return out
}

// UnreadElsewhere is a warning for each harness table of a machine that starts no sandboxed launch of that
// harness, and each playpen executable of one that offers neither a playpen nor a container, so that nothing reads it.
func (c Config) UnreadElsewhere() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Machine)) {
		offers, none := c.Declares(name, KindPlaypen), fmt.Sprintf("machine.%s.capabilities has no %q", name, KindPlaypen)
		if c.Machine[name].PlaypenCommand != "" && !c.launchesPlaypen(name) {
			out = append(out, fmt.Sprintf("machine.%s.playpen_command has no effect: %s, nor %q", name, none, KindContainer))
		}
		for _, h := range slices.Sorted(maps.Keys(c.Machine[name].Harness)) {
			var why string
			switch err := c.CanGoElsewhere(h, KindPlaypen); {
			case !offers:
				why = none
			case err != nil:
				why = err.Error()
			case !slices.Contains(c.Candidate(name).HarnessesIn(KindPlaypen), h):
				why = fmt.Sprintf("machine.%s.capabilities has other harnesses and no %q", name, h)
			default:
				continue
			}
			out = append(out, fmt.Sprintf("machine.%s.harness.%s has no effect: %s", name, h, why))
		}
	}
	return out
}

// launchesPlaypen reports whether playpen launches runs on the machine called name, in its own sandbox or in a container.
func (c Config) launchesPlaypen(name string) bool {
	return c.Declares(name, KindPlaypen) || c.Declares(name, KindContainer)
}

// BuiltElsewhere is the kinds of environment that another machine than this one can give a run.
func BuiltElsewhere() []string { return []string{KindPlaypen, KindContainer, KindHost} }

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

// Isolations is the kinds of environment repo accepts, in order: its `isolation`, else those of the
// environments it names. Nil leaves it to each run's harness.
func (c Config) Isolations(repo string) []string {
	p := c.Projects.Project(repo)
	if p.Isolation != nil {
		return p.Isolation
	}
	var kinds []string
	for _, name := range p.Environment {
		if e, ok := c.Environment[name]; ok {
			kinds = append(kinds, e.Kind)
		}
	}
	return kinds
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
// with neither machines, an `isolation` nor several environments, its environment or its harness alone says where it works.
func (c Config) Placed(repo string) bool {
	p := c.Projects.Project(repo)
	return c.Machined(repo) || p.Isolation != nil || len(p.Environment) > 1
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
	out := placement.Machine{Name: name, Capabilities: m.Capabilities, Harnesses: declared, Max: m.Max, MaxBy: m.MaxBy, Answers: true}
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

// ClaimOf is what a run of repo isolated as kind is claimed in: the environment of that kind its project
// names (EnvironmentFor), else the default playpen, or none for the host.
func (c Config) ClaimOf(repo, kind string) string {
	if name := c.EnvironmentFor(repo, kind); name != "" {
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
		if m.PlaypenCommand != "" && m.Rex == "" {
			return fmt.Errorf("%s.playpen_command is for a machine with a rex host: this one's is playpen.command", at)
		}
		if err := programThere(at+".playpen_command", m.PlaypenCommand); err != nil {
			return err
		}
		hosts[m.Rex] = name
		if err := oneOf(at+".capabilities", "a capability", m.Capabilities, known); err != nil {
			return err
		}
		if err := validateMachineHarnesses(cfg, at, m); err != nil {
			return err
		}
		kinds := slices.Sorted(maps.Keys(m.MaxBy))
		if err := oneOf(at+".max_by", "an isolation", kinds, environment.Kinds()); err != nil {
			return err
		}
		for _, kind := range kinds {
			switch {
			case m.MaxBy[kind] < 0:
				return fmt.Errorf("%s.max_by.%s is %d: want 0 (no cap) or more", at, kind, m.MaxBy[kind])
			case !slices.Contains(m.Capabilities, kind):
				return fmt.Errorf("%s.max_by.%s: the machine does not offer %[2]s: add it to its capabilities, or leave the key out", at, kind)
			}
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
		for _, kind := range []string{KindVM, KindContainer} {
			if slices.Contains(p.Isolation, kind) && cfg.EnvironmentFor(key, kind) == "" {
				return fmt.Errorf("%s.isolation: %q needs the project's environment to name one of that kind, whose base its runs start from", at, kind)
			}
		}
		if st := cfg.StagesFor(key); (st.Rework != nil || st.Review != nil) && cfg.bareHere(key) {
			return fmt.Errorf("%s: its runs have stages, and its isolation lists %q, which this machine, in its pool, offers: a run on this machine's host publishes its own work and goes through none. "+
				"Set stages = {} (and no publish.review, its deprecated form), leave %[2]q out of the isolation or of this machine's capabilities, or have a pool of other machines alone", at, KindHost)
		}
	}
	return nil
}

// validateMachineHarnesses checks the harness tables of m, the machine at key at.
func validateMachineHarnesses(cfg Config, at string, m Machine) error {
	for _, name := range slices.Sorted(maps.Keys(m.Harness)) {
		h, at := m.Harness[name], at+".harness."+strconv.Quote(name)
		if m.Rex == "" {
			return fmt.Errorf("%s is for a machine with a rex host: this one's are harness.%s.sandbox_command and sandbox_toolchain", at, name)
		}
		if _, ok := cfg.Harness[name]; !ok {
			return fmt.Errorf("%s names no [harness.%s] table", at, name)
		}
		if kind := cfg.Harness[name].Kind; !boxedKind(kind) {
			return fmt.Errorf("%s is for a claude or antigravity harness: playpen cannot run kind %q (ADR 0025)", at, kind)
		}
		if err := programThere(at+".sandbox_command", h.SandboxCommand); err != nil {
			return err
		}
		for _, p := range h.SandboxToolchain {
			if !path.IsAbs(p) {
				return fmt.Errorf("%s.sandbox_toolchain: %q is not an absolute path on that machine, with no ~", at, p)
			}
		}
	}
	return nil
}

// programThere checks command, that of key at, as a program of another machine; "" is none named.
func programThere(at, command string) error {
	if strings.ContainsFunc(command, unicode.IsSpace) || command == "~" || strings.Contains(command, "/") && !path.IsAbs(command) {
		return fmt.Errorf("%s %q: want one word, a name on the PATH of that machine or an absolute path there, with no ~", at, command)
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
		out = append(out, fmt.Sprintf("environment.%[1]s.max is deprecated: a machine's cap takes its place, whatever the environments there; set machine.%[2]s.max instead (%[3]s), or machine.%[2]s.max_by.%[4]s to cap the runs in a %[4]s alone",
			name, cmp.Or(main, "<name>"), does, cfg.Environment[name].Kind))
	}
	return out
}
