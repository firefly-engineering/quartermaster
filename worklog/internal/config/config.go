// Package config loads the worklog's configuration (docs/spec.md §3): built-in defaults,
// then the user's worklog.toml, then the --config / --vault flags, later sources winning.
//
// The package reads neither the environment nor the cwd: main resolves the default path and
// the home directory and passes them in Options.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/projects"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Config is the resolved configuration. Every path in it has had `~` expanded.
type Config struct {
	Vault    Vault              `toml:"vault"`
	Dispatch Dispatch           `toml:"dispatch"`
	Harness  map[string]Harness `toml:"harness"` // keyed by the harness's name
	Tiers    map[string]string  `toml:"tiers"`   // tier, or default, to a harness's name
	Projects Projects           `toml:"-"`       // decodeFile reads the projects table key by key: see Projects
	Linear   map[string]Linear  `toml:"linear"`  // keyed by the Linear workspace's URL key
	Rituals  []Ritual           `toml:"rituals"` // in file order; none by default (ADR 0019)
	Review   Review             `toml:"review"`  // how `worklog review` runs the review of a PR (spec §9.1)
}

// Review configures `worklog review`. There is no default command: a developer's reviewer is a
// personal choice, so a worklog.toml names it.
type Review struct {
	// Command is the argv of tuicr, never a shell line: its first word is looked up on PATH,
	// and the rest are arguments put before tuicr's own (`pr <url>`, `review comments ...`).
	// Empty until set, which `worklog review` reports.
	Command []string `toml:"command"`
}

// Vault locates the worklog vault.
type Vault struct {
	Repo string `toml:"repo"` // jj repo holding the vault
	Dir  string `toml:"dir"`  // Obsidian vault, relative to Repo
	Name string `toml:"name"` // Obsidian vault name, for obsidian:// URIs
}

// Dispatch configures task dispatch.
type Dispatch struct {
	WorkspaceRoot string `toml:"workspace_root"` // <root>/<owner>/<repo>/issue-<n>, or <item-id> for a batch
}

// Linear is one Linear workspace: the command that prints its personal API key, as an argv
// (ADR 0013). main runs it at most once, when a Linear call first needs the key; the key is
// never written in config.
type Linear struct {
	APIKeyCommand []string `toml:"api_key_command"`
}

// DefaultRitualTimeout is how long a ritual's check may run when it names no timeout.
const DefaultRitualTimeout = 30 * time.Second

// Ritual is something only the developer can renew, and agents stall when it lapses: a login, a
// credential (ADR 0019). Its check is an argv main runs directly, stdout discarded: exit 0 is
// fine, a non-zero exit, a timeout or a failed start is due.
type Ritual struct {
	Name    string       `toml:"name"`    // an item-id-safe slug, unique: its item is ritual-<name>
	Scope   string       `toml:"scope"`   // global, harness:<name> or project:<owner/repo>
	Check   []string     `toml:"check"`   // argv, never a shell line
	Action  RitualAction `toml:"action"`  // what the developer does when it is due
	Timeout Duration     `toml:"timeout"` // DefaultRitualTimeout when unset
}

// The kinds of a ritual's scope, the word before its `:`, except Global, which has none.
const (
	ScopeGlobal  = "global"
	ScopeHarness = "harness"
	ScopeProject = "project"
)

// ScopeParts splits the ritual's scope into its kind, one of the Scope constants, and its
// target: a harness's name or a project's owner/repo, "" for global.
func (r Ritual) ScopeParts() (kind, target string) {
	kind, target, _ = strings.Cut(r.Scope, ":")
	return kind, target
}

// RitualAction is what the developer does for a due ritual: an argv, which a rex tab can run,
// or a sentence for a step only a browser can take.
type RitualAction struct {
	Argv []string // the command, or nil
	Text string   // the sentence, or "" for an argv
}

// UnmarshalTOML reads an array of strings as Argv and a string as Text.
func (a *RitualAction) UnmarshalTOML(v any) error {
	switch v := v.(type) {
	case string:
		a.Text = v
	case []any:
		for _, x := range v {
			w, ok := x.(string)
			if !ok {
				return fmt.Errorf("want an array of strings or a string, not an element of type %T", x)
			}
			a.Argv = append(a.Argv, w)
		}
	default:
		return fmt.Errorf("want an array of strings or a string, not %T", v)
	}
	return nil
}

// Duration is a time.Duration written in a file as a string, as "30s".
type Duration time.Duration

// UnmarshalText parses a duration as time.ParseDuration does.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be positive", b)
	}
	*d = Duration(v)
	return nil
}

// Harness is an agent program and how rex starts it: its kind, the process name rex reports
// for it, the command that starts it, and its arguments (ADR 0011). Several harnesses may
// share a kind, told apart by their names and arguments (ADR 0020).
type Harness struct {
	Kind    string   `toml:"kind"`
	Command string   `toml:"command"` // the one word typed to start it; empty means Kind
	Args    []string `toml:"args"`
	// Account is the login the harness draws on, which bosun paces the quota of (ADR 0020);
	// empty means Kind, so every harness of a kind shares one quota. Harnesses of one account
	// share a kind.
	Account string `toml:"account"`
	// Pool narrows an antigravity account to one of its pools, an `agy usage` group's name such
	// as "Gemini Models"; empty counts every pool.
	Pool string `toml:"pool"`
	// TrustFile is the settings file an antigravity harness keeps its trusted folders in: a fresh
	// dispatch adds its checkout there, so agy does not ask about it (package trust). Empty leaves
	// agy to ask.
	TrustFile string `toml:"trust_file"`
}

// TrustFiles is every harness's TrustFile, sorted, each once.
func (c Config) TrustFiles() []string {
	var files []string
	for _, h := range c.Harness {
		if h.TrustFile != "" {
			files = append(files, h.TrustFile)
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// AccountName is the account h draws on: Account, or Kind when it names none.
func (h Harness) AccountName() string {
	if h.Account != "" {
		return h.Account
	}
	return h.Kind
}

// Program is the word typed to start h's agent: Command, or Kind when Command is empty. Neither
// matches an agent: Kind is the process rex reports, and the harness's name, which send gives
// the agent's, says which harness it is (send.HarnessOf).
func (h Harness) Program() string {
	if h.Command != "" {
		return h.Command
	}
	return h.Kind
}

// Prompt is text as h's harness runs it. The note writes a route's command as `/<name>`,
// which claude runs as a skill; omp runs a skill only as `/skill:<name>`, so for kind omp a
// leading `/<name>` becomes that. Text led by a path or an already-qualified command is kept.
func (h Harness) Prompt(text string) string {
	rest, ok := strings.CutPrefix(text, "/")
	if h.Kind != "omp" || !ok {
		return text
	}
	name := rest
	if end := strings.IndexFunc(rest, unicode.IsSpace); end >= 0 {
		name = rest[:end]
	}
	if name == "" || strings.ContainsAny(name, "/:") {
		return text
	}
	return "/skill:" + rest
}

// DefaultTier is the [tiers] key every tier it does not list, and every item with no tier,
// goes to.
const DefaultTier = "default"

// HarnessFor resolves tier, "" for an item with none, to its harness through [tiers], falling
// back to [tiers] default. name is "" when Tiers names no harness for it, as in a Config not
// built by Load.
func (c Config) HarnessFor(tier string) (name string, h Harness) {
	name, ok := c.Tiers[tier]
	if !ok {
		name = c.Tiers[DefaultTier]
	}
	h, ok = c.Harness[name]
	if !ok {
		return "", Harness{}
	}
	return name, h
}

// Projects locates every GitHub repo's checkout by convention, at <Root>/<owner>/<repo>; an
// entry in Repos overrides it. In TOML both live in the projects table: `root` is a string,
// every other key an owner/repo table, and no owner/repo is named root.
type Projects struct {
	Root  string             // projects.root
	Repos map[string]Project // projects."owner/repo", keyed by owner/repo (ADR 0007)
	// PrivateOff is the projects whose private tracker main turned off at startup, by owner/repo,
	// each with why: its remote is not one of the checkout's (ADR 0017). Not a file key.
	PrivateOff map[string]string
}

// Project is one GitHub repo's checkout and session. In an override, an empty field
// keeps the convention.
type Project struct {
	Path      string `toml:"path"`      // checkout
	Workspace string `toml:"workspace"` // workspace label of the project's session
	// Private is the project's private tracker (ADR 0017): its beadwork branch's remote. Nil
	// when the project has none. Load checks the name; main checks the URL (private.Verify).
	Private *private.Config `toml:"private"`
	// Linear is the project's shared tracker when it is a Linear team (ADR 0013), declared once
	// here: bosun reads it through `worklog note projects`. refresh lists the team's issues awaiting triage (ADR 0018), not the
	// repo's. Nil when the project's issues are its repo's.
	Linear *LinearTeam `toml:"linear"`
}

// LinearTeam names the Linear team a project's issues live in.
type LinearTeam struct {
	Team string `toml:"team"` // <workspace>/<TEAM>, such as acme/ENG
	// Project narrows the team to the Linear project of this name, when set. Only bosun uses
	// it, to pick the issues of that project: it reads the mapping through `worklog note
	// projects`. refresh lists the whole team.
	Project *string `toml:"project"`
}

// Project resolves repo, an owner/repo: its checkout is its entry's path, else
// <Root>/<owner>/<repo> ("" when Root is unset); its workspace label is its entry's, or "" for
// the caller to find in rex's live state (spec §9.2).
func (p Projects) Project(repo string) Project {
	pr := p.Repos[repo]
	if pr.Path == "" {
		pr.Path = projects.Checkout(p.Root, repo)
	}
	return pr
}

// Options are Load's inputs, all resolved by main. Every path, here and in the user file, must
// be absolute once `~` is expanded: the package never resolves against the cwd.
type Options struct {
	Home        string // home directory `~` expands to; empty makes any `~` an error
	DefaultPath string // the user file's default path; a missing file there is not an error
	Config      string // --config: replaces DefaultPath, and must exist
	Vault       string // --vault: overrides vault.repo
}

// Defaults returns the built-in configuration, before `~` expansion.
func Defaults() Config {
	return Config{
		Vault:    Vault{Dir: "worklog", Name: "worklog"},
		Dispatch: Dispatch{WorkspaceRoot: "~/.local/share/quartermaster/worklog/workspaces"},
		Harness: map[string]Harness{
			"claude": {Kind: "claude"},
		},
		Tiers:    map[string]string{DefaultTier: "claude"},
		Projects: Projects{Root: projects.DefaultRoot, Repos: map[string]Project{}},
	}
}

// Load layers the defaults, the user file and the flags, then expands `~` in every path.
func Load(opts Options) (Config, error) {
	cfg := Defaults()

	path, required := opts.DefaultPath, false
	if opts.Config != "" {
		path, required = opts.Config, true
	}
	if path != "" && !filepath.IsAbs(path) {
		return Config{}, fmt.Errorf("config file %q is not an absolute path", path)
	}
	if path != "" {
		if err := decodeFile(path, required, &cfg); err != nil {
			return Config{}, err
		}
	}

	if opts.Vault != "" {
		repo, err := expand(opts.Vault, opts.Home)
		if err != nil {
			return Config{}, fmt.Errorf("--vault: %w", err)
		}
		cfg.Vault.Repo = repo
	}

	if err := validateHarnesses(cfg); err != nil {
		return Config{}, err
	}
	if err := validateLinear(cfg); err != nil {
		return Config{}, err
	}
	if err := validateProjectLinear(cfg); err != nil {
		return Config{}, err
	}
	if err := validatePrivate(cfg); err != nil {
		return Config{}, err
	}
	if err := validateRituals(&cfg); err != nil {
		return Config{}, err
	}
	if c := cfg.Review.Command; c != nil && (len(c) == 0 || c[0] == "") {
		return Config{}, errors.New("review.command: the first word is the program, not empty: leave the key out to run no review")
	}
	if err := expandPaths(&cfg, opts.Home); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeFile(path string, required bool, cfg *Config) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		return nil
	}
	if err != nil {
		return err
	}
	// The projects table holds the root string beside owner/repo tables, so it is decoded key
	// by key. vault and dispatch decode into cfg in place, keeping the defaults the file omits;
	// harness and tiers, when the file has them, replace the built-in tables whole.
	file := struct {
		Vault    *Vault                    `toml:"vault"`
		Dispatch *Dispatch                 `toml:"dispatch"`
		Harness  map[string]Harness        `toml:"harness"`
		Tiers    map[string]string         `toml:"tiers"`
		Projects map[string]toml.Primitive `toml:"projects"`
		Linear   map[string]Linear         `toml:"linear"`
		Rituals  []Ritual                  `toml:"rituals"`
		Review   *Review                   `toml:"review"`
	}{Review: &cfg.Review, Vault: &cfg.Vault, Dispatch: &cfg.Dispatch}
	md, err := toml.Decode(string(b), &file)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if md.IsDefined("harness") {
		cfg.Harness = file.Harness
	}
	if md.IsDefined("tiers") {
		cfg.Tiers = file.Tiers
	}
	cfg.Linear = file.Linear
	cfg.Rituals = file.Rituals
	for key, v := range file.Projects {
		if key == "root" {
			if err := md.PrimitiveDecode(v, &cfg.Projects.Root); err != nil {
				return fmt.Errorf("%s: projects.root: %w", path, err)
			}
			continue
		}
		if !validRef(key) {
			return fmt.Errorf("%s: projects.%s: want root or owner/repo", path, strconv.Quote(key))
		}
		var p Project
		if err := md.PrimitiveDecode(v, &p); err != nil {
			return fmt.Errorf("%s: projects.%s: %w", path, strconv.Quote(key), err)
		}
		cfg.Projects.Repos[key] = p
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}
		return fmt.Errorf("%s: unknown key %s", path, strings.Join(names, ", "))
	}
	return nil
}

// reservedHarness is the name of the one harness config had before tiers.
const reservedHarness = "worker"

// validateHarnesses checks the merged harness and tiers tables (ADR 0011): every harness well
// named and of its own kind, and every tier, default included, routed to one of them. A
// harness no tier names is allowed.
func validateHarnesses(cfg Config) error {
	if _, ok := cfg.Harness[reservedHarness]; ok {
		return errors.New("[harness.worker] is gone: name your harnesses and map tiers to them in [tiers]")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		if !validHarnessName(name) {
			return fmt.Errorf("harness.%s: a harness name must match [a-z][a-z0-9_-]*", strconv.Quote(name))
		}
		kind := cfg.Harness[name].Kind
		if kind == "" {
			return fmt.Errorf("harness.%s.kind is not set: name the program it starts", name)
		}
		if cmd := cfg.Harness[name].Command; strings.ContainsFunc(cmd, unicode.IsSpace) {
			return fmt.Errorf("harness.%s.command %q has whitespace: it is one word, and its arguments go in args", name, cmd)
		}
		if p := cfg.Harness[name].Pool; p != "" && kind != quota.KindAntigravity {
			return fmt.Errorf("harness.%s.pool is for an antigravity harness: kind %q has no pools", name, kind)
		}
		if f := cfg.Harness[name].TrustFile; f != "" && kind != quota.KindAntigravity {
			return fmt.Errorf("harness.%s.trust_file is for an antigravity harness: kind %q has none", name, kind)
		}
		if base, k, ok := counterOf(name); ok && k > 1 {
			if _, other := cfg.Harness[base]; other {
				return fmt.Errorf("harness %q reads as agent %q's %d-th: rename one, as an agent's name carries its harness's", name, base, k)
			}
		}
	}
	kinds := map[string]string{} // the kind of each account
	for _, name := range slices.Sorted(maps.Keys(cfg.Harness)) {
		h := cfg.Harness[name]
		if k, ok := kinds[h.AccountName()]; ok && k != h.Kind {
			return fmt.Errorf("harness.%s: account %q is of kind %q, not %q: one login is one program's", name, h.AccountName(), k, h.Kind)
		}
		kinds[h.AccountName()] = h.Kind
	}
	if _, ok := cfg.Tiers[DefaultTier]; !ok {
		return errors.New("[tiers] has no default: every tier it does not list goes there")
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return err
	}
	for _, tier := range slices.Sorted(maps.Keys(cfg.Tiers)) {
		if tier != DefaultTier && !slices.Contains(tiers, tier) {
			return fmt.Errorf("tiers.%s: not a tier; want one of %s", strconv.Quote(tier),
				strings.Join(append([]string{DefaultTier}, tiers...), ", "))
		}
		if _, ok := cfg.Harness[cfg.Tiers[tier]]; !ok {
			return fmt.Errorf("tiers.%s: harness %q is not defined", tier, cfg.Tiers[tier])
		}
	}
	return nil
}

// validateLinear checks every Linear workspace names a command for its key.
func validateLinear(cfg Config) error {
	for _, ws := range slices.Sorted(maps.Keys(cfg.Linear)) {
		if argv := cfg.Linear[ws].APIKeyCommand; len(argv) == 0 || argv[0] == "" {
			return fmt.Errorf("linear.%s.api_key_command is not set: name the command that prints the workspace's API key",
				strconv.Quote(ws))
		}
	}
	return nil
}

// validateProjectLinear checks every project's Linear team is a `<workspace>/<TEAM>` whose
// workspace has a [linear.<workspace>] to hold its key.
func validateProjectLinear(cfg Config) error {
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
		l := cfg.Projects.Repos[repo].Linear
		if l == nil {
			continue
		}
		ws, _, err := tracker.ParseTeam(l.Team)
		if err != nil {
			return fmt.Errorf("projects.%s.linear.team: %w", strconv.Quote(repo), err)
		}
		if l.Project != nil && *l.Project == "" {
			return fmt.Errorf("projects.%s.linear.project is empty: omit it to take every project of the team", strconv.Quote(repo))
		}
		if _, ok := cfg.Linear[ws]; !ok {
			return fmt.Errorf("projects.%s.linear.team: workspace %q needs a [linear.%s] with api_key_command", strconv.Quote(repo), ws, ws)
		}
	}
	return nil
}

// validatePrivate checks every project's private remote is a name that is not origin. Whether
// its URL is origin's needs the checkout, so main asks private.Verify after Load.
func validatePrivate(cfg Config) error {
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
		if p := cfg.Projects.Repos[repo].Private; p != nil {
			if err := p.Validate(); err != nil {
				return fmt.Errorf("projects.%s.private: %w", strconv.Quote(repo), err)
			}
		}
	}
	return nil
}

// validateRituals checks every ritual (ADR 0019): a unique name that makes an item id, a scope
// that names a configured harness or a project, a check to run, an action to show, and a
// positive timeout, which it defaults.
func validateRituals(cfg *Config) error {
	seen := map[string]bool{}
	for i := range cfg.Rituals {
		r := &cfg.Rituals[i]
		at := fmt.Sprintf("rituals[%d]", i)
		if r.Name != "" {
			at = "ritual " + strconv.Quote(r.Name)
		}
		if !note.ValidID(r.Name) {
			return fmt.Errorf("%s: name %q must be a slug: lowercase letters, digits and - only", at, r.Name)
		}
		if seen[r.Name] {
			return fmt.Errorf("%s: the name is used twice", at)
		}
		seen[r.Name] = true
		kind, target := r.ScopeParts()
		switch {
		case r.Scope == ScopeGlobal:
		case kind == ScopeHarness && r.Scope != kind:
			if _, ok := cfg.Harness[target]; !ok {
				return fmt.Errorf("%s: scope %q names no configured harness", at, r.Scope)
			}
		case kind == ScopeProject && r.Scope != kind:
			if !validRef(target) {
				return fmt.Errorf("%s: scope %q: want project:<owner/repo>", at, r.Scope)
			}
		default:
			return fmt.Errorf("%s: scope %q: want global, harness:<name> or project:<owner/repo>", at, r.Scope)
		}
		if len(r.Check) == 0 || r.Check[0] == "" {
			return fmt.Errorf("%s: check is empty: give the argv that tests it, as [\"tool\", \"arg\"]", at)
		}
		if a := r.Action; len(a.Argv) == 0 && strings.TrimSpace(a.Text) == "" || len(a.Argv) > 0 && a.Argv[0] == "" {
			return fmt.Errorf("%s: action is empty: give an argv or a sentence", at)
		}
		if r.Timeout == 0 {
			r.Timeout = Duration(DefaultRitualTimeout)
		}
	}
	return nil
}

// counterOf splits name, a harness name, into the name before a trailing `-<k>` and k, as send
// numbers the agents of one harness: ok is false when name ends in no such number.
func counterOf(name string) (base string, k int, ok bool) {
	i := strings.LastIndexByte(name, '-')
	if i <= 0 {
		return "", 0, false
	}
	k, err := strconv.Atoi(name[i+1:])
	return name[:i], k, err == nil
}

// HarnessesOfKind is the names of the harnesses of kind, sorted.
func (c Config) HarnessesOfKind(kind string) []string {
	var names []string
	for name, h := range c.Harness {
		if h.Kind == kind {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// validHarnessName reports whether name matches [a-z][a-z0-9_-]*, so it fits an agent name.
func validHarnessName(name string) bool {
	return name != "" && rex.NameStart(rune(name[0])) && !strings.ContainsFunc(name, func(r rune) bool { return !rex.NameChar(r) })
}

func expandPaths(cfg *Config, home string) error {
	fields := []struct {
		name string
		p    *string
	}{
		{"vault.repo", &cfg.Vault.Repo},
		{"dispatch.workspace_root", &cfg.Dispatch.WorkspaceRoot},
		{"projects.root", &cfg.Projects.Root},
	}
	for _, f := range fields {
		v, err := expand(*f.p, home)
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		*f.p = v
	}
	for name, h := range cfg.Harness {
		v, err := expand(h.TrustFile, home)
		if err != nil {
			return fmt.Errorf("harness.%s.trust_file: %w", name, err)
		}
		h.TrustFile = v
		cfg.Harness[name] = h
	}
	for key, p := range cfg.Projects.Repos {
		v, err := expand(p.Path, home)
		if err != nil {
			return fmt.Errorf("projects.%s.path: %w", strconv.Quote(key), err)
		}
		p.Path = v
		cfg.Projects.Repos[key] = p
	}
	return nil
}

func expand(p, home string) (string, error) { return projects.Expand(p, home) }

// validRef reports whether key is owner/repo: two non-empty GitHub names joined by one slash.
func validRef(key string) bool {
	owner, repo, ok := strings.Cut(key, "/")
	return ok && validOwner(owner) && validRepo(repo)
}

// validOwner accepts letters, digits and hyphens.
func validOwner(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) })
}

// validRepo also accepts underscores and dots, but not the names "." and "..".
func validRepo(s string) bool {
	return s != "" && s != "." && s != ".." &&
		!strings.ContainsFunc(s, func(r rune) bool { return !nameRune(r) && r != '_' && r != '.' })
}

func nameRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}
