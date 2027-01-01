package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// away is another machine's bare host as an environment.Environment (ADR 0033): its agent works as the
// developer there, in no boundary, and is handed its minted tokens in a file. The run is a published one
// all the same: its report and its commits are collected from here, by transfer. A playpen's run on another
// machine has its checkout in the same place, so boundary uses an away for where its run is and what comes
// back (boundary.there), and for nothing else.
//
// In the machine's directory (config.Machine.WorkspaceRoot) a run has its checkout,
// `<owner>/<repo>/<name>`, and a directory of its own, `.runs/<owner>/<repo>/<name>`, outside the
// checkout, for its launch, for the checkout while it is made, and for what is collected. No owner's name
// starts with a dot.
//
// Nothing confines an agent there, so what it could have done to the machine is out of reach of every
// check made here: these keep what comes back, and what is deleted there, to the run's own.
type away struct {
	cfg  config.Config
	name string // the machine's, in cfg
	m    machine.Machine
	host hosttools.Tools
	temp string        // a directory of this machine for what is on its way
	wait time.Duration // for a test: what bounds each wait for the machine, 0 for its own
}

// runsDir holds the runs' own directories in a machine's.
const runsDir = ".runs"

// playpenDir is the state of the playpens in a machine's directory (Playpen.Dir): the runs' policies and tokens,
// and the closures. It is outside every checkout.
const playpenDir = ".playpen"

// The files of a run's launch, in its own directory.
const (
	launchFile = "launch"
	tokensFile = "tokens"
)

// awayRefusal starts the line a launch wrapper that refuses to start its agent writes.
const awayRefusal = container.Refusal

// TrunkRef keeps, in a checkout on another machine, the commit it was made at: what of the run's history
// this machine has for sure, whatever the agent fetches since.
const TrunkRef = "refs/quartermaster/trunk"

// Allows implements environment.Environment.
func (a away) Allows() environment.Allows {
	return environment.Allows{Nix: true, Network: environment.NetworkOpen, NoSharedStore: noStoreThere}
}

// Preflight implements environment.Environment: whether each harness can be handed its tokens, the
// minters that make them here, and the interpreter of the launch wrapper on the machine. What else
// the machine itself has is dispatch.PreflightMachine's to look at.
func (a away) Preflight(ctx context.Context, harnesses ...string) []environment.Readiness {
	out := make([]environment.Readiness, len(harnesses))
	var runnable []int
	for i, h := range harnesses {
		if err := a.cfg.CanGoElsewhere(h, config.KindHost); err != nil {
			out[i].Failures = []string{err.Error()}
			continue
		}
		runnable = append(runnable, i)
		for _, m := range a.minters(h, "") {
			if _, err := resolve(m.argv[0], a.host.Env); err != nil {
				out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: %s %v", h, m.key, err))
			}
		}
	}
	if len(runnable) == 0 || a.m == nil {
		return out
	}
	var missing string
	err := a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		_, m, err := machine.Locate(ctx, a.m, launchShell)
		missing = m[launchShell]
		return err
	})
	var why string
	switch {
	case err != nil:
		why = fmt.Sprintf("token wrapper %s's interpreter %s: %v", launchFile, launchShell, a.said(err))
	case missing != "":
		why = fmt.Sprintf("token wrapper %s's interpreter %s", launchFile, missing)
	}
	if why != "" {
		for _, i := range runnable {
			out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: %s", harnesses[i], why))
		}
	}
	return out
}

// tokenMinter is a minter, and where its token goes.
type tokenMinter struct {
	key             string
	argv            []string
	name            string // as credential's
	host, deliverAs string
}

// minters are those of a run of repo on harness; repo is "" for those of its account alone.
func (a away) minters(harness, repo string) []tokenMinter {
	account := a.cfg.Account[a.cfg.Harness[harness].AccountName()]
	host := a.host.For(repo)
	return []tokenMinter{
		{"model_minter", account.ModelMinter, "", environment.ModelHost, environment.ModelToken},
		{"github_minter", host.Minter(account.GitHubMinter), host.Identity.MinterName(account.GitHubMinter), environment.GitHubHost, environment.GitHubToken},
	}
}

// ReadyFor implements environment.Environment.
func (away) ReadyFor(context.Context, environment.Checkout, string) error { return nil }

// Rest implements environment.Environment: the machine holds nothing for a run but its files.
func (away) Rest(context.Context, environment.Checkout, environment.Reading) error { return nil }

// Prepare implements environment.Environment. The tokens are minted here and written there in a file only
// the machine's user can read, in the run's directory, beside the wrapper, which is all the tab is given:
// it reads them into the harness's environment, deletes the file, and becomes the harness. So neither a
// token nor an argument is ever typed.
func (a away) Prepare(ctx context.Context, r environment.Run) (_ environment.Launch, err error) {
	var none environment.Launch
	if r.Review {
		return none, errReviewThere
	}
	if err := a.cfg.CanGoElsewhere(r.Harness, config.KindHost); err != nil {
		return none, err
	}
	at, err := a.place(r.Checkout)
	if err != nil {
		return none, err
	}
	var names []string
	var tokens strings.Builder
	for _, m := range a.minters(r.Harness, r.Repo) {
		token, err := mint(ctx, m.key, m.name, m.argv, a.host.Env, m.host, environment.CredentialPath)
		if err != nil {
			return none, fmt.Errorf("harness %s: %w", r.Harness, err)
		}
		names = append(names, m.deliverAs)
		tokens.WriteString(token.Token + "\n")
	}
	launch, file := path.Join(at.run, launchFile), path.Join(at.run, tokensFile)
	script := tokenWrapper(file, r.Path, names, append([]string{a.cfg.Harness[r.Harness].Program()}, r.Args...))
	if err := a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		if len(r.Files) > 0 {
			if err := writeInto(ctx, a.m, r.Path, r.Files); err != nil {
				return err
			}
		}
		if err := machine.MkdirIn(ctx, a.m, at.root, 0o700, at.inRuns()...); err != nil {
			return err
		}
		return a.m.WriteFile(ctx, launch, []byte(script), 0o700)
	}); err != nil {
		return none, a.said(err)
	}
	undo := func(ctx context.Context) error {
		if err := machine.Undo(ctx, a.m, file); err != nil {
			return fmt.Errorf("its tokens may be left on machine %s, in %s: %w", a.name, file, err)
		}
		return nil
	}
	if err := a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		return a.m.WriteFile(ctx, file, []byte(tokens.String()), 0o600)
	}); err != nil {
		return none, errors.Join(a.said(err), undo(ctx))
	}
	return environment.Launch{Argv: []string{launch}, Dir: r.Path, Whole: true, Refused: awayRefused, Undo: undo}, nil
}

// tokenWrapper is the script a run's tab starts: it exports each of names from a line of the file tokens,
// deletes that, and becomes argv in dir. The names claude would take before the ones it is given are
// unset, so the run is paid for by its account and never by a key that happens to be there.
func tokenWrapper(tokens, dir string, names, argv []string) string {
	var b strings.Builder
	b.WriteString("#!" + launchShell + "\n")
	fmt.Fprintf(&b, "refuse() { printf '%s%%s\\n' \"$1\"; exit 1; }\n", awayRefusal)
	fmt.Fprintf(&b, "tokens=%s\n", machine.Quote(tokens))
	b.WriteString("{")
	for _, n := range names {
		fmt.Fprintf(&b, " IFS= read -r %s &&", n)
	}
	b.WriteString(" :; } <\"$tokens\" || refuse 'its tokens cannot be read'\n")
	b.WriteString("rm -f -- \"$tokens\" && [ ! -e \"$tokens\" ] || refuse 'its tokens cannot be deleted'\n")
	b.WriteString("unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN tokens\n")
	fmt.Fprintf(&b, "export %s\n", strings.Join(names, " "))
	fmt.Fprintf(&b, "cd -- %s || refuse 'its checkout is gone'\n", machine.Quote(dir))
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = machine.Quote(a)
	}
	fmt.Fprintf(&b, "command -v %s >/dev/null || refuse 'its harness is not on PATH'\n", quoted[0])
	fmt.Fprintf(&b, "exec %s\n", strings.Join(quoted, " "))
	return b.String()
}

// awayRefused is a wrapper's refusal on screen, an environment.ErrRefused.
func awayRefused(screen []byte) error {
	for line := range strings.Lines(string(screen)) {
		if why, ok := strings.CutPrefix(strings.TrimSpace(line), awayRefusal); ok {
			return fmt.Errorf("%w: %s", environment.ErrRefused, why)
		}
	}
	return nil
}

// places is where a run is on its machine.
type places struct {
	root          string // the machine's directory
	run, checkout string
	names         []string // the owner, the repo and the checkout's name
}

func (p places) inRuns() []string { return append([]string{runsDir}, p.names...) }

// place is where the run in c is, which is refused unless its checkout is where one is made in the
// machine's directory: every path used there, and above all deleted, comes from here.
func (a away) place(c environment.Checkout) (places, error) {
	root := a.cfg.Machine[a.name].WorkspaceRoot
	if root == "" {
		return places{}, fmt.Errorf("machine.%s.workspace_root is not set: it names the directory there for the runs' checkouts", a.name)
	}
	names := append(strings.Split(c.Repo, "/"), c.Name)
	for i, n := range names {
		// An owner's could be runsDir, a repo's may start with a dot, as `.github`.
		if n == "" || n == "." || n == ".." || i == 0 && n[0] == '.' || strings.ContainsAny(n, "/\x00") {
			return places{}, fmt.Errorf("%s of %s names no run", c.Name, c.Repo)
		}
	}
	at := places{root: root, names: names, checkout: path.Join(append([]string{root}, names...)...)}
	at.run = path.Join(append([]string{root}, at.inRuns()...)...)
	if !path.IsAbs(root) || root == "/" || len(names) != 3 || c.Path != at.checkout {
		return places{}, fmt.Errorf("%s is not a checkout in %s, the workspace_root of machine %s: it is left alone", c.Path, root, a.name)
	}
	return at, nil
}

// RunNames are the names, each a directory in the one before, that lead from the workspace_root of the
// machine called name in cfg to the own directory there of the run in c, which holds what is on its way
// into c. They are refused as place refuses c, so what makes a checkout asks for them before anything.
func RunNames(cfg config.Config, name string, c environment.Checkout) ([]string, error) {
	at, err := away{cfg: cfg, name: name}.place(c)
	if err != nil {
		return nil, err
	}
	return at.inRuns(), nil
}

// Collect implements environment.Environment.
func (a away) Collect(c environment.Checkout) environment.Collected { return fetched{a, c} }

// within is machine.Within on a's.
func (a away) within(ctx context.Context, wait time.Duration, do func(context.Context) error) error {
	if a.wait > 0 {
		wait = a.wait
	}
	return machine.Within(ctx, a.name, wait, do)
}

// Remove implements environment.Environment: the checkout, then the run's directories. None is deleted
// through a link, which an agent could have put in the place of a directory above it.
func (a away) Remove(c environment.Checkout) []string {
	at, err := a.place(c)
	if err == nil {
		err = a.within(context.Background(), machine.StepWait, func(ctx context.Context) error {
			// A playpen's too, whose tokens may be there still: an earlier run in this checkout may have been in one.
			return removeIn(ctx, a.m, at.root, at.checkout, at.run, RunDir(path.Join(at.root, playpenDir), c.Repo, c.Name))
		})
	}
	if err != nil {
		return []string{a.said(err).Error()}
	}
	return nil
}

// removeIn removes paths from m, in order, each of which must be in root, with no link between the two.
func removeIn(ctx context.Context, m machine.Machine, root string, paths ...string) error {
	var above []string
	for _, p := range paths {
		if !path.IsAbs(root) || root == "/" || path.Clean(p) != p || !strings.HasPrefix(p, root+"/") {
			return fmt.Errorf("%s is not in %s: it is left alone", p, root)
		}
		for dir := path.Dir(p); dir != root; dir = path.Dir(dir) {
			above = append(above, dir)
		}
	}
	found, err := machine.Look(ctx, m, above...)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(found, func(f machine.Found) bool { return f.Link }); i >= 0 {
		return fmt.Errorf("%s is a link, which may lead out of %s: nothing is deleted through it", above[i], root)
	}
	for _, p := range paths {
		if err := machine.Remove(ctx, m, p); err != nil {
			return err
		}
	}
	return nil
}

// said is err with the machine named, unless it is.
func (a away) said(err error) error {
	if err == nil || errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "machine "+a.name) {
		return err
	}
	return fmt.Errorf("machine %s: %w", a.name, err)
}

// fetched is the work of the run in c, a clone on another machine, as an environment.Collected, whether its
// agents work there on the bare host or in a playpen.
//
// The clone's repository is the agent's, as one here is (collected), and is treated the same: git is
// never run in it. It lists its refs and fetches from it by its path, by git's upload-pack, which runs no
// hook or command of the repository's own, into a bare repository made for that alone, of which the
// bundle is made. Those gits read none of the machine's configuration, which an agent with no boundary could have
// written too. That git itself, and the shell, are the machine's own, the worklog cannot check: a
// machine is trusted that far. What comes back is a bundle, which git here verifies as it does any
// fetch, and is judged by the publisher's gates.
type fetched struct {
	a away
	c environment.Checkout
}

// maxBundle is the most bytes of a run's commits taken from another machine, and maxRefs of the names of
// its refs.
const (
	maxBundle = 256 << 20
	maxRefs   = 4 << 20
)

// maxKnown is the most commits a bundle is asked to leave out as known here.
const maxKnown = 20

// bareGit is git with args there, with no configuration but the repository's it is given and no hook.
func bareGit(limit int, args ...string) machine.Command {
	return machine.Command{Program: "env", MaxOutput: limit, Args: append([]string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "git", "-c", "core.hooksPath=/dev/null"}, args...)}
}

func (f fetched) git(ctx context.Context, limit int, args ...string) ([]byte, error) {
	out, err := f.a.m.Run(ctx, bareGit(limit, args...))
	return out, f.a.said(command.Failure("git", nil, err))
}

// Store implements environment.Collected.
func (f fetched) Store(ctx context.Context) (environment.Store, error) {
	if _, err := f.a.place(f.c); err != nil {
		return environment.Gone, err
	}
	var found []machine.Found
	err := f.a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		found, err = machine.Look(ctx, f.a.m, f.c.Path, path.Join(f.c.Path, ".git"))
		return err
	})
	switch {
	case err != nil:
		return environment.Gone, f.a.said(err)
	case !found[0].Exists():
		return environment.Gone, nil
	case found[0].Link || !found[1].Dir || found[1].Link:
		return environment.Gone, f.a.said(fmt.Errorf("%s is not the clone made for the run", f.c.Path))
	}
	return environment.Own, nil
}

// Awake implements environment.Collected: the work is files there.
func (fetched) Awake(context.Context) (bool, error) { return true, nil }

// Idle implements environment.Collected: it does not look.
func (fetched) Idle(context.Context) (bool, error) { return false, nil }

// Rested implements environment.Collected: Rest stops nothing there.
func (fetched) Rested(context.Context) (bool, error) { return false, nil }

// remoteRef is a ref of the run's clone.
type remoteRef struct{ id, name string }

func (f fetched) refs(ctx context.Context) ([]remoteRef, error) {
	if _, err := f.a.place(f.c); err != nil {
		return nil, err
	}
	var out []byte
	err := f.a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		out, err = f.git(ctx, maxRefs, "ls-remote", f.c.Path)
		return err
	})
	if err != nil {
		return nil, err
	}
	var refs []remoteRef
	for l := range strings.Lines(string(out)) {
		id, name, ok := strings.Cut(strings.TrimSuffix(l, "\n"), "\t")
		if _, err := hex.DecodeString(id); ok && err == nil && id != "" {
			refs = append(refs, remoteRef{id, name})
		}
	}
	return refs, nil
}

const headsPrefix = "refs/heads/"

// Branches implements environment.Collected.
func (f fetched) Branches(ctx context.Context) ([]string, error) {
	refs, err := f.refs(ctx)
	var names []string
	for _, r := range refs {
		if name, ok := strings.CutPrefix(r.name, headsPrefix); ok {
			names = append(names, name)
		}
	}
	return names, err
}

// Fetch implements environment.Collected. The bundle leaves out what this machine has: of the commit the
// clone was made at and its branches of origin, those that the caller's repository has. It is fetched into a
// repository made for it here, which borrows the caller's objects, and from there by refspecs: a branch
// at a commit the bundle leaves out is no ref of the bundle's, and is set there by hand.
func (f fetched) Fetch(ctx context.Context, gitDir string, refspecs ...string) (err error) {
	at, err := f.a.place(f.c)
	if err != nil {
		return err
	}
	if f.a.host.Git == nil {
		return errors.New("git is not available")
	}
	git := func(args ...string) error {
		_, err := f.a.host.Git(ctx, "", args...)
		return command.Failure("git", nil, err)
	}
	has := func(id string) bool { return git("--git-dir", gitDir, "cat-file", "-e", id+"^{commit}") == nil }
	refs, err := f.refs(ctx)
	if err != nil {
		return err
	}
	heads := slices.DeleteFunc(slices.Clone(refs), func(r remoteRef) bool { return !strings.HasPrefix(r.name, headsPrefix) })

	if f.a.temp == "" {
		return errors.New("no temporary directory for the run's commits")
	}
	if err := os.MkdirAll(f.a.temp, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(f.a.temp, "qm-collect-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	objects, err := filepath.Abs(filepath.Join(gitDir, "objects"))
	if err != nil {
		return err
	}
	handed := filepath.Join(tmp, "repository")
	if err := git("init", "--quiet", "--bare", handed); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(handed, "objects", "info", "alternates"), []byte(objects+"\n"), 0o644); err != nil {
		return err
	}
	if slices.ContainsFunc(heads, func(r remoteRef) bool { return !has(r.id) }) {
		var bundle []byte
		err := f.a.within(ctx, machine.TransferWait, func(ctx context.Context) (err error) {
			bundle, err = f.bundle(ctx, at, known(refs, has))
			return err
		})
		if err != nil {
			return err
		}
		file := filepath.Join(tmp, "run.bundle")
		if err := os.WriteFile(file, bundle, 0o600); err != nil {
			return err
		}
		if err := git("--git-dir", handed, "fetch", "--quiet", "--no-tags", file, "+refs/heads/*:refs/heads/*"); err != nil {
			return fmt.Errorf("the bundle of the run's commits: %w", err)
		}
	}
	for _, r := range heads {
		if has(r.id) {
			if err := git("--git-dir", handed, "update-ref", "--", r.name, r.id); err != nil {
				return err
			}
		}
	}
	return git(append([]string{"--git-dir", gitDir, "fetch", "--no-tags", handed}, refspecs...)...)
}

// known is the commits of refs, but for the run's own branches, that has says are here.
func known(refs []remoteRef, has func(id string) bool) []string {
	var out []string
	add := func(r remoteRef) {
		if len(out) < maxKnown && !slices.Contains(out, r.id) && has(r.id) {
			out = append(out, r.id)
		}
	}
	for _, r := range refs {
		if r.name == TrunkRef {
			add(r)
		}
	}
	for _, r := range refs {
		if strings.HasPrefix(r.name, "refs/remotes/origin/") {
			add(r)
		}
	}
	return out
}

// bundle is a git bundle of the run's branches, without the history of the commits without, made in the run's own directory
// and copied out.
//
// shortcut: the clone's whole history is copied into the repository the bundle is made of; borrow the
// clone's objects if that is ever slow for a large project.
func (f fetched) bundle(ctx context.Context, at places, without []string) (_ []byte, err error) {
	if err := machine.MkdirIn(ctx, f.a.m, at.root, 0o700, at.inRuns()...); err != nil {
		return nil, f.a.said(err)
	}
	dir := path.Join(at.run, "collect-"+strings.ToLower(rand.Text()))
	defer func() {
		// The run's directory goes with the run, so what is left there now is only in the way.
		if e := machine.Undo(ctx, f.a.m, dir); err != nil {
			err = errors.Join(err, f.a.said(e))
		}
	}()
	repo, file := path.Join(dir, "repository"), path.Join(dir, "run.bundle")
	args := []string{"--git-dir", repo, "bundle", "create", "--quiet", file, "--branches"}
	for _, id := range without {
		args = append(args, "^"+id)
	}
	for _, step := range [][]string{
		{"init", "--quiet", "--bare", "--template=", repo},
		// What is left out must be there to be named.
		{"--git-dir", repo, "fetch", "--quiet", "--no-tags", f.c.Path, "+refs/heads/*:refs/heads/*",
			"+refs/remotes/origin/*:refs/known/origin/*", "+" + TrunkRef + "*:refs/known/trunk*"},
		args,
	} {
		if _, err := f.git(ctx, maxRefs, step...); err != nil {
			return nil, err
		}
	}
	b, err := f.a.m.CopyOut(ctx, file, maxBundle)
	if errors.Is(err, machine.ErrTooLarge) {
		return nil, fmt.Errorf("the bundle of the run's commits is over %d MiB", maxBundle>>20)
	}
	return b, f.a.said(err)
}

// File implements environment.Collected.
func (f fetched) File(ctx context.Context, file environment.File, limit int) (b []byte, err error) {
	err = f.a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		b, err = f.file(ctx, file, limit)
		return err
	})
	return b, err
}

func (f fetched) file(ctx context.Context, file environment.File, limit int) ([]byte, error) {
	if file == environment.Recommendations { // every reviewer works on the main machine (ADR 0033)
		return nil, environment.ErrNoReviewer
	}
	at, err := f.a.place(f.c)
	if err != nil {
		return nil, err
	}
	// The agent may write in the checkout, but one in a playpen never in the run's own directory. One on the
	// bare host may, as it may anything there.
	b, err := machine.Take(ctx, f.a.m, f.c.Path, path.Dir(publish.ReportFile), path.Base(publish.ReportFile), at.run, limit)
	switch {
	case errors.Is(err, machine.ErrLink):
		return nil, environment.Symlink
	case errors.Is(err, machine.ErrTooLarge):
		return nil, environment.TooLarge
	case errors.Is(err, machine.ErrNotRegular):
		return nil, environment.NotRegular
	}
	return b, f.a.said(err)
}
