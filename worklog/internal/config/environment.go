package config

import (
	"cmp"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// The kinds of an environment (ADR 0032).
const (
	KindPlaypen   = environment.KindPlaypen
	KindVM        = environment.KindVM
	KindContainer = environment.KindContainer
	KindHost      = environment.KindHost
)

// Environment is an [environment.<name>] table (ADR 0032): a place a project's runs work in, which
// the project or its owner names, else `[projects] environment` for them all, one of each kind at most. None by default.
type Environment struct {
	Kind string `toml:"kind"` // one of environment.Kinds
	// Max is the most runs with an agent running (vocab.AgentRunning) a fresh dispatch may bring
	// the environment to; 0 is no cap. It is deprecated: a machine's Max takes its place, and nothing
	// reads it once a [machine] is this one.
	Max int `toml:"max"`
	// Command is the playpen executable, as Playpen.Command, which it is when "". For the kinds that playpen launches.
	Command string `toml:"command"`

	// Base is what KindVM's guests are installed from, a NixOS configuration made with this repo's lib.mkGuest, or the
	// image KindContainer's containers run, a package made with its lib.mkContainer: `<flake>#<name>`. Missing says
	// which key the kind lacks, of this one and the rest, which are KindVM's own (spec §3).
	Base string `toml:"base"`
	// SSHKey is the private key the worklog reaches a guest with; its public half, SSHKey + ".pub",
	// is installed in the base. SSHUser is the guest's user.
	SSHKey  string `toml:"ssh_key"`
	SSHUser string `toml:"ssh_user"`
	// MemoryGB is a guest's memory, and DiskGB the size of its disk, DefaultDiskGB when 0.
	MemoryGB int `toml:"memory_gb"`
	DiskGB   int `toml:"disk_gb"`
	// Builders is nix's `builders` option for the build of the base: nil leaves nix's own setting,
	// and "" is this machine's builder alone.
	Builders *string `toml:"builders"`
}

// DefaultDiskGB is the size of a guest's disk: a devshell built from source takes tens of GB, and
// the disk is sparse, so it costs what is written.
const DefaultDiskGB = 80

// Disk is the size of a guest's disk, in GB.
func (e Environment) Disk() int { return cmp.Or(e.DiskGB, DefaultDiskGB) }

// Prepare is the [prepare] table (ADR 0036): the images of the vm environments and the devshells on other
// machines, prepared and removed by bosun's ticks. The preparations by hand do not depend on it.
type Prepare struct {
	// Auto false leaves all of it to the developer, as one who runs no bosun wants: nothing else acts on true.
	Auto bool `toml:"auto"`
	// KeepUnused is how long an image stays once nothing can use it.
	KeepUnused Duration `toml:"keep_unused"`
}

// DefaultKeepUnused is Prepare's.
const DefaultKeepUnused = 24 * time.Hour

// kindKey is a key that only an environment of one of kinds has.
type kindKey struct {
	name          string
	set, required bool
	kinds         []string
}

func (e Environment) kindKeys() []kindKey {
	vm, based := []string{KindVM}, []string{KindVM, KindContainer}
	return []kindKey{{"base", e.Base != "", true, based}, {"ssh_key", e.SSHKey != "", true, vm}, {"ssh_user", e.SSHUser != "", true, vm},
		{"memory_gb", e.MemoryGB != 0, true, vm}, {"disk_gb", e.DiskGB != 0, false, vm}, {"builders", e.Builders != nil, false, vm}}
}

// Missing is the keys e's kind needs and e does not set. It is no error of Load's: `config check`
// and a dispatch refuse it, so one unfinished environment stops no other command.
func (e Environment) Missing() []string {
	var out []string
	for _, k := range e.kindKeys() {
		if slices.Contains(k.kinds, e.Kind) && k.required && !k.set {
			out = append(out, k.name)
		}
	}
	return out
}

// validateKindKeys checks the keys of e that some kinds alone have: that e is of one of them, and what each says.
func validateKindKeys(at string, e Environment) error {
	for _, k := range e.kindKeys() {
		if k.set && !slices.Contains(k.kinds, e.Kind) {
			return fmt.Errorf("%s.%s is for an environment of kind \"%s\", not %q", at, k.name, strings.Join(k.kinds, `" or "`), e.Kind)
		}
	}
	flake, name, _ := strings.Cut(e.Base, "#")
	switch {
	case e.Base != "" && (flake == "" || name == "" || strings.ContainsFunc(name, func(r rune) bool { return !nameRune(r) && r != '_' })):
		return fmt.Errorf("%s.base %q: want <flake>#<name>, the name of one of the flake's %s", at, e.Base, map[string]string{KindVM: "nixosConfigurations", KindContainer: "packages"}[e.Kind])
	case e.Base != "" && !anywhere(flake):
		return fmt.Errorf("%s.base %q: a flake on a disk is named by its absolute path, with no ~", at, e.Base)
	case e.SSHUser != "" && !validHarnessName(e.SSHUser):
		return fmt.Errorf("%s.ssh_user %q: want a login, [a-z][a-z0-9_-]*", at, e.SSHUser)
	case e.MemoryGB < 0:
		return fmt.Errorf("%s.memory_gb is %d: want 1 or more", at, e.MemoryGB)
	case e.DiskGB < 0:
		return fmt.Errorf("%s.disk_gb is %d: want 1 or more, or none for %d", at, e.DiskGB, DefaultDiskGB)
	}
	return nil
}

// anywhere reports whether the flake reference ref means the same flake whatever directory nix runs in.
// The rest of what it says is nix's to read.
func anywhere(ref string) bool {
	if ref == "" || strings.ContainsRune(".~?", rune(ref[0])) {
		return false
	}
	scheme, rest, ok := strings.Cut(ref, ":")
	if ok && (scheme == "path" || scheme == "file" || strings.HasSuffix(scheme, "+file")) {
		return filepath.IsAbs(strings.TrimPrefix(rest, "//"))
	}
	return true
}

// EnvironmentNames is the `environment` of a project, an owner or [projects]: a name, or a list of them, at most one of
// each kind. Nil, which "" is too, names none.
type EnvironmentNames []string

// UnmarshalTOML reads a string or an array of strings.
func (n *EnvironmentNames) UnmarshalTOML(v any) error {
	if name, ok := v.(string); ok {
		*n = nil
		if name != "" {
			*n = EnvironmentNames{name}
		}
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return fmt.Errorf("environment: want a name or an array of names, not %T", v)
	}
	*n = make(EnvironmentNames, len(list)) // not nil when empty, for validateNames to refuse it
	for i, x := range list {
		if (*n)[i], ok = x.(string); !ok {
			return fmt.Errorf("environment: want an array of names, not an element of type %T", x)
		}
	}
	return nil
}

// EnvironmentsOf is the environments that repo's project or its owner names, else the default ones, in their
// order, less those of a kind the project's `isolation` does not accept. With none, each run's harness says where it works
// (Boxed), or its isolation does (ClaimOf).
func (c Config) EnvironmentsOf(repo string) []string {
	p := c.Projects.Project(repo)
	return slices.DeleteFunc(slices.Clone(p.Environment), func(name string) bool {
		return p.Isolation != nil && !slices.Contains(p.Isolation, c.Environment[name].Kind)
	})
}

// EnvironmentFor is the one of EnvironmentsOf that is of kind, "" for none.
func (c Config) EnvironmentFor(repo, kind string) string {
	for _, name := range c.EnvironmentsOf(repo) {
		if c.Environment[name].Kind == kind {
			return name
		}
	}
	return ""
}

// Boxed reports whether a fresh dispatch of repo on harness works inside a boundary: the
// environment of its project (Place) decides, whatever the harness's sandbox says, and with none
// that key does.
func (c Config) Boxed(repo, harness string) bool { return c.Place(repo, "").Boxed(harness) }

// Place is where a run works, or a new one of a project would.
type Place struct {
	// Name is the environment: a name, which the configuration may no longer have, environment.BySandbox
	// or environment.None; "" when only the run's harness says, as nothing names one.
	Name string
	cfg  Config
}

// Place is where a run of repo works. claimed, what its record keeps (record.AgentRun.Environment),
// decides, whatever the configuration says since. With "", for a run not claimed yet or a record from
// before the key, the first isolation the project accepts does, its environment's with none listed. Nothing else
// chooses between the two; which isolation a new run gets, package placement does.
func (c Config) Place(repo, claimed string) Place {
	if claimed == "" {
		if isolations := c.Isolations(repo); len(isolations) > 0 {
			claimed = c.ClaimOf(repo, isolations[0])
		} else if named := c.EnvironmentsOf(repo); len(named) > 0 {
			claimed = named[0] // one that is not configured
		}
	}
	return Place{Name: claimed, cfg: c}
}

// Boxed reports whether a run there on harness works inside a boundary. One whose environment is no
// longer configured does: no other takes its place.
func (p Place) Boxed(harness string) bool { return p.Kind(harness) != KindHost }

// Kind is the kind of environment a run there on harness works in, "" for one that is no longer
// configured.
func (p Place) Kind(harness string) string {
	switch {
	case p.Name == environment.BySandbox, p.Name == "" && p.cfg.Harness[harness].Sandbox != "":
		return KindPlaypen
	case p.Name == environment.None, p.Name == "":
		return KindHost
	}
	return p.cfg.Environment[p.Name].Kind
}

// CanBox reports whether an agent there on harness works inside a boundary, and can.
func (p Place) CanBox(harness string) bool {
	return p.Boxed(harness) && p.CanReview(harness) && p.cfg.BoxableIn(p.cfg.Environment[p.Name].Kind, harness)
}

// CanReview reports whether a reviewer of a run there can be on harness: any that
// playpen can run once the place is known, by the run's claim or its project's environment, whether or
// not the harness still sets sandbox; else, for a run not claimed yet or a record from before the key,
// one that sets it. It is CanBox but for a run on the host or in a vm, whose reviewer is in a playpen all
// the same.
func (p Place) CanReview(harness string) bool {
	return p.cfg.Boxable(harness) && (p.Name != "" || p.cfg.Harness[harness].Sandbox != "")
}

// Claim is what the claim of a run there on harness records: never "".
func (p Place) Claim(harness string) string {
	switch {
	case p.Name != "":
		return p.Name
	case p.Boxed(harness):
		return environment.BySandbox
	}
	return environment.None
}

// Named reports whether Name is a configured environment's, or was: none of those that say there is none.
func (p Place) Named() bool { return environment.Named(p.Name) }

// Boxable reports whether harness can run in playpen: one that sets sandbox, or a claude or
// antigravity one whose account has both minters.
func (c Config) Boxable(harness string) bool {
	h := c.Harness[harness]
	a := c.Account[h.AccountName()]
	return h.Sandbox != "" || boxedKind(h.Kind) && !noProgram(a.ModelMinter) && !noProgram(a.GitHubMinter)
}

// BoxableIn is Boxable for a run in an environment of kind: a vm's guest runs claude alone, as an
// antigravity login outlives no hour and nothing in a guest renews it, and so does a container, as the wrapper that
// starts antigravity on playpen's phantom names a program of the host.
func (c Config) BoxableIn(kind, harness string) bool {
	return c.Boxable(harness) && (kind != KindVM && kind != KindContainer || c.Harness[harness].Kind == quota.KindClaude)
}

// CanBox reports whether a run of repo on harness works inside a boundary, and can.
func (c Config) CanBox(repo, harness string) bool {
	return c.Place(repo, "").CanBox(harness)
}

// ReviewEnvironment is the name of the environment that reviews the runs of the one called name, ""
// being that of a project that names none, for either: itself when it is a playpen, else the default
// playpen, as a review always runs in a local one (ADR 0032). One that is not configured is itself too:
// no other takes its place.
func (c Config) ReviewEnvironment(name string) string {
	if env, ok := c.Environment[name]; !environment.Named(name) || ok && env.Kind != KindPlaypen {
		return ""
	}
	return name
}

// boxedKind reports whether playpen can run a harness of kind.
func boxedKind(kind string) bool { return kind == quota.KindClaude || kind == quota.KindAntigravity }

func noProgram(argv []string) bool { return len(argv) == 0 || argv[0] == "" }

// PlaypenCommand is the playpen executable, on this machine (PlaypenOn), of the playpen environment called name.
func (c Config) PlaypenCommand(name string) string {
	return cmp.Or(c.Environment[name].Command, c.Playpen.Command)
}

// boundaries are the kinds of environment whose agent works inside a boundary.
var boundaries = []string{KindPlaypen, KindVM, KindContainer}

// RunAccounts is the accounts a fresh dispatch of repo may draw on, isolated as one of isolations: its
// perimeter, less those that cannot run in a boundary that is one of them.
func (c Config) RunAccounts(repo string, isolations []string) []string {
	accounts := c.AccountsFor(repo)
	for _, kind := range isolations {
		if !slices.Contains(boundaries, kind) {
			continue
		}
		able := map[string]bool{}
		for name, h := range c.Harness {
			if c.BoxableIn(kind, name) {
				able[h.AccountName()] = true
			}
		}
		accounts = slices.DeleteFunc(accounts, func(a string) bool { return !able[a] })
	}
	return accounts
}

// Keys is every key of the projects table but root and environment: each `<owner>/*`, then each owner/repo,
// sorted. Project resolves either.
func (p Projects) Keys() []string {
	var out []string
	for _, owner := range slices.Sorted(maps.Keys(p.Wildcards)) {
		out = append(out, owner+"/*")
	}
	return append(out, slices.Sorted(maps.Keys(p.Repos))...)
}

// boundaryConfigured reports whether some [environment.<name>] is of another kind than the host, or some
// project's `isolation` accepts a playpen.
func (c Config) boundaryConfigured() bool {
	for _, key := range c.Projects.Keys() {
		if slices.Contains(c.Projects.Project(key).Isolation, KindPlaypen) {
			return true
		}
	}
	for _, e := range c.Environment {
		if e.Kind != KindHost {
			return true
		}
	}
	return false
}

// validateEnvironments checks [environment] and every project's environment and needs: a known
// kind with that kind's keys, a name that is configured, and needs this worklog knows. What an
// environment that misses a key, or lacks a need, refuses is left to `config check` and the dispatch, so one project's mistake stops no other command.
func validateEnvironments(cfg Config) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		at, e := "environment."+strconv.Quote(name), cfg.Environment[name]
		switch {
		case !validHarnessName(name):
			return fmt.Errorf("%s: an environment name must match [a-z][a-z0-9_-]*", at)
		case !slices.Contains(environment.Kinds(), e.Kind):
			return fmt.Errorf("%s.kind %q: want one of %s", at, e.Kind, strings.Join(environment.Kinds(), ", "))
		case e.Max < 0:
			return fmt.Errorf("%s.max is %d: want 0 (no cap) or more", at, e.Max)
		case e.Command != "" && e.Kind != KindPlaypen && e.Kind != KindContainer:
			return fmt.Errorf("%s.command is for an environment that playpen launches, not one of kind %q", at, e.Kind)
		}
		if err := validateKindKeys(at, e); err != nil {
			return err
		}
	}
	if err := validateNames(cfg, "projects", cfg.Projects.Environment); err != nil {
		return err
	}
	for _, key := range cfg.Projects.Keys() {
		p := cfg.Projects.Project(key)
		at := "projects." + strconv.Quote(key)
		if err := oneOf(at+".needs", "a capability", p.Needs, cfg.Capabilities()); err != nil {
			return err
		}
		if err := validateNames(cfg, at, p.Environment); err != nil {
			return err
		}
		// Of several, the host is no fault where no run gets this machine's: validateMachines says the same of an isolation.
		host := cfg.EnvironmentFor(key, KindHost)
		if p.Isolation != nil || host == "" || cfg.NewRuns(key).Bounded || len(p.Environment) > 1 && !cfg.bareHere(key) {
			continue
		}
		if st := cfg.StagesFor(key); st.Rework != nil || st.Review != nil {
			return fmt.Errorf("%s: its runs have stages, which only a run inside a boundary goes through, and its environment %q is the host: set stages = {} (and no publish.review, its deprecated form) or another environment", at, host)
		}
	}
	return nil
}

// validateNames checks names, the `environment` of the table at key at: each configured, and no two of one kind,
// as the kind a run gets says which of them it works in.
func validateNames(cfg Config, at string, names EnvironmentNames) error {
	if names != nil && len(names) == 0 {
		return fmt.Errorf("%s.environment is empty: name an environment, or leave the key out", at)
	}
	of := map[string]string{} // by kind
	for i, name := range names {
		e, ok := cfg.Environment[name]
		switch other := of[e.Kind]; {
		case !ok:
			return fmt.Errorf("%s.environment: %q names no [environment.%s] table", at, name, name)
		case slices.Contains(names[:i], name):
			return fmt.Errorf("%s.environment: %q is listed twice", at, name)
		case other != "":
			return fmt.Errorf("%s.environment: %q and %q are both of kind %q: name one of each kind at most", at, other, name, e.Kind)
		}
		of[e.Kind] = name
	}
	return nil
}

// deprecatedSandbox is the one warning for the harnesses that set sandbox, "" when none does.
func deprecatedSandbox(cfg Config) string {
	var keys []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		if cfg.Harness[name].Sandbox != "" {
			keys = append(keys, "harness."+name+".sandbox")
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return fmt.Sprintf("sandbox is deprecated (%s): it is read as a playpen environment for every project that names none; "+
		"configure an [environment.<name>] with kind = %q and set `environment = \"<name>\"` in [projects] instead, the default for every project that names none, or on a project or owner for its own",
		strings.Join(keys, ", "), KindPlaypen)
}

// errNotBoxed is why a harness's sandbox_* key has no use.
var errNotBoxed = fmt.Errorf("is for a sandboxed harness: configure an [environment.<name>] of kind %q, %q or %q, or set sandbox", KindPlaypen, KindVM, KindContainer)
