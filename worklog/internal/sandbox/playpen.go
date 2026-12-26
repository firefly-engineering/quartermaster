// Package sandbox prepares a fresh dispatch that runs inside playpen (ADR 0025): the policy,
// generated outside the boundary from the project's trunk, the claude or agy state seeded in the
// profile's agent state directory, an agy run's launch wrapper, and the command line the run's
// tab types.
//
// The toolchain is the closure of the project's devshell, realised and listed with nix and kept,
// with the devshell's PATH, per hash of the trunk's flake.lock; or, by the project's
// sandbox_devshell key or for a project with no flake, the union of devshells from the developer's
// config, each kept by the locked revision its reference resolved to (spec §3). Every worker's run
// also gets the config's `always` devshells behind those, and one with no VCS tool of the project's
// on its devshells' PATH is refused. A reviewer's run gets no devshell, which withholds the project's
// tools and is no barrier to execution: the skill's rule, to read and run nothing, covers the rest.
// Each run has a directory of its own under Dir, holding its policy and, for a worker's, its jj
// (and for a git project, git) config and its GC root for the closure, which refresh removes with
// the run's checkout (Remove).
//
// Like every package but main, this one reads neither the environment nor the cwd: Playpen
// carries the executables' paths, their environment and the directories.
package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// Playpen prepares sandboxed runs. The caller resolves every field.
type Playpen struct {
	Exe string // playpen's path; "" when not found
	Nix string // nix's path; "" when not found
	// Host is jj and git, and the environment playpen and nix run with too, whose PATH the
	// harness's program is looked up on.
	Host hosttools.Tools
	// Dir is the worklog's own sandbox state: the closure cache and the runs' directories. It is
	// outside every root a policy grants.
	Dir string
	// Agents is playpen's directory of agent state directories, <playpen state>/agents: the
	// profile's claude state is seeded under it.
	Agents string
	// Home is the developer's home directory, whose .claude/CLAUDE.md and .claude/skills are
	// copied into the profile's state.
	Home string
	// System is the nix system the devshell is built for; "" is this host's.
	System string
}

// Run is one sandboxed run.
type Run struct {
	Repo     string   // the project, owner/repo
	Project  string   // the project's main checkout, whose trunk the policy is generated from
	Checkout string   // the run's checkout, granted read-write, where the tab starts
	Name     string   // the checkout's name, which keys the run's directory
	Program  string   // the harness's program, a path or a name looked up on PATH
	Args     []string // the harness's arguments, then its sandbox_args, then the channel's
	Account  config.Account
	// Kind is the harness's kind: quota.KindAntigravity runs agy, under playpen's agy kind and a
	// profile of its own (AgyProfile); any other runs claude.
	Kind string
	// Harness and AccountName name the harness and its account: an agy run removes the login the
	// account kept under the removed `worklog sandbox login`, if it is still there.
	Harness, AccountName string
	// Toolchain is the harness's sandbox_toolchain, granted read-only beside its program.
	Toolchain []string
	// Devshells is the project's sandbox_devshell key as flake references (config.DevshellRefs),
	// which win over its own flake; Library is the developer's [sandbox_devshell] table, which a
	// project with neither picks from by the markers at its trunk's root (devshells).
	Devshells []string
	Library   map[string]config.Devshell
	// Shared is true when Checkout is a jj workspace of Project (sandbox_checkout = "workspace"):
	// Project's store, .jj/repo and a colocated .git, is granted read-write too, never its
	// working copy.
	Shared bool
	// Review is the directory of a reviewer's run (the review stage), ReviewDir, "" for a worker's.
	// A reviewer's run is granted Checkout read-only and Review read-write, starts there, has no
	// GitHub route and no devshell, and runs under ReviewProfile, whose agent state and home no
	// worker reaches.
	Review string
	// ReadOnly are further directories a worker's run is granted read-only, as a rework's first
	// checkout.
	ReadOnly []string
}

// DiffFile is the changes under review in a reviewer's directory (ReviewDir), written before the
// reviewer starts.
const DiffFile = "diff.patch"

// AnsweredFile is, in the directory of a run's final reviewer, the recommendations of the rounds
// before it with their answers.
const AnsweredFile = "answered.json"

// DocsDir is the directory in a reviewer's directory holding the project's design documents as
// trunk has them, at their paths in the repository.
const DocsDir = "design"

// Profile is the playpen profile and workspace of repo's runs: qm-<owner>-<repo>.
func Profile(repo string) string { return "qm-" + strings.Replace(repo, "/", "-", 1) }

// ReviewProfile is the playpen profile and workspace of repo's reviewers: Profile's, with
// -review. A reviewer never shares a worker's agent state or home, which a worker writes.
func ReviewProfile(repo string) string { return Profile(repo) + "-review" }

// AgyProfile is profile's counterpart for an agy run: claude's and agy's agent state cannot
// share a profile, since playpen's agy kind sets HOME (ADR 0025).
func AgyProfile(profile string) string { return profile + "-" + agyAgent }

// ReviewDir is the directory a reviewer of the run of repo called name reads its diff from and
// writes its recommendations in, under dir: inside the run's directory, beside, never above, the review's
// own policy.
func ReviewDir(dir, repo, name string) string {
	return filepath.Join(RunDir(dir, repo, name), "review", "work")
}

// RunDir is the directory of the run of repo whose checkout is called name, under dir.
func RunDir(dir, repo, name string) string {
	owner, r, _ := strings.Cut(repo, "/")
	return filepath.Join(dir, "runs", owner, r, name)
}

// Remove deletes the directory of a finished run, its policy and its GC root with it. A run
// that has none is not an error.
func Remove(dir, repo, name string) error { return os.RemoveAll(RunDir(dir, repo, name)) }

// shared reports whether r is granted the main checkout's store: a worker's run in a workspace.
func (r Run) shared() bool { return r.Shared && r.Review == "" }

// agy reports whether r runs agy, under playpen's agy kind; any other kind runs claude.
func (r Run) agy() bool { return r.Kind == quota.KindAntigravity }

// profile is r's playpen profile and workspace: Profile's, ReviewProfile's for a reviewer, and
// AgyProfile's of either for an agy run.
func (r Run) profile() string {
	profile := Profile(r.Repo)
	if r.Review != "" {
		profile = ReviewProfile(r.Repo)
	}
	if r.agy() {
		profile = AgyProfile(profile)
	}
	return profile
}

// Prepare generates r's policy, checks it with playpen, seeds the profile's agent state (claude's,
// or agy's, with its launch wrapper) and returns the command line that launches the agent:
// playpen, then its arguments. An agy run also removes the account's old kept login. Hold Lock
// around it and the launch.
func (p Playpen) Prepare(ctx context.Context, r Run) ([]string, error) {
	if p.Exe == "" {
		return nil, errors.New("playpen not found: install it, or set playpen.command")
	}
	if p.Dir == "" || p.Agents == "" {
		return nil, errors.New("no state directory for the sandbox's policy: set HOME or XDG_STATE_HOME")
	}
	if r.shared() {
		if err := p.CheckShared(); err != nil {
			return nil, err
		}
	}
	agy := r.agy()
	if agy {
		// A login the removed `worklog sandbox login` kept is a real Google refresh token.
		old, err := oldLogin(p.Agents, r.AccountName)
		if err != nil {
			return nil, err
		}
		if err := os.RemoveAll(old); err != nil {
			return nil, fmt.Errorf("removing the old kept login of account %s: %w", r.AccountName, err)
		}
	}
	exe, err := lookPath(r.Program, p.Host.Env)
	if err != nil {
		return nil, err
	}
	jjRepo := isJJ(r.Project)
	run, profile := RunDir(p.Dir, r.Repo, r.Name), r.profile()
	if r.Review != "" {
		run = filepath.Dir(r.Review)
	}
	if err := os.MkdirAll(run, 0o755); err != nil {
		return nil, err
	}
	// A reviewer reviews by reading (spec §9.2), so the project's devshell tools are withheld. That
	// is no barrier to execution, since the shell and the OS's own tools still run: the skill's rule
	// covers the rest (ADR 0029). It commits nothing, so it needs no identity.
	var cl closureOf
	var jjConfig, gitConfig string
	if r.Review == "" {
		if cl, err = p.toolchain(ctx, r, run, jjRepo); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Repo, err)
		}
		name, email, err := p.identity(ctx, r.Project, run, jjRepo)
		if err != nil {
			return nil, err
		}
		if jjConfig, err = writeJJConfig(filepath.Join(run, "jj.toml"), name, email); err != nil {
			return nil, err
		}
		if !jjRepo {
			if gitConfig, err = writeGitConfig(filepath.Join(run, "gitconfig"), name, email); err != nil {
				return nil, err
			}
		}
	}
	launch, wrapDir := exe, ""
	if agy {
		if launch, err = writeWrapper(run, exe); err != nil {
			return nil, err
		}
		wrapDir = wrapperDir(run)
	}
	if r.shared() {
		if err := p.protect(ctx, r); err != nil {
			return nil, err
		}
	}
	doc, err := policy(profile, r, cl, exe, wrapDir, jjConfig, gitConfig)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(run, "policy.yaml")
	if err := writeFile(file, doc, 0o444); err != nil {
		return nil, err
	}
	if _, err := p.run(ctx, "playpen", hosttools.Program(p.Exe, p.Host.Env), "", "check", "--policy", file); err != nil {
		return nil, fmt.Errorf("the generated policy %s: %w", file, err)
	}
	agent := "claude"
	if agy {
		agent = agyAgent
		if err := p.seedAgy(geminiDir(p.Agents, profile), cmp.Or(r.Review, r.Checkout)); err != nil {
			return nil, fmt.Errorf("seeding the agy state of %s: %w", profile, err)
		}
	} else if err := p.seed(filepath.Join(p.Agents, profile, "claude"), r.Args); err != nil {
		return nil, fmt.Errorf("seeding the claude state of %s: %w", profile, err)
	}
	return append([]string{p.Exe, "run", "--policy", file, "--profile", profile, "--agent", agent, "--", launch}, r.Args...), nil
}

// toolchain is the union of the devshells of r, a worker's run, each with a GC root in run, the
// run's directory. A union with no VCS tool of the project's on its PATH is refused.
func (p Playpen) toolchain(ctx context.Context, r Run, run string, jjRepo bool) (closureOf, error) {
	rev, show, err := p.trunk(ctx, r.Project, jjRepo)
	if err != nil {
		return closureOf{}, err
	}
	shells, err := devshells(r, rev, show)
	if err != nil {
		return closureOf{}, err
	}
	var cl closureOf
	for i, sh := range shells {
		root := filepath.Join(run, "gcroot")
		if i > 0 {
			root += "-" + strconv.Itoa(i)
		}
		c, err := p.closure(ctx, r, rev, sh, root)
		if err != nil {
			return closureOf{}, fmt.Errorf("the devshell's closure: %w", err)
		}
		cl = cl.union(c)
	}
	// A clone is a git repository whatever the project is.
	var vcs []string
	if jjRepo {
		vcs = append(vcs, "jj")
	}
	if fi, err := os.Stat(filepath.Join(r.Checkout, ".git")); !jjRepo || err == nil && fi.IsDir() {
		vcs = append(vcs, "git")
	}
	if tool := missingTool(cl.PATH, vcs); tool != "" {
		return closureOf{}, fmt.Errorf("no %s in the run's devshells: mark a [sandbox_devshell.<name>] entry that holds it `always = true`", tool)
	}
	return cl, nil
}

// isJJ reports whether project is a jj repository (it has a .jj directory).
func isJJ(project string) bool {
	fi, err := os.Stat(filepath.Join(project, ".jj"))
	return err == nil && fi.IsDir()
}

// trunk is the project's trunk commit, and show, which reads a file of it: never the working copy.
func (p Playpen) trunk(ctx context.Context, project string, jjRepo bool) (rev string, show func(string) (string, error), err error) {
	show = func(file string) (string, error) {
		return p.run(ctx, "git", p.Host.Git, project, "-C", project, "show", rev+":"+file)
	}
	if jjRepo {
		jj := func(args ...string) (string, error) {
			return p.run(ctx, "jj", p.Host.JJ, project, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		}
		rev, err = jj("log", "-r", "trunk()", "--no-graph", "-T", "commit_id")
		show = func(file string) (string, error) { return jj("file", "show", "-r", rev, file) }
	} else {
		rev, err = p.run(ctx, "git", p.Host.Git, project, "-C", project, "rev-parse", "--verify", "refs/remotes/origin/HEAD^{commit}")
	}
	if err != nil {
		return "", nil, fmt.Errorf("finding trunk: %w", err)
	}
	return strings.TrimSpace(rev), show, nil
}

// shell is one devshell a run gets: a flake reference from the config, or, when ref is "", the
// project's own flake at trunk, with its flake.lock.
type shell struct {
	ref  string
	lock []byte
}

// devshells is r's devshells at trunk rev, whose files show reads (spec §3): the picked ones,
// then every library entry marked always that was not picked, in name order.
func devshells(r Run, rev string, show func(string) (string, error)) ([]shell, error) {
	out, err := picked(r, rev, show)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(r.Library)) {
		d := r.Library[name]
		if d.Always && !slices.ContainsFunc(out, func(s shell) bool { return s.ref == d.Flake }) {
			out = append(out, shell{ref: d.Flake})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no flake.nix at trunk %.12s, and no devshell for it: set the project's sandbox_devshell key, or declare a [sandbox_devshell.<name>] table its markers match", rev)
	}
	return out, nil
}

// picked is the devshells r was picked, first match: the project's sandbox_devshell key; its own
// flake; the library's entries one of whose markers is a file at the trunk's root; the entries
// with no markers. Library entries come in name order. It may be none.
func picked(r Run, rev string, show func(string) (string, error)) ([]shell, error) {
	var out []shell
	for _, ref := range r.Devshells {
		out = append(out, shell{ref: ref})
	}
	if len(out) > 0 {
		return out, nil
	}
	if _, err := show("flake.nix"); err == nil {
		lock, err := show("flake.lock")
		if err != nil {
			return nil, fmt.Errorf("no flake.lock at trunk %.12s: %w", rev, err)
		}
		return []shell{{lock: []byte(lock)}}, nil
	}
	var bare []shell
	for _, name := range slices.Sorted(maps.Keys(r.Library)) {
		d := r.Library[name]
		if len(d.Markers) == 0 {
			bare = append(bare, shell{ref: d.Flake})
		} else if slices.ContainsFunc(d.Markers, func(m string) bool { _, err := show(m); return err == nil }) {
			out = append(out, shell{ref: d.Flake})
		}
	}
	if len(out) == 0 {
		out = bare
	}
	return out, nil
}

// closureOf is a devshell's realised inputs: its output, every store path of its closure, and
// its PATH.
type closureOf struct {
	Out   string   `json:"out"`
	Paths []string `json:"paths"`
	PATH  string   `json:"path"`
}

// union is c with o's store paths it lacks added and o's PATH after its own.
func (c closureOf) union(o closureOf) closureOf {
	for _, p := range o.Paths {
		if !slices.Contains(c.Paths, p) {
			c.Paths = append(c.Paths, p)
		}
	}
	if c.PATH == "" {
		c.PATH = o.PATH
	} else if o.PATH != "" {
		c.PATH += ":" + o.PATH
	}
	c.Out = cmp.Or(c.Out, o.Out)
	return c
}

// missingTool is the first of tools that no directory of path, the system's left out, holds as
// an executable; "" when each has one. The system's git is Apple's shim on macOS, which fails
// inside the sandbox.
func missingTool(path string, tools []string) string {
	system := filepath.SplitList(hostPath)
	dirs := slices.DeleteFunc(filepath.SplitList(path), func(dir string) bool {
		return !filepath.IsAbs(dir) || slices.Contains(system, filepath.Clean(dir))
	})
	for _, tool := range tools {
		if !slices.ContainsFunc(dirs, func(dir string) bool {
			fi, err := os.Stat(filepath.Join(dir, tool))
			return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
		}) {
			return tool
		}
	}
	return ""
}

// closure is the closure of devshell sh, with a GC root at root. The project's own flake at rev is
// cached by the hash of its lock; a reference is resolved by nix and cached by the locked
// revision it resolved to, when it has one (a rev or a narHash).
func (p Playpen) closure(ctx context.Context, r Run, rev string, sh shell, root string) (closureOf, error) {
	nix := func(args ...string) (string, error) {
		return p.run(ctx, "nix", hosttools.Program(p.Nix, p.Host.Env), p.Dir, args...)
	}
	system := p.system()
	var flake, cache string
	if sh.ref == "" {
		sum := sha256.Sum256(sh.lock)
		owner, repo, _ := strings.Cut(r.Repo, "/")
		cache = filepath.Join(p.Dir, "closures", owner, repo, hex.EncodeToString(sum[:])+".json")
		flake = (&url.URL{Scheme: "git+file", Path: r.Project, RawQuery: "rev=" + rev}).String() + "#devShells." + system + ".default"
	} else {
		ref, attr, _ := strings.Cut(sh.ref, "#")
		out, err := nix("flake", "metadata", "--quiet", "--json", ref)
		if err != nil {
			return closureOf{}, fmt.Errorf("resolving %s: %w", sh.ref, err)
		}
		var m struct {
			URL    string                     `json:"url"`
			Locked map[string]json.RawMessage `json:"locked"`
		}
		if err := json.Unmarshal([]byte(out), &m); err != nil || m.URL == "" {
			return closureOf{}, fmt.Errorf("resolving %s: nix flake metadata gave no locked url: %v", sh.ref, err)
		}
		flake = m.URL + "#devShells." + system + "." + cmp.Or(attr, "default")
		if m.Locked["rev"] != nil || m.Locked["narHash"] != nil {
			locked, err := json.Marshal(m.Locked) // map keys sorted: one key per locked revision
			if err != nil {
				return closureOf{}, err
			}
			sum := sha256.Sum256(append(locked, "#"+flake...))
			cache = filepath.Join(p.Dir, "closures", "ref", hex.EncodeToString(sum[:])+".json")
		}
	}
	var c closureOf
	if b, err := os.ReadFile(cache); cache != "" && err == nil && json.Unmarshal(b, &c) == nil && c.Out != "" {
		// A closure collected since it was cached is built again below.
		if _, err := nix("build", "--quiet", "--out-link", root, c.Out); err == nil {
			return c, nil
		}
	}
	out, err := nix("build", "--quiet", "--out-link", root, "--print-out-paths", flake+".inputDerivation")
	if err != nil {
		return closureOf{}, err
	}
	c = closureOf{Out: strings.TrimSpace(out)}
	paths, err := nix("path-info", "--quiet", "-r", c.Out)
	if err != nil {
		return closureOf{}, err
	}
	c.Paths = strings.Fields(paths)
	env, err := nix("print-dev-env", "--quiet", "--json", flake)
	if err != nil {
		return closureOf{}, err
	}
	var dev struct {
		Variables map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"variables"`
	}
	if err := json.Unmarshal([]byte(env), &dev); err != nil {
		return closureOf{}, fmt.Errorf("nix print-dev-env: %w", err)
	}
	if err := json.Unmarshal(dev.Variables["PATH"].Value, &c.PATH); err != nil {
		return closureOf{}, fmt.Errorf("nix print-dev-env: the devshell has no PATH: %w", err)
	}
	if cache == "" {
		return c, nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		return closureOf{}, err
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		return closureOf{}, err
	}
	return c, writeFile(cache, b, 0o644)
}

// hostSystem is this host's nix system, as aarch64-darwin.
func hostSystem() string {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	return cmp.Or(arch, runtime.GOARCH) + "-" + runtime.GOOS
}

// identity reads the developer's user.name and user.email from jj. A jj project queries the
// repository so repo-scoped config applies. A git project (no .jj) queries jj's user config
// outside any repository (in runDir), rather than git's config, because the publisher publishes
// git projects through its own jj repository in the state directory and signs and sets authorship
// with the developer's jj user identity (ADR 0025).
func (p Playpen) identity(ctx context.Context, project, runDir string, jjRepo bool) (name, email string, err error) {
	get := func(key string) (string, error) {
		var v string
		var err error
		if jjRepo {
			v, err = p.run(ctx, "jj", p.Host.JJ, project, "-R", project, "--ignore-working-copy", "config", "get", key)
		} else {
			v, err = p.run(ctx, "jj", p.Host.JJ, runDir, "config", "get", key)
		}
		if err != nil {
			return "", fmt.Errorf("the jj identity of a sandboxed run: %w", err)
		}
		return strings.TrimSpace(v), nil
	}
	if name, err = get("user.name"); err != nil {
		return "", "", err
	}
	if email, err = get("user.email"); err != nil {
		return "", "", err
	}
	return name, email, nil
}

// writeJJConfig writes the run's read-only jj config at path: the developer's identity and
// unsigned commits, since no key is reachable inside.
func writeJJConfig(path, name, email string) (string, error) {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(map[string]any{
		"user":    map[string]string{"name": name, "email": email},
		"signing": map[string]string{"behavior": "drop"},
	}); err != nil {
		return "", err
	}
	return path, writeFile(path, b.Bytes(), 0o444)
}

// gitEscaper escapes the characters git-config(1) interprets inside a double-quoted value; UTF-8
// passes through verbatim.
var gitEscaper = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
	"\t", `\t`,
	"\b", `\b`,
)

// writeGitConfig writes the run's read-only git config at path: the developer's identity and
// unsigned commits, since no key is reachable inside.
func writeGitConfig(path, name, email string) (string, error) {
	body := fmt.Sprintf("[user]\n\tname = \"%s\"\n\temail = \"%s\"\n[commit]\n\tgpgsign = false\n",
		gitEscaper.Replace(name), gitEscaper.Replace(email))
	return path, writeFile(path, []byte(body), 0o444)
}

// The policy document's tables (playpen docs/spec.md §10.3), the ones quartermaster writes.
type (
	document struct {
		Version    int                  `yaml:"version"`
		Minters    map[string]minter    `yaml:"minters,omitempty"`
		Workspaces map[string]workspace `yaml:"workspaces"`
		Profiles   map[string]profile   `yaml:"profiles"`
	}
	minter struct {
		Command []string `yaml:"command,flow"`
	}
	workspace struct {
		Roots []root          `yaml:"roots"`
		Areas map[string]area `yaml:"areas,omitempty"`
	}
	root struct {
		Path    string      `yaml:"path"`
		Mode    string      `yaml:"mode,omitempty"`
		Exclude []exclusion `yaml:"exclude,omitempty"`
	}
	exclusion struct {
		Path    string   `yaml:"path"`
		Classes []string `yaml:"classes,flow"`
	}
	area struct {
		Lifetime    string `yaml:"lifetime"`
		Concurrency string `yaml:"concurrency"`
	}
	profile struct {
		Workspaces  []string `yaml:"workspaces,flow"`
		Toolchain   []root   `yaml:"toolchain"`
		Env         env      `yaml:"env"`
		Credentials []route  `yaml:"credentials,omitempty"`
	}
	env struct {
		Set map[string]any `yaml:"set"`
	}
	route struct {
		Host       string   `yaml:"host"`
		PathPrefix string   `yaml:"path_prefix"`
		Minter     string   `yaml:"minter"`
		Delivery   delivery `yaml:"delivery"`
		Answer     string   `yaml:"answer,omitempty"`
	}
	delivery struct {
		Env string `yaml:"env"`
	}
)

// areaRef is playpen's `!area <workspace>/<area>`: the path of a provisioned area.
type areaRef string

func (a areaRef) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!area", Value: string(a)}, nil
}

// The minters' names in the policy.
const (
	modelMinter  = "model"
	githubMinter = "github"
)

// hostPath is what follows the devshells' PATH, and all of a reviewer's: the OS's own directories,
// which the floor grants.
const hostPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// roots are the directories r's policy grants, read-write: its checkout, and for a workspace
// the store it shares with the main checkout, less what git and jj run programs from
// (gitExclusions, jjExclusions). A reviewer's are its checkout, read-only, and its
// own directory.
func (r Run) roots() []root {
	if r.Review != "" {
		return []root{{Path: r.Checkout, Mode: "read"}, {Path: r.Review, Mode: "readwrite"}}
	}
	roots := []root{{Path: r.Checkout, Mode: "readwrite"}}
	for _, p := range r.ReadOnly {
		roots = append(roots, root{Path: p, Mode: "read"})
	}
	if !r.shared() {
		return roots
	}
	store := func(path string, excluded []string) {
		s := root{Path: path, Mode: "readwrite"}
		for _, x := range excluded {
			s.Exclude = append(s.Exclude, exclusion{Path: x, Classes: []string{"write"}})
		}
		roots = append(roots, s)
	}
	repo := filepath.Join(r.Project, ".jj", "repo")
	store(repo, jjExclusions(repo))
	if git := filepath.Join(r.Project, ".git"); isDir(git) {
		store(git, gitExclusions(git))
	}
	return roots
}

// policy is the policy of run r under profile name: the run's checkout as the root, with the
// main checkout's store when the run is a workspace of it (Run.roots), the closure c, empty for a
// reviewer, the harness's executable exe, its extra toolchain and the generated identity configs
// as the toolchain, a shared home area, the environment, and the model-API and GitHub routes with
// the account's minters. gitConfig is empty for a jj project, leaving its policy unchanged. A
// reviewer's has neither identity config, both empty, and no GitHub route: it reads the run as
// data. An agy run has no home area, no HOME, which playpen's
// agy kind sets, its launch wrapper's directory wrapDir in the toolchain, and agy's five routes
// on the session phantom (agyRoutes) with the account's model minter.
func policy(name string, r Run, c closureOf, exe, wrapDir, jjConfig, gitConfig string) ([]byte, error) {
	agy := r.agy()
	toolchain := make([]root, 0, len(c.Paths)+len(r.Toolchain)+4)
	for _, p := range c.Paths {
		toolchain = append(toolchain, root{Path: p})
	}
	toolchain = append(toolchain, root{Path: exe})
	for _, p := range r.Toolchain {
		toolchain = append(toolchain, root{Path: p})
	}
	if wrapDir != "" {
		toolchain = append(toolchain, root{Path: wrapDir})
	}
	path := hostPath
	if c.PATH != "" {
		path = c.PATH + ":" + hostPath
	}
	minters, routes := map[string]minter{}, []route(nil)
	if agy {
		minters[agyMinter] = minter{Command: r.Account.ModelMinter}
		routes = append(routes, agyRoutes...)
	} else {
		minters[modelMinter] = minter{Command: r.Account.ModelMinter}
		routes = append(routes, route{Host: "api.anthropic.com", PathPrefix: "/", Minter: modelMinter, Delivery: delivery{Env: "CLAUDE_CODE_OAUTH_TOKEN"}})
	}
	if r.Review == "" {
		minters[githubMinter] = minter{Command: r.Account.GitHubMinter}
		routes = append(routes, route{Host: "api.github.com", PathPrefix: "/", Minter: githubMinter, Delivery: delivery{Env: "GH_TOKEN"}})
	}
	envSet := map[string]any{
		"PATH":                path,
		"GIT_CONFIG_NOSYSTEM": "1",
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"JJ_PAGER":            "cat",
		"GH_PAGER":            "cat",
		"GH_PROMPT_DISABLED":  "1",
	}
	var areas map[string]area
	if !agy {
		envSet["HOME"] = areaRef(name + "/home")
		areas = map[string]area{"home": {Lifetime: "persistent", Concurrency: "shared"}}
	}
	if jjConfig != "" {
		toolchain = append(toolchain, root{Path: jjConfig})
		envSet["JJ_CONFIG"] = jjConfig
	}
	if gitConfig != "" {
		toolchain = append(toolchain, root{Path: gitConfig})
		envSet["GIT_CONFIG_GLOBAL"] = gitConfig
	}
	doc := document{
		Version: 1,
		Minters: minters,
		Workspaces: map[string]workspace{name: {
			Roots: r.roots(),
			Areas: areas,
		}},
		Profiles: map[string]profile{name: {
			Workspaces:  []string{name},
			Toolchain:   toolchain,
			Env:         env{Set: envSet},
			Credentials: routes,
		}},
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return b.Bytes(), enc.Close()
}

// bypassFlags are claude's arguments that start it with every permission bypassed, which asks
// for a consent on first use.
var bypassFlags = []string{"--dangerously-skip-permissions", "--permission-mode=bypassPermissions"}

// bypasses reports whether args start claude with permissions bypassed.
func bypasses(args []string) bool {
	for i, a := range args {
		if slices.Contains(bypassFlags, a) || a == "--permission-mode" && i+1 < len(args) && args[i+1] == "bypassPermissions" {
			return true
		}
	}
	return false
}

// seed readies the claude state directory dir for an unattended first run: onboarding marked
// done in .claude.json, keeping what claude wrote there; quartermaster's own settings.json, with
// the bypass consent only when args ask for that mode; and the developer's CLAUDE.md, as a rule,
// since playpen writes the directory's CLAUDE.md, and skills, copied through their symlinks.
func (p Playpen) seed(dir string, args []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := setTrue(filepath.Join(dir, ".claude.json"), 0o600, "hasCompletedOnboarding"); err != nil {
		return err
	}
	settings := map[string]bool{}
	if bypasses(args) {
		settings["skipDangerousModePermissionPrompt"] = true
	}
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(dir, "settings.json"), b, 0o644); err != nil {
		return err
	}
	if p.Home == "" {
		return nil
	}
	rule := filepath.Join(dir, "rules", "developer.md")
	if err := refresh(filepath.Join(p.Home, ".claude", "CLAUDE.md"), rule); err != nil {
		return err
	}
	return refresh(filepath.Join(p.Home, ".claude", "skills"), filepath.Join(dir, "skills"))
}

// setTrue sets keys to true in the JSON object of file, created with mode perm when missing,
// keeping every other key.
func setTrue(file string, perm fs.FileMode, keys ...string) error {
	state := map[string]json.RawMessage{}
	switch b, err := os.ReadFile(file); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &state); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if state == nil {
			return fmt.Errorf("%s: want a JSON object, not null", file)
		}
	}
	for _, k := range keys {
		state[k] = json.RawMessage("true")
	}
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(file, b, perm)
}

// refresh replaces dst with a copy of src, symlinks dereferenced; a src that is gone removes dst.
func refresh(src, dst string) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return copyTree(src, dst)
}

// copyTree copies src to dst through every symlink. Hidden entries, as a .trash, are left out.
func copyTree(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, fi.Mode().Perm()|0o200)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Refusal is playpen's refusal line on screen, the last one, "" when it shows none: playpen
// exits 125 and writes one line, `playpen: refusal.<kind>: <text> — run <id>`.
func Refusal(screen []byte) string {
	var line string
	for _, l := range strings.Split(string(screen), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "playpen: refusal.") {
			line = l
		}
	}
	return line
}

// lookPath is name's absolute path: name itself when it holds a slash, else the first
// executable of that name on env's PATH.
func lookPath(name string, env []string) (string, error) {
	if strings.ContainsRune(name, '/') {
		return name, nil
	}
	for _, dir := range filepath.SplitList(pathOf(env)) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found on PATH: a sandboxed run names its program by its absolute path", name)
}

// pathOf is env's PATH, the last one set.
func pathOf(env []string) string {
	var path string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	return path
}

// writeFile writes b to path through a temporary file renamed into place, with mode perm, so a
// read-only file can be written again.
func writeFile(path string, b []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone once renamed
	if _, err := tmp.Write(b); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// run runs bin, named what in errors, with args in dir, and returns its stdout.
func (p Playpen) run(ctx context.Context, what string, bin hosttools.Exec, dir string, args ...string) (string, error) {
	if bin == nil {
		return "", fmt.Errorf("%s not found on PATH", what)
	}
	out, err := bin(ctx, dir, args...)
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return "", fmt.Errorf("%s %s: %s", what, strings.Join(args[:min(len(args), 3)], " "), exit.Message())
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	return string(out), nil
}
