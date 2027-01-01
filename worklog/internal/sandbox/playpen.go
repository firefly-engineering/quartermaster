// Package sandbox is playpen's kind of environment, and the host's (ADR 0025, ADR 0032): it
// prepares a fresh dispatch that runs inside playpen—the policy generated outside the boundary
// from the project's trunk, `playpen check`, the claude or agy state seeded in the profile's
// agent state directory (claude's, or an antigravity run's own profile with its checkout trusted
// and no login), an agy run's launch wrapper, and the `playpen run` command line the run's tab
// types.
//
// The toolchain is the closure of the project's devshell, realised and listed with nix and kept,
// with the devshell's PATH, per hash of the trunk's flake.lock; or, by the project's
// sandbox_devshell key or its trunk's root markers for a project with no flake, the union of
// devshells from the developer's config (devshells), each kept by the locked revision its
// reference resolved to (spec §3). On another machine the first is never built by a run's launch, but ahead
// of it by `worklog environment prepare --machine` (prepareShell), with a GC root of its own. Every worker's run also gets the config's `always` devshells
// behind those, and one with no `jj` or `git` of the project's on its devshells' PATH is refused.
// A reviewer's run gets no devshell. Each run has a directory of its own under Dir, holding its
// policy and, for a worker's, its jj (and for a git project, git) config and its GC root for the
// closure, which refresh removes with the run's checkout (Remove).
//
// File roles: environment.go exposes [Environments], all that main calls of it (one per playpen
// or host environment of the config, over [New]; main adds vm's to them), and writes the files a
// stage is given; collect.go reads the commits and files a run leaves as hostile input, with
// nothing of its clone's run; away.go is the bare host of another machine, its launch with minted tokens
// (mint.go) in a file there, and the collection by bundle and the removal of a run there, which a playpen's
// on another machine shares; tokens.go hands the tokens of a playpen's run there over in files and renews them; store.go builds a workspace run's write exclusions on the shared
// store, macOS only; agy.go runs antigravity on playpen's session phantom (its five routes, the
// generated launch wrapper that writes the phantom into agy's login file, the removal of a login
// an earlier version kept, and Lock, one launch of a profile at a time until its first status);
// needs.go asks the nix store what a program needs, which a launch is granted too, and reads what a script runs;
// preflight.go checks what a playpen launch lacks on the PATH of the run's machine, and of its minters on
// this one's, reached through the environment's
// Preflight (dispatch.launch runs it before starting any new agent—a fresh dispatch, a rework, a
// review, a response—`worklog preflight` and the `preflight` tool report it, and bosun's tick
// holds the failing harness's work, but for what only a reviewer would lack, via
// bosun/internal/dispatch/preflight.go, docs/bosun.md, "Preflight"). Everything else here is
// playpen's own, which other packages name in tests alone.
// contained.go is the environment of kind container (ADR 0037): a playpen's run whose agent playpen starts in a Docker
// container, from what package container keeps.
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

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Playpen prepares sandboxed runs. The caller resolves every field.
type Playpen struct {
	Exe string // playpen's path; "" when not found
	Nix string // nix's path; "" when not found
	// Host is the main machine's jj and git, and the environment playpen and nix run with there, whose
	// PATH the harness's program is looked up on. A run on another Machine is prepared with its own.
	Host hosttools.Tools
	// Machine is the run's machine, where all of Prepare happens but its locks and the staged copy of
	// the developer's files; nil is the main one, with Host's programs. Exe, Nix, Dir, Agents and a
	// Run's paths but Project are on it. One that is set needs Local and System too, and its runs share no
	// store.
	Machine machine.Machine
	// Dir is the worklog's own sandbox state: the closure cache and the runs' directories. It is
	// outside every root a policy grants.
	Dir string
	// Local is a directory of the main machine, for the locks and for what is on its way to or from Machine; ""
	// is Dir, for when that is the main one.
	Local string
	// Agents is playpen's directory of agent state directories, <playpen state>/agents: the
	// profile's claude state is seeded under it.
	Agents string
	// Home is the developer's home directory, on the main machine, whose .claude/CLAUDE.md and .claude/skills are
	// copied into the profile's state.
	Home string
	// System is the nix system the devshell is built for, the run's machine's; "" is this host's.
	System string
}

// Run is one sandboxed run.
type Run struct {
	Repo     string         // the project, owner/repo
	Project  string         // the project's main checkout, on the main machine, whose trunk the policy is generated from
	Checkout string         // the run's checkout, granted read-write, where the tab starts
	Name     string         // the checkout's name, which keys the run's directory
	Program  string         // the harness's program, a path or a name looked up on PATH
	Args     []string       // the harness's arguments, then its sandbox_args, then the channel's
	Account  config.Account // its github_minter runs under the project's GitHub identity already
	// GitHubMinter names the program of that github_minter in an error, "" for its first word.
	GitHubMinter string
	// Kind is the harness's kind: quota.KindAntigravity runs agy, under playpen's agy kind and a
	// profile of its own (AgyProfile); any other runs claude.
	Kind string
	// Harness and AccountName name the harness and its account: an agy run removes the login the
	// account kept under the removed `worklog sandbox login`, if it is still there.
	Harness, AccountName string
	// Toolchain is the harness's sandbox_toolchain, granted read-only beside its program.
	Toolchain []string
	// NoNix is true when the run's machine declares no nix: what Program and Toolchain need of its store is then
	// not asked (storeNeeds).
	NoNix bool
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
	// Tokens is the directory on the run's machine of its minted tokens, a file for each credential route,
	// for a run on another machine than the main one, whose policy names no minter of Account. "" has the
	// policy name those.
	Tokens string
	// Contained is what a run in a container starts from (contained.go), nil for one in playpen's own sandbox. Program,
	// Toolchain and the devshells are then of no use.
	Contained *contained
}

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

// ready refuses a p that lacks what every run is prepared with. It is asked before anything is written,
// on either machine: without Local, what is the main one's would be put at a path of the other's.
func (p Playpen) ready() error {
	switch {
	case p.Dir == "" || p.Agents == "":
		return errNoState
	case p.Exe == "":
		return errors.New("playpen not found: install it, or set playpen.command")
	case p.Machine != nil && (p.Local == "" || p.System == ""):
		return errors.New("a run on another machine needs a directory of this one, and that machine's system")
	}
	return nil
}

// Prepare generates r's policy, checks it with playpen, seeds the profile's agent state (claude's,
// or agy's, with its launch wrapper) and returns the command line that launches the agent:
// playpen, then its arguments. An agy run also removes the account's old kept login. Hold Lock
// around it and the launch.
func (p Playpen) Prepare(ctx context.Context, r Run) ([]string, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if r.shared() {
		if p.Machine != nil {
			return nil, errors.New(noStoreThere)
		}
		if err := p.CheckShared(); err != nil {
			return nil, err
		}
	}
	m, agy := p.machine(), r.agy()
	if agy {
		// A login the removed `worklog sandbox login` kept is a real Google refresh token.
		old, err := oldLogin(p.Agents, r.AccountName)
		if err != nil {
			return nil, err
		}
		if err := machine.Remove(ctx, m, old); err != nil {
			return nil, fmt.Errorf("removing the old kept login of account %s: %w", r.AccountName, err)
		}
	}
	exe := ""
	if r.Contained == nil {
		var err error
		if exe, err = machine.LookPath(ctx, m, r.Program, nil); err != nil {
			return nil, byAbsolutePath(err)
		}
	}
	found, err := machine.Look(ctx, m, filepath.Join(r.Checkout, ".git"), floorBin)
	if err != nil {
		return nil, err
	}
	systemPath := hostPath
	if found[1].Dir {
		systemPath += ":" + floorBin
	}
	jjRepo, clone := checkout.IsJJ(r.Project), found[0].Dir
	run, profile := RunDir(p.Dir, r.Repo, r.Name), r.profile()
	if r.Review != "" {
		run = filepath.Dir(r.Review)
	}
	given := run // where the run's identity goes
	if r.Contained != nil {
		given = filepath.Join(run, givenDir)
	}
	if err := machine.MkdirAll(ctx, m, given); err != nil {
		return nil, err
	}
	// A reviewer gets no devshell, since it only reads (ADR 0029), and no identity, since it commits
	// nothing.
	var cl closureOf
	var jjConfig, gitConfig string
	if r.Review == "" {
		if r.Contained == nil {
			if cl, err = p.toolchain(ctx, r, run, jjRepo, clone); err != nil {
				return nil, fmt.Errorf("%s: %w", r.Repo, err)
			}
		}
		name, email, err := p.identity(ctx, r, run, jjRepo)
		if err != nil {
			return nil, err
		}
		if jjConfig, err = writeJJConfig(ctx, m, filepath.Join(given, "jj.toml"), name, email); err != nil {
			return nil, err
		}
		if !jjRepo {
			if gitConfig, err = writeGitConfig(ctx, m, filepath.Join(given, "gitconfig"), name, email); err != nil {
				return nil, err
			}
		}
	}
	var extra []string
	if r.Contained == nil {
		needs := once(p.storeNeeds(ctx, r.NoNix))
		for _, path := range append([]string{exe}, r.Toolchain...) {
			n, err := needs(path) // one that is not known, preflight says
			if err != nil {
				return nil, fmt.Errorf("asking what %s needs of the nix store: %w", path, err)
			}
			cl = cl.union(closureOf{Paths: n.paths})
		}
		for _, s := range playpenScripts(r.Kind) {
			n, err := needs(s.interpreter)
			if err != nil {
				return nil, fmt.Errorf("asking what %s's interpreter %s needs of the nix store: %w", s.name, s.interpreter, err)
			}
			cl = cl.union(closureOf{Paths: n.paths})
			if n.real != "" && !under(n.real, systemDirs) && !under(n.real, cl.Paths) && !under(n.real, r.Toolchain) && n.real != exe {
				extra = append(extra, n.real)
			}
		}
	}
	if len(extra) > 0 {
		r.Toolchain = append(slices.Clone(r.Toolchain), extra...)
	}
	launch, wrapDir := exe, ""
	if agy {
		if launch, err = writeWrapper(ctx, m, run, exe); err != nil {
			return nil, err
		}
		wrapDir = wrapperDir(run)
	}
	if r.Contained != nil {
		if launch, err = writeLaunch(ctx, m, given, r); err != nil {
			return nil, err
		}
		wrapDir = given
	}
	var granted []root
	if r.shared() {
		granted, err = p.protect(ctx, r)
	} else {
		granted, err = r.roots(ctx, m)
	}
	if err != nil {
		return nil, err
	}
	doc, err := policy(profile, r, granted, cl, systemPath, exe, wrapDir, jjConfig, gitConfig)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(run, "policy.yaml")
	if err := m.WriteFile(ctx, file, doc, 0o444); err != nil {
		return nil, err
	}
	if _, err := p.run(ctx, "playpen", p.Exe, "", "check", "--policy", file); err != nil {
		return nil, fmt.Errorf("the generated policy %s: %w", file, err)
	}
	agent := "claude"
	if agy {
		agent = agyAgent
		if err := p.seedAgy(ctx, profile, cmp.Or(r.Review, r.Checkout)); err != nil {
			return nil, fmt.Errorf("seeding the agy state of %s: %w", profile, err)
		}
	} else if err := p.seed(ctx, filepath.Join(p.Agents, profile, "claude"), r.Args); err != nil {
		return nil, fmt.Errorf("seeding the claude state of %s: %w", profile, err)
	}
	return append([]string{p.Exe, "run", "--policy", file, "--profile", profile, "--agent", agent, "--", launch}, r.Args...), nil
}

// toolchain is the union of the devshells of r, a worker's run, each with a GC root in run, the
// run's directory. A union with no VCS tool of the project's on its PATH is refused. jjRepo is a
// project that is a jj repository, clone a checkout with a git directory of its own.
func (p Playpen) toolchain(ctx context.Context, r Run, run string, jjRepo, clone bool) (closureOf, error) {
	rev, show, err := checkout.TrunkOf(ctx, p.tools(), r.Project, jjRepo)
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
			return closureOf{}, &shellError{sh, err}
		}
		cl = cl.union(c)
	}
	// A clone is a git repository whatever the project is.
	var vcs []string
	if jjRepo {
		vcs = append(vcs, "jj")
	}
	if !jjRepo || clone {
		vcs = append(vcs, "git")
	}
	if tool, err := missingTool(ctx, p.machine(), cl.PATH, vcs); err != nil {
		return closureOf{}, err
	} else if tool != "" {
		return closureOf{}, fmt.Errorf("no %s in the run's devshells: mark a [sandbox_devshell.<name>] entry that holds it `always = true`", tool)
	}
	return cl, nil
}

// shell is one devshell a run gets: a flake reference from the config, or, when ref is "", the
// project's own flake at trunk, with its flake.lock.
type shell struct {
	ref  string
	lock []byte
}

// shellError is why the closure of a devshell is not there.
type shellError struct {
	sh  shell
	err error
}

func (e *shellError) Error() string { return "the devshell's closure: " + e.err.Error() }
func (e *shellError) Unwrap() error { return e.err }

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

// missingTool is the first of tools that no directory of path on m, the system's left out, holds as
// an executable; "" when each has one. The system's git is Apple's shim on macOS, which fails
// inside the sandbox.
func missingTool(ctx context.Context, m machine.Machine, path string, tools []string) (string, error) {
	system := append(filepath.SplitList(hostPath), floorBin, machine.NixOSPath)
	dirs := slices.DeleteFunc(filepath.SplitList(path), func(dir string) bool {
		return !filepath.IsAbs(dir) || slices.Contains(system, filepath.Clean(dir))
	})
	for _, tool := range tools {
		_, err := machine.LookPath(ctx, m, tool, []string{"PATH=" + strings.Join(dirs, ":")})
		if errors.Is(err, command.NotFound(tool)) {
			return tool, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", nil
}

// closures is the directory of what is kept of the devshell of repo's own flake: a closure by the hash of each
// flake.lock, and what prepareShell makes.
func (p Playpen) closures(repo string) string {
	owner, name, _ := strings.Cut(repo, "/")
	return filepath.Join(p.Dir, "closures", owner, name)
}

// ownShell is the file for the closure of the devshell of repo's own flake with lock.
func (p Playpen) ownShell(repo string, lock []byte) string {
	return filepath.Join(p.closures(repo), checkout.LockHash(lock)+".json")
}

// maxClosure bounds a cached closure, some hundred bytes for each of its store paths.
const maxClosure = 64 << 20

// closure is the closure of devshell sh, with a GC root at root. The project's own flake at rev is
// cached by the hash of its lock; a reference is resolved by nix and cached by the locked
// revision it resolved to, when it has one (a rev or a narHash). On another machine the project's own flake
// is never built here: an errNotBuilt says that it must be first (prepareShell).
func (p Playpen) closure(ctx context.Context, r Run, rev string, sh shell, root string) (closureOf, error) {
	nix := func(args ...string) (string, error) {
		return p.run(ctx, "nix", p.Nix, p.Dir, args...)
	}
	system := p.system()
	var flake, cache string
	if sh.ref == "" {
		cache = p.ownShell(r.Repo, sh.lock)
		if p.Machine != nil {
			return p.rooted(ctx, cache, root)
		}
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
	if cache != "" {
		// One that cannot be read is made again.
		if c, err := p.kept(ctx, cache); err == nil {
			// A closure collected since it was cached is built again below.
			if _, err := nix("build", "--quiet", "--out-link", root, c.Out); err == nil {
				return c, nil
			}
		}
	}
	return p.realise(ctx, flake, cache, root)
}

// errNotBuilt is a closure that is not kept, or that nix has collected since.
var errNotBuilt = errors.New("the devshell is not built")

// kept is the closure in the file cache, an errNotBuilt when it holds none.
func (p Playpen) kept(ctx context.Context, cache string) (c closureOf, err error) {
	b, err := p.machine().CopyOut(ctx, cache, maxClosure)
	if errors.Is(err, fs.ErrNotExist) || err == nil && (json.Unmarshal(b, &c) != nil || c.Out == "") {
		err = errNotBuilt
	}
	return c, err
}

// built is kept, whose store path must be there still. It runs no nix.
func (p Playpen) built(ctx context.Context, cache string) (closureOf, error) {
	c, err := p.kept(ctx, cache)
	if err != nil {
		return closureOf{}, err
	}
	there, err := machine.Exists(ctx, p.machine(), c.Out)
	if err == nil && !there {
		err = errNotBuilt
	}
	return c, err
}

// errNotLinked is a closure whose store path is there, but which nix does not take, as when its database lacks it.
var errNotLinked = errors.New("nix does not take the devshell that is kept")

// rooted is built, with a GC root at root; an errNotLinked when nix itself refuses to make that one.
func (p Playpen) rooted(ctx context.Context, cache, root string) (closureOf, error) {
	c, err := p.built(ctx, cache)
	if err != nil {
		return closureOf{}, err
	}
	args := []string{"build", "--quiet", "--out-link", root, c.Out}
	_, err = p.machine().Run(ctx, machine.Command{Program: p.Nix, Dir: p.Dir, Args: args})
	failed := command.Failure("nix", args[:3], err)
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && ctx.Err() == nil {
		return c, fmt.Errorf("%w: %w", errNotLinked, failed)
	}
	return c, failed
}

// realise builds the closure of the devshell flake, with a GC root at root, and keeps it in the file cache; ""
// is nowhere.
func (p Playpen) realise(ctx context.Context, flake, cache, root string) (closureOf, error) {
	nix := func(args ...string) (string, error) {
		return p.run(ctx, "nix", p.Nix, p.Dir, args...)
	}
	out, err := nix("build", "--quiet", "--out-link", root, "--print-out-paths", flake+".inputDerivation")
	if err != nil {
		return closureOf{}, err
	}
	c := closureOf{Out: strings.TrimSpace(out)}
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
	return c, p.keep(ctx, cache, c)
}

// keep writes c to the file cache, as kept reads it.
func (p Playpen) keep(ctx context.Context, cache string, c closureOf) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := machine.MkdirAll(ctx, p.machine(), filepath.Dir(cache)); err != nil {
		return err
	}
	return p.machine().WriteFile(ctx, cache, b, 0o644)
}

// ownFlake is the trunk of r's project and its flake.lock; ok is false when none of r's devshells is the
// project's own flake's.
func (p Playpen) ownFlake(ctx context.Context, r Run) (rev string, lock []byte, ok bool, err error) {
	if r.Project == "" {
		return "", nil, false, errors.New("it has no checkout: set projects.root or its path")
	}
	rev, show, err := checkout.TrunkOf(ctx, p.tools(), r.Project, checkout.IsJJ(r.Project))
	if err != nil {
		return "", nil, false, err
	}
	shells, err := devshells(r, rev, show)
	if err != nil {
		return "", nil, false, err
	}
	i := slices.IndexFunc(shells, func(s shell) bool { return s.ref == "" })
	if i < 0 {
		return rev, nil, false, nil
	}
	return rev, shells[i].lock, true, nil
}

// prepareShell builds, on the machine called on, the closure of the devshell of the own flake of r's project,
// whose flake.lock at trunk rev is lock, unless it is there and nix takes it, and keeps it as a launch reads it.
// Its GC root is the project's, in no run's directory, and named after the lock, so that a build for another
// one, which may outlive the connection that started it, never moves it. The roots of the other locks go once
// it is made (settleRoots). The build has no limit but ctx, and what is sent there for it is removed.
func (p Playpen) prepareShell(ctx context.Context, r Run, rev string, lock []byte, on string, say func(string)) (err error) {
	// One preparation of a project at a time: they share its directory.
	release, err := filelock.Lock(ctx, filepath.Join(p.Local, "locks", "prepare", on, r.Repo+".lock"))
	if err != nil {
		return fmt.Errorf("waiting for another preparation: %w", err)
	}
	defer release()
	dir, what := p.closures(r.Repo), fmt.Sprintf("the devshell of %s on machine %s", r.Repo, on)
	cache, sent := p.ownShell(r.Repo, lock), filepath.Join(dir, "sent")
	own := filepath.Join(dir, rootsDir, checkout.LockHash(lock))
	root := filepath.Join(own, "gcroot")
	err = machine.Within(ctx, on, machine.StepWait, func(ctx context.Context) error {
		if err := machine.MkdirAll(ctx, p.Machine, own); err != nil {
			return err
		}
		_, err := p.rooted(ctx, cache, root)
		return err
	})
	if err == nil {
		say(what + ": already there")
		return p.settleRoots(ctx, r, lock, on, say)
	}
	if errors.Is(err, errNotLinked) {
		say(err.Error() + ": building it again")
	} else if !errors.Is(err, errNotBuilt) {
		return err
	}
	defer func() { err = errors.Join(err, machine.Undo(ctx, p.Machine, sent)) }()
	say("sending the files of trunk")
	var archive string
	if err := machine.Within(ctx, on, machine.TransferWait, func(ctx context.Context) (err error) {
		// What a preparation that was killed left goes first.
		if err := machine.Remove(ctx, p.Machine, sent); err != nil {
			return err
		}
		if err := machine.MkdirAll(ctx, p.Machine, sent); err != nil {
			return err
		}
		archive, err = p.sendTrunk(ctx, r, rev, sent)
		return err
	}); err != nil {
		return fmt.Errorf("sending the trunk's files: %w", err)
	}
	say("building " + what)
	flake := (&url.URL{Scheme: "tarball+file", Path: archive}).String() + "#devShells." + p.system() + ".default"
	if _, err := p.realise(ctx, flake, cache, root); err != nil {
		return err
	}
	say(what + ": made")
	return p.settleRoots(ctx, r, lock, on, say)
}

// rootsDir is the directory, in a project's closures, of a directory for the GC root of each flake.lock.
const rootsDir = "roots"

// settleRoots removes, once the devshell for lock is prepared, the GC roots of the project's other locks. Trunk
// may have moved in the time that took: it then says so and removes none, as one may be of a preparation for
// the new lock.
func (p Playpen) settleRoots(ctx context.Context, r Run, lock []byte, on string, say func(string)) error {
	left := func(err error) error {
		return fmt.Errorf("the devshell is prepared, but the GC roots of earlier ones are left to the next prepare: %w", err)
	}
	_, now, own, err := p.ownFlake(ctx, r)
	if err != nil {
		return left(err)
	}
	keep := checkout.LockHash(lock)
	if !own || checkout.LockHash(now) != keep {
		say(fmt.Sprintf("the flake.lock of %s's trunk changed meanwhile: prepare it again, unless another preparation has", r.Repo))
		return nil
	}
	roots := filepath.Join(p.closures(r.Repo), rootsDir)
	if err := machine.Within(ctx, on, machine.StepWait, func(ctx context.Context) error {
		names, err := machine.Dirs(ctx, p.Machine, roots)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name != keep {
				if err := machine.Remove(ctx, p.Machine, filepath.Join(roots, name)); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return left(err)
	}
	return nil
}

// sendTrunk copies the files of r's project at rev to dir on the machine as an archive, and returns
// its path, one for each rev: nix takes what it has read from a URL, a file's too, for up to an hour (tarball-ttl)
// without reading it again. The project's checkout is not on that machine, and nix there is never run in the run's own, whose git
// configuration is its agent's to write.
func (p Playpen) sendTrunk(ctx context.Context, r Run, rev, dir string) (_ string, err error) {
	store, err := checkout.GitDir(ctx, p.tools(), r.Project, checkout.IsJJ(r.Project))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(p.local(), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(p.local(), "qm-trunk-*")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	git := func(args ...string) error {
		_, err := hosttools.Run(ctx, "git", p.tools().Git, "", args...)
		return err
	}
	// Made in a repository of its own, on the store's objects, whose attributes leave nothing out of it.
	bare, file := filepath.Join(tmp, "repository"), filepath.Join(tmp, "trunk.tar.gz")
	if err := git("init", "--quiet", "--bare", "--template=", bare); err != nil {
		return "", err
	}
	for name, line := range map[string]string{"objects/info/alternates": filepath.Join(store, "objects"), "info/attributes": "* -export-ignore -export-subst"} {
		at := filepath.Join(bare, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0o755), os.WriteFile(at, []byte(line+"\n"), 0o644)); err != nil {
			return "", err
		}
	}
	if err := git("--git-dir", bare, "archive", "--format=tar.gz", "--prefix=source/", "--output="+file, rev); err != nil {
		return "", err
	}
	to := filepath.Join(dir, "trunk-"+rev+".tar.gz")
	return to, p.machine().CopyIn(ctx, file, to)
}

// hostSystem is this host's nix system, as aarch64-darwin.
func hostSystem() string {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	return cmp.Or(arch, runtime.GOARCH) + "-" + runtime.GOOS
}

// identity is whose name and email the run's commits bear (checkout.Identity), as the main machine has them.
func (p Playpen) identity(ctx context.Context, r Run, runDir string, jjRepo bool) (name, email string, err error) {
	if p.Machine != nil {
		runDir = p.Local // that one is not here
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			return "", "", err
		}
	}
	host := p.tools()
	host.Identity = p.Host.For(r.Repo).Identity
	return checkout.Identity(ctx, host, r.Project, runDir, jjRepo)
}

// writeJJConfig writes the run's read-only jj config at path.
func writeJJConfig(ctx context.Context, m machine.Machine, path, name, email string) (string, error) {
	b, err := checkout.JJConfig(name, email)
	if err != nil {
		return "", err
	}
	return path, m.WriteFile(ctx, path, b, 0o444)
}

// writeGitConfig writes the run's read-only git config at path.
func writeGitConfig(ctx context.Context, m machine.Machine, path, name, email string) (string, error) {
	return path, m.WriteFile(ctx, path, checkout.GitConfig(name, email), 0o444)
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
		Workspaces  []string        `yaml:"workspaces,flow"`
		Toolchain   []root          `yaml:"toolchain"`
		Env         env             `yaml:"env"`
		Credentials []route         `yaml:"credentials,omitempty"`
		Container   *containerTable `yaml:"container,omitempty"`
	}
	containerTable struct {
		Image  string  `yaml:"image"`
		Egress string  `yaml:"egress"`
		User   string  `yaml:"user"`
		Mounts []mount `yaml:"mounts"`
	}
	mount struct {
		Source string `yaml:"source"`
		Target string `yaml:"target"`
		Mode   string `yaml:"mode"`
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

// hostPath is what follows the devshells' PATH, and all of a reviewer's, but for floorBin: the OS's own
// directories, which the floor grants.
const hostPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// floorBin is where playpen's NixOS module puts the system's programs its floor grants, coreutils and sh: the
// directories of hostPath hold only env and sh there. machine.NixOSPath is no use inside the boundary, as the floor
// grants the store paths of these alone. Only the module's floor is supported: on a machine whose PLAYPEN_FLOOR names
// another, playpen grants that one instead, and its bin is not looked for. The path is playpen's own, its src/floor.rs
// and ADR 0023:
// https://github.com/firefly-engineering/playpen/blob/main/docs/adr/0023-the-floor-on-a-non-fhs-host-is-a-declared-closure.md
const floorBin = "/run/current-system/sw/share/playpen/floor/bin"

// roots are the directories r's policy grants, read-write: its checkout, and for a workspace
// the store it shares with the main checkout, less what git and jj run programs from
// (gitExclusions, jjExclusions). A reviewer's are its checkout, read-only, and its
// own directory. The store is looked at on m.
func (r Run) roots(ctx context.Context, m machine.Machine) ([]root, error) {
	if r.Review != "" {
		return []root{{Path: r.Checkout, Mode: "read"}, {Path: r.Review, Mode: "readwrite"}}, nil
	}
	roots := []root{{Path: r.Checkout, Mode: "readwrite"}}
	for _, p := range r.ReadOnly {
		roots = append(roots, root{Path: p, Mode: "read"})
	}
	if !r.shared() {
		return roots, nil
	}
	store := func(path string, excluded []string) {
		s := root{Path: path, Mode: "readwrite"}
		for _, x := range excluded {
			s.Exclude = append(s.Exclude, exclusion{Path: x, Classes: []string{"write"}})
		}
		roots = append(roots, s)
	}
	repo, git := filepath.Join(r.Project, ".jj", "repo"), filepath.Join(r.Project, ".git")
	excluded, err := jjExclusions(ctx, m, repo)
	if err != nil {
		return nil, err
	}
	store(repo, excluded)
	found, err := machine.Look(ctx, m, git)
	if err != nil {
		return nil, err
	}
	if found[0].Dir {
		if excluded, err = gitExclusions(ctx, m, git); err != nil {
			return nil, err
		}
		store(git, excluded)
	}
	return roots, nil
}

// policy is the policy of run r under profile name: the directories granted (Run.roots), the run's
// checkout with the main checkout's store when the run is a workspace of it, the closure c, of the devshells, none for a
// reviewer, and of what the program and its toolchain need of the nix store, the harness's executable exe, its extra toolchain and the generated identity configs
// as the toolchain, a shared home area, the environment, and the model-API and GitHub routes with
// the account's minters, or those of r.Tokens (Run.authenticated). gitConfig is empty for a jj project, leaving its policy unchanged. A
// reviewer's has neither identity config, both empty, and no GitHub route: it reads the run as
// data. An agy run has no home area, no HOME, which playpen's
// agy kind sets, its launch wrapper's directory wrapDir in the toolchain, and agy's five routes
// on the session phantom (agyRoutes) with the account's model minter. A run in a container is granted wrapDir, which
// holds its launch script and identity, as its whole toolchain, and its PATH is the image's. Any other's PATH is
// that of c, then systemPath, the machine's own directories.
func policy(name string, r Run, granted []root, c closureOf, systemPath, exe, wrapDir, jjConfig, gitConfig string) ([]byte, error) {
	agy := r.agy()
	toolchain := make([]root, 0, len(c.Paths)+len(r.Toolchain)+4)
	for _, p := range c.Paths {
		toolchain = append(toolchain, root{Path: p})
	}
	if r.Contained == nil {
		toolchain = append(toolchain, root{Path: exe})
		for _, p := range r.Toolchain {
			if !slices.Contains(c.Paths, p) {
				toolchain = append(toolchain, root{Path: p})
			}
		}
	}
	if wrapDir != "" {
		toolchain = append(toolchain, root{Path: wrapDir})
	}
	path := systemPath
	if c.PATH != "" {
		path = c.PATH + ":" + systemPath
	}
	minters, routes := r.authenticated()
	envSet := map[string]any{
		"PATH":                path,
		"GIT_CONFIG_NOSYSTEM": "1",
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"JJ_PAGER":            "cat",
		"GH_PAGER":            "cat",
		"GH_PROMPT_DISABLED":  "1",
	}
	if r.Contained != nil {
		delete(envSet, "PATH")
	}
	var areas map[string]area
	if !agy {
		envSet["HOME"] = areaRef(name + "/home")
		areas = map[string]area{"home": {Lifetime: "persistent", Concurrency: "shared"}}
	}
	if jjConfig != "" {
		if r.Contained == nil {
			toolchain = append(toolchain, root{Path: jjConfig})
		}
		envSet["JJ_CONFIG"] = jjConfig
	}
	if gitConfig != "" {
		if r.Contained == nil {
			toolchain = append(toolchain, root{Path: gitConfig})
		}
		envSet["GIT_CONFIG_GLOBAL"] = gitConfig
	}
	doc := document{
		Version: 1,
		Minters: minters,
		Workspaces: map[string]workspace{name: {
			Roots: granted,
			Areas: areas,
		}},
		Profiles: map[string]profile{name: {
			Workspaces:  []string{name},
			Toolchain:   toolchain,
			Env:         env{Set: envSet},
			Credentials: routes,
			Container:   containerTableOf(r.Contained),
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

// seed readies the claude state directory dir for an unattended first run: onboarding marked
// done in .claude.json, keeping what claude wrote there; quartermaster's own settings.json, with
// the bypass consent only when args ask for that mode; and the developer's CLAUDE.md, as a rule,
// since playpen writes the directory's CLAUDE.md, and skills, copied through their symlinks.
// Launches of one profile take turns at it.
func (p Playpen) seed(ctx context.Context, dir string, args []string) error {
	profile := filepath.Base(filepath.Dir(dir))
	unlock, err := lockState(ctx, p.local(), profile)
	if err != nil {
		return err
	}
	defer unlock()
	m := p.machine()
	if err := machine.MkdirAll(ctx, m, dir); err != nil {
		return err
	}
	if err := setTrue(ctx, m, filepath.Join(dir, ".claude.json"), 0o600, checkout.ClaudeOnboarded); err != nil {
		return err
	}
	b, err := checkout.ClaudeSettings(args)
	if err != nil {
		return err
	}
	if err := m.WriteFile(ctx, filepath.Join(dir, "settings.json"), b, 0o644); err != nil {
		return err
	}
	if p.Home == "" {
		return nil
	}
	// The agent of an earlier run could have made rules a link out of its state.
	if err := machine.MkdirIn(ctx, m, dir, 0o755, "rules"); err != nil {
		return err
	}
	rule := filepath.Join(dir, "rules", "developer.md")
	if err := p.refresh(ctx, profile, filepath.Join(p.Home, ".claude", "CLAUDE.md"), rule); err != nil {
		return err
	}
	return p.refresh(ctx, profile, filepath.Join(p.Home, ".claude", "skills"), filepath.Join(dir, "skills"))
}

// maxState bounds a state file of an agent's, which it writes.
const maxState = 64 << 20

// readState is the JSON object in file on m, a state file an agent may have written; an empty one when
// it is missing. A link in its place is refused; that none of its directories is one is for the caller
// to have checked, with machine.MkdirIn.
func readState(ctx context.Context, m machine.Machine, file string) ([]byte, error) {
	b, err := m.CopyOut(ctx, file, maxState)
	if errors.Is(err, fs.ErrNotExist) {
		return []byte("{}"), nil
	}
	return b, err
}

// setTrue sets keys to true in the JSON object of file on m, written with mode perm, keeping every
// other key.
func setTrue(ctx context.Context, m machine.Machine, file string, perm fs.FileMode, keys ...string) error {
	b, err := readState(ctx, m, file)
	if err != nil {
		return err
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(b, &state); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if state == nil {
		return fmt.Errorf("%s: want a JSON object, not null", file)
	}
	for _, k := range keys {
		state[k] = json.RawMessage("true")
	}
	if b, err = json.MarshalIndent(state, "", "  "); err != nil {
		return err
	}
	return m.WriteFile(ctx, file, b, perm)
}

// refresh replaces dst, on the machine, with a copy of src, on the main one, symlinks dereferenced; a
// src that is gone removes dst. dst's directory is there. The copy goes through a staged one, as the
// links are to files of the main machine, and dst is left as it was until that one is whole. The stage
// is at one path for each profile, whose lockState is held, so a launch clears what a killed one left.
func (p Playpen) refresh(ctx context.Context, profile, src, dst string) (err error) {
	m, stage := p.machine(), filepath.Join(p.local(), "stage-"+profile)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return machine.Remove(ctx, m, dst)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stage)) }()
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	whole := filepath.Join(stage, "copy")
	if err := copyTree(src, whole); err != nil {
		return err
	}
	if err := machine.Remove(ctx, m, dst); err != nil {
		return err
	}
	return m.CopyIn(ctx, whole, dst)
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
	path, err := command.LookPath(name, env)
	return path, byAbsolutePath(err)
}

// byAbsolutePath is err, of a harness's program that was not found, with why it is looked for; nil when
// err is nil.
func byAbsolutePath(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: a sandboxed run names its program by its absolute path", err)
}

// machine is where a run is prepared.
func (p Playpen) machine() machine.Machine {
	if p.Machine != nil {
		return p.Machine
	}
	return machine.Local(p.Host)
}

// local is the directory of the main machine for the locks and the staged copies.
func (p Playpen) local() string { return cmp.Or(p.Local, p.Dir) }

// run runs program, a name or a path, "" for one not found, named what in errors, with args in dir
// on the machine, and returns its stdout.
func (p Playpen) run(ctx context.Context, what, program, dir string, args ...string) (string, error) {
	if program == "" {
		return "", command.NotFound(what)
	}
	out, err := p.machine().Run(ctx, machine.Command{Program: program, Dir: dir, Args: args})
	return string(out), command.Failure(what, args[:min(len(args), 3)], err)
}

// tools are jj and git on the main machine, where the project is, for what takes the host's.
func (p Playpen) tools() hosttools.Tools {
	here := machine.Local(p.Host)
	on := func(program string) hosttools.Exec {
		return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			return here.Run(ctx, machine.Command{Program: program, Dir: dir, Args: args})
		}
	}
	return hosttools.Tools{JJ: on("jj"), Git: on("git")}
}
