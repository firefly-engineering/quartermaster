package config

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// The kinds of an environment (ADR 0032).
const (
	KindPlaypen = SandboxPlaypen // playpen's sandbox, on this machine
	KindVM      = "vm"           // a virtual machine for each run, in which no agent runs yet
	KindHost    = "host"         // no boundary: the agent runs as the developer
)

// Environment is an [environment.<name>] table (ADR 0032): a place a project's runs work in, which
// the project or its owner names. None by default.
type Environment struct {
	Kind string `toml:"kind"` // KindPlaypen, KindVM or KindHost
	// Max is the most runs with an agent running (vocab.AgentRunning) a fresh dispatch may bring
	// the environment to; 0 is no cap.
	Max int `toml:"max"`
	// Command is the playpen executable, as Playpen.Command, which it is when "". KindPlaypen only.
	Command string `toml:"command"`

	// The rest is KindVM's own (spec §3). Missing says which of them it lacks.

	// Base is the NixOS configuration the guests are installed from, `<flake>#<name>`, built with
	// firefly-engineering/devbox.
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

// vmKey is a key that only KindVM has.
type vmKey struct {
	name          string
	set, required bool
}

func (e Environment) vmKeys() []vmKey {
	return []vmKey{{"base", e.Base != "", true}, {"ssh_key", e.SSHKey != "", true}, {"ssh_user", e.SSHUser != "", true},
		{"memory_gb", e.MemoryGB != 0, true}, {"disk_gb", e.DiskGB != 0, false}, {"builders", e.Builders != nil, false}}
}

// Missing is the keys e's kind needs and e does not set. It is no error of Load's: `config check`
// and a dispatch refuse it, so one unfinished environment stops no other command.
func (e Environment) Missing() []string {
	var out []string
	for _, k := range e.vmKeys() {
		if e.Kind == KindVM && k.required && !k.set {
			out = append(out, k.name)
		}
	}
	return out
}

// validateVM checks the keys of kind KindVM that e sets, and that no other kind sets one.
func validateVM(at string, e Environment) error {
	if e.Kind != KindVM {
		for _, k := range e.vmKeys() {
			if k.set {
				return fmt.Errorf("%s.%s is for an environment of kind %q, not %q", at, k.name, KindVM, e.Kind)
			}
		}
		return nil
	}
	flake, name, _ := strings.Cut(e.Base, "#")
	switch {
	case e.Base != "" && (flake == "" || name == "" || strings.ContainsFunc(name, func(r rune) bool { return !nameRune(r) && r != '_' })):
		return fmt.Errorf("%s.base %q: want <flake>#<name>, the name of one of the flake's nixosConfigurations", at, e.Base)
	case e.Base != "" && !anywhere(flake):
		return fmt.Errorf("%s.base %q: a flake on this machine is named by its absolute path, with no ~", at, e.Base)
	case e.SSHUser != "" && !validHarnessName(e.SSHUser):
		return fmt.Errorf("%s.ssh_user %q: want a login, [a-z][a-z0-9_-]*", at, e.SSHUser)
	case e.MemoryGB < 0:
		return fmt.Errorf("%s.memory_gb is %d: want 1 or more", at, e.MemoryGB)
	case e.DiskGB < 0:
		return fmt.Errorf("%s.disk_gb is %d: want 1 or more, or none for %d", at, e.DiskGB, DefaultDiskGB)
	}
	return nil
}

// splitFlake is the parts of the flake reference ref: its scheme, "" for a bare path or a name of nix's
// registry, what the scheme is followed by, and its parameters.
func splitFlake(ref string) (scheme, rest string, params url.Values) {
	ref, query, _ := strings.Cut(ref, "?")
	params, _ = url.ParseQuery(query) // what is malformed is nix's to refuse
	if scheme, rest, ok := strings.Cut(ref, ":"); ok {
		return scheme, strings.TrimPrefix(rest, "//"), params
	}
	return "", ref, params
}

// anywhere reports whether ref means the same flake whatever directory nix runs in.
func anywhere(ref string) bool {
	scheme, rest, _ := splitFlake(ref)
	if scheme == "path" || scheme == "file" || strings.HasSuffix(scheme, "+file") {
		return filepath.IsAbs(rest)
	}
	return rest != "" && !strings.ContainsRune(".~", rune(rest[0]))
}

// pinned reports whether ref names one content for good: by a revision or a hash, or in nix's store.
func pinned(ref string) bool {
	scheme, rest, params := splitFlake(ref)
	if params.Has("rev") || params.Has("narHash") {
		return true
	}
	if filepath.IsAbs(rest) {
		return strings.HasPrefix(rest, "/nix/store/")
	}
	parts := strings.Split(rest, "/")
	last := parts[len(parts)-1]
	return !strings.Contains(scheme, "+") && len(parts) > 1 && len(last) == 40 && strings.Trim(last, "0123456789abcdef") == ""
}

// unpinnedBases is a warning for each environment whose base may change while its reference does not:
// a new base is made only for a new reference (ADR 0032).
func unpinnedBases(cfg Config) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		base := cfg.Environment[name].Base
		if flake, _, _ := strings.Cut(base, "#"); base != "" && !pinned(flake) {
			out = append(out, fmt.Sprintf("environment.%s.base %q is not pinned: when what it names changes, no new base is made; name a revision in it, as ?rev=<commit>", name, base))
		}
	}
	return out
}

// EnvironmentOf is the environment repo's project or its owner names, with its name; "" when
// neither does, and each run's harness then says where it works (Boxed).
func (c Config) EnvironmentOf(repo string) (string, Environment) {
	name := c.Projects.Project(repo).Environment
	return name, c.Environment[name]
}

// Boxed reports whether a fresh dispatch of repo on harness works inside a boundary: the
// environment its project names decides, whatever the harness's sandbox says, and with none named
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
// before the key, the project's environment does. Nothing else chooses between the two.
func (c Config) Place(repo, claimed string) Place {
	if claimed == "" {
		claimed, _ = c.EnvironmentOf(repo)
	}
	return Place{Name: claimed, cfg: c}
}

// Boxed reports whether a run there on harness works inside a boundary. One whose environment is no
// longer configured does: no other takes its place.
func (p Place) Boxed(harness string) bool {
	switch p.Name {
	case "":
		return p.cfg.Harness[harness].Sandbox != ""
	case environment.BySandbox:
		return true
	case environment.None:
		return false
	}
	return p.cfg.Environment[p.Name].Kind != KindHost
}

// CanBox reports whether an agent there on harness works inside a boundary, and can.
func (p Place) CanBox(harness string) bool { return p.Boxed(harness) && p.CanReview(harness) }

// CanReview reports whether a reviewer of a run there can be on harness: any that
// playpen can run once the place is known, by the run's claim or its project's environment, whether or
// not the harness still sets sandbox; else, for a run not claimed yet or a record from before the key,
// one that sets it. It is CanBox but for a run on the host, whose reviewer is in a playpen all the same.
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

// PlaypenCommand is the playpen executable of the playpen environment called name.
func (c Config) PlaypenCommand(name string) string {
	return cmp.Or(c.Environment[name].Command, c.Playpen.Command)
}

// RunAccounts is the accounts a fresh dispatch of repo may draw on: its perimeter, less, when its
// project names a playpen environment, those playpen cannot run on.
func (c Config) RunAccounts(repo string) []string {
	accounts := c.AccountsFor(repo)
	if _, env := c.EnvironmentOf(repo); env.Kind != KindPlaypen {
		return accounts
	}
	able := map[string]bool{}
	for name, h := range c.Harness {
		if c.Boxable(name) {
			able[h.AccountName()] = true
		}
	}
	return slices.DeleteFunc(accounts, func(a string) bool { return !able[a] })
}

// Keys is every key of the projects table but root: each `<owner>/*`, then each owner/repo,
// sorted. Project resolves either.
func (p Projects) Keys() []string {
	var out []string
	for _, owner := range slices.Sorted(maps.Keys(p.Wildcards)) {
		out = append(out, owner+"/*")
	}
	return append(out, slices.Sorted(maps.Keys(p.Repos))...)
}

// playpenConfigured reports whether some [environment.<name>] is a playpen.
func (c Config) playpenConfigured() bool {
	for _, e := range c.Environment {
		if e.Kind == KindPlaypen {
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
		case !slices.Contains([]string{KindPlaypen, KindVM, KindHost}, e.Kind):
			return fmt.Errorf("%s.kind %q: want %q, %q or %q", at, e.Kind, KindPlaypen, KindVM, KindHost)
		case e.Max < 0:
			return fmt.Errorf("%s.max is %d: want 0 (no cap) or more", at, e.Max)
		case e.Command != "" && e.Kind != KindPlaypen:
			return fmt.Errorf("%s.command is for a playpen environment, not one of kind %q", at, e.Kind)
		}
		if err := validateVM(at, e); err != nil {
			return err
		}
	}
	for _, key := range cfg.Projects.Keys() {
		p := cfg.Projects.Project(key)
		at := "projects." + strconv.Quote(key)
		for _, need := range p.Needs {
			if !slices.Contains(environment.Needs, need) {
				return fmt.Errorf("%s.needs: %q is not a need the worklog knows; want one of %s", at, need, strings.Join(environment.Needs, ", "))
			}
		}
		if p.Environment == "" {
			continue
		}
		e, ok := cfg.Environment[p.Environment]
		if !ok {
			return fmt.Errorf("%s.environment: %q names no [environment.%s] table", at, p.Environment, p.Environment)
		}
		if st := cfg.StagesFor(key); e.Kind == KindHost && (st.Rework != nil || st.Review != nil) {
			return fmt.Errorf("%s: its runs have stages, which only a run inside a boundary goes through, and its environment %q is the host: set stages = {} (and no publish.review, its deprecated form) or another environment", at, p.Environment)
		}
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
		"configure an [environment.<name>] with kind = %q and set environment = \"<name>\" on each project or owner instead",
		strings.Join(keys, ", "), KindPlaypen)
}

// errNotBoxed is why a harness's sandbox_* key has no use.
var errNotBoxed = fmt.Errorf("is for a sandboxed harness: configure an [environment.<name>] of kind %q, or set sandbox", KindPlaypen)
