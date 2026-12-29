// Package vm is the environment of kind vm (ADR 0032, spec §9.2): Tart's virtual machines, with a
// Linux guest. It builds and keeps what a run's guest is made from, and has each run's agent work in a
// guest of its own.
//
// vm.go holds [VM.Build] (the base and a project's template, which `worklog environment prepare`
// calls), [VM.StartGuest] and [VM.StopGuest], and what the kind says before a run (Allows, Preflight,
// ReadyFor); run.go is a run in its guest: Prepare (the project's clone brought to the run's fork point,
// the files and the tokens it is given, and the wrapper that the tab's ssh runs), Collect, Rest, Remove and Sweep;
// programs.go is the client of tart, nix and, for a guest no agent worked in, ssh, over internal/command (run.go's
// `in` is the other); names.go defines the
// machines' names and `owned`, the prefix without which none is changed; devbox.go holds the names
// it uses of the pinned devbox's, from the file devbox.json, which lib.mkGuest and the flake check
// `guest` read too. vmtest is a fake of the programs, in process.
//
// A base is installed once per base reference from an image nix builds, then switched to the whole
// configuration, which nix builds too. From it comes a template per
// project and flake.lock, whose store holds the project's devshell, entered once, and which is kept
// stopped. A run's guest is a clone of its template, ready in seconds. A project's trunk goes in by a
// git push over ssh, what a run's checkout has beyond that as a bundle, and the run's work comes out as a
// bundle and capped bytes; no directory is shared with the host. Once an agent worked in a guest, all that
// the guest says is hostile input (collected).
//
// Both are made under another name and cloned to their own when finished, so one that exists is
// whole, and a preparation that died is made again.
//
// Like every package but main, this one reads neither the environment nor the cwd: Paths carries the
// programs and the directory.
package vm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// guestSystem is the nix system of the guests, as nix/guest.nix has it: Tart runs no other Linux.
const guestSystem = "aarch64-linux"

// project is the directory of the project's clone in a template, under its user's home, and
// trunkRef the ref its trunk is pushed to. devshell is the nix profile its devshell is entered as, under
// that home too and not in the clone: it keeps the shell's closure from a garbage collection in the
// template and in every guest, whatever becomes of the clone.
const (
	project  = "project"
	trunkRef = "refs/quartermaster/trunk"
	devshell = "devshell"
)

// Paths is where the kind finds its programs, "" for one not found, and keeps its state.
type Paths struct {
	Tart, SSH, Nix, Git string
	Host                hosttools.Tools // jj and git, which read the project, and the environment the programs run with
	Dir                 string          // the kind's own state: locks, logs, what each template can run, which guests rest and which are disposable
	// Home is the developer's home directory, whose .claude/CLAUDE.md and .claude/skills a guest is given.
	Home string
	// Run and Start run a program to its end and in the background, as command.Call's Run and
	// Detach, which they are when nil.
	Run    func(ctx context.Context, c command.Call) ([]byte, error)
	Start  func(c command.Call, log string) (exited <-chan error, err error)
	Bounds Bounds
	// AskBuilder has Preflight ask the builder of a base that is not there. A stopped one keeps it
	// waiting for Bounds.Builder, so it is for a developer who asks, not for every tick of bosun's.
	AskBuilder bool
}

// Bounds are how long each wait may last; a zero one is its default.
type Bounds struct {
	List    time.Duration // for Tart to list its machines
	Builder time.Duration // for the base's builder to build nothing much
	Install time.Duration // for a base to install and power off, measured at 42s
	Boot    time.Duration // from a guest's start to its first command over ssh, measured at 8 to 12s
	Look    time.Duration // for a guest to answer, started first if it was stopped, when its work is only collected
	Stop    time.Duration // for a machine to be gone once stopped
	Mint    time.Duration // for a minter to answer, playpen's own bound
	Ask     time.Duration // for a small command in a guest
	Send    time.Duration // for a bundle or files to go in or out, or the devshell to be entered at the fork point
	Poll    time.Duration // between two tries at reaching a guest
}

// VM is one [environment.<name>] of kind vm.
type VM struct {
	name string
	cfg  config.Config
	env  config.Environment
	at   Paths
	// started is the end of each `tart run` this process started, by its machine's name, until the
	// machine is discarded: Tart lists one as running only some time after its start (halt).
	started *sync.Map
}

var _ environment.Environment = VM{}

// New is cfg's environment called name, which must be of kind vm.
func New(cfg config.Config, name string, at Paths) (VM, error) {
	env, ok := cfg.Environment[name]
	if !ok {
		return VM{}, fmt.Errorf("no [environment.%s] table", name)
	}
	if env.Kind != config.KindVM {
		return VM{}, fmt.Errorf("environment %q is of kind %q: only one of kind %q is prepared ahead", name, env.Kind, config.KindVM)
	}
	if at.Run == nil {
		at.Run = func(ctx context.Context, c command.Call) ([]byte, error) { return c.Run(ctx) }
	}
	if at.Start == nil {
		at.Start = command.Call.Detach
	}
	for _, b := range []struct {
		d        *time.Duration
		standard time.Duration
	}{{&at.Bounds.List, 10 * time.Second}, {&at.Bounds.Builder, time.Minute}, {&at.Bounds.Install, 15 * time.Minute}, {&at.Bounds.Boot, 2 * time.Minute}, {&at.Bounds.Look, 20 * time.Second},
		{&at.Bounds.Stop, time.Minute}, {&at.Bounds.Mint, 30 * time.Second}, {&at.Bounds.Ask, time.Minute},
		{&at.Bounds.Send, 15 * time.Minute}, {&at.Bounds.Poll, time.Second}} {
		if *b.d == 0 {
			*b.d = b.standard
		}
	}
	return VM{name: name, cfg: cfg, env: env, at: at, started: &sync.Map{}}, nil
}

// Environments are cfg's environments of kind vm, by name.
func Environments(cfg config.Config, at Paths) map[string]environment.Environment {
	out := map[string]environment.Environment{}
	for name := range cfg.Environment {
		if v, err := New(cfg, name, at); err == nil {
			out[name] = v
		}
	}
	return out
}

// Allows implements environment.Environment. The guest's egress is open, as nix needs it.
func (v VM) Allows() environment.Allows {
	return environment.Allows{Nix: true, Network: environment.NetworkOpen, OffHost: true,
		NoSharedStore: "a vm shares no directory with the host"}
}

// Preflight implements environment.Environment: Tart is asked once, as a guest is made the same whatever
// the harness, whose own is the minters of its account. That its program is in the guest is not seen here,
// as each project has a template of its own and no project is given: ReadyFor says it.
func (v VM) Preflight(ctx context.Context, harnesses ...string) []environment.Readiness {
	if len(harnesses) == 0 {
		return nil
	}
	lacks, out := v.lacks(ctx), make([]environment.Readiness, len(harnesses))
	for i, name := range harnesses {
		if !v.cfg.BoxableIn(config.KindVM, name) {
			continue // it can run no such harness
		}
		a := v.cfg.Account[v.cfg.Harness[name].AccountName()]
		out[i].Failures = slices.Clone(lacks)
		for _, m := range []struct {
			what string
			argv []string
		}{{"model_minter", a.ModelMinter}, {"github_minter", a.GitHubMinter}} {
			if len(m.argv) == 0 {
				out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: its account has no %s", name, m.what))
			} else if _, err := command.LookPath(m.argv[0], v.at.Host.Env); err != nil {
				out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: %s %v", name, m.what, err))
			}
		}
	}
	return out
}

// lacks is Preflight's failures that no harness changes. The builder is asked only for Paths.AskBuilder,
// and while there is no base, as nothing else needs it. That a project has no template is not seen here,
// as no project is given: ReadyFor says it.
func (v VM) lacks(ctx context.Context) (failures []string) {
	if err := v.ready(); err != nil {
		return []string{err.Error()}
	}
	failures = v.absent("tart", "ssh")
	base, err := v.base()
	if err != nil {
		return append(failures, err.Error())
	}
	if v.at.Tart == "" {
		return failures
	}
	all, err := v.list(ctx)
	if err != nil {
		return append(failures, err.Error())
	}
	if !has(all, base) {
		failures = append(failures, fmt.Sprintf("its base %s is not installed: run `worklog environment prepare %s`", base, v.name))
		if v.at.AskBuilder {
			if err := v.probe(ctx); err != nil {
				failures = append(failures, err.Error())
			}
		}
	}
	return failures
}

// ReadyFor implements environment.Environment: the template of c's project must be there, and have
// harness's program. It never makes one: that takes minutes. A run that has its guest already needs no
// template of today's flake.lock, but its guest must have the program, as its own template was listed.
func (v VM) ReadyFor(ctx context.Context, c environment.Checkout, harness string) error {
	if err := v.ready(); err != nil {
		return err
	}
	if c.Name != "" {
		switch name, err := v.guestOf(ctx, c); {
		case err != nil:
			return err
		case name != "":
			return v.guestHas(name, c.Repo, harness)
		}
	}
	t, _, err := v.templateReady(ctx, c.Repo)
	if err != nil {
		return err
	}
	return v.equipped(t.name(), c.Repo, harness)
}

// ready is why nothing can be made or reached: a key the configuration lacks, or no state directory.
func (v VM) ready() error {
	if keys := v.env.Missing(); len(keys) > 0 {
		return fmt.Errorf("environment %q lacks %s", v.name, strings.Join(keys, ", "))
	}
	if v.at.Dir == "" {
		return errors.New("no state directory for the vms: set HOME or XDG_STATE_HOME")
	}
	return nil
}

// absent is a line for each of programs that was not found.
func (v VM) absent(programs ...string) (lines []string) {
	at := map[string]string{"tart": v.at.Tart, "ssh": v.at.SSH, "nix": v.at.Nix, "git": v.at.Git}
	for _, p := range programs {
		if at[p] == "" {
			lines = append(lines, p+" not found on PATH")
		}
	}
	return lines
}

// able is ready, and with every one of programs found: asked before anything is made, as one that is
// missing would else be met minutes later.
func (v VM) able(programs ...string) error {
	if err := v.ready(); err != nil {
		return err
	}
	if lines := v.absent(programs...); len(lines) > 0 {
		return errors.New(strings.Join(lines, ", "))
	}
	return nil
}

// recipe is the way install makes a base. Change it with whatever makes another base of the same
// configuration, so that no base made the old way is taken for a new one: 2 is the first switched to the
// whole configuration, and those before had no number.
const recipe = "recipe 2"

// base is the name of the environment's base: another for each reference, key or disk size, all of
// which are fixed when it is installed, and for each recipe.
func (v VM) base() (string, error) {
	key, err := os.ReadFile(v.publicKey())
	if err != nil {
		return "", fmt.Errorf("the public half of ssh_key: %w", err)
	}
	return basePrefix + digest(v.env.Base, strings.TrimSpace(string(key)), fmt.Sprint(v.env.Disk()), recipe), nil
}

func (v VM) publicKey() string { return v.env.SSHKey + ".pub" }

// trunk is what a template of repo is made from: the trunk of its main checkout, and the template
// named after its flake.lock.
func (v VM) trunk(ctx context.Context, repo string) (dir, rev string, t template, err error) {
	if dir = v.cfg.Projects.Project(repo).Path; dir == "" {
		return "", "", t, fmt.Errorf("%s has no checkout: set projects.root or its path", repo)
	}
	base, err := v.base()
	if err != nil {
		return "", "", t, err
	}
	rev, show, err := checkout.Trunk(ctx, v.at.Host, dir)
	if err != nil {
		return "", "", t, fmt.Errorf("%s: %w", repo, err)
	}
	lock, err := show("flake.lock")
	if err != nil {
		return "", "", t, fmt.Errorf("%s has no flake.lock at trunk %.12s: %w", repo, rev, err)
	}
	return dir, rev, template{project: digest(repo), lock: checkout.LockHash([]byte(lock))[:10],
		base: strings.TrimPrefix(base, basePrefix), repo: repoLabel(repo)}, nil
}

// templateReady is repo's template for its trunk's flake.lock, and every machine there is; an
// environment.NotReadyError saying how to make it when it is not there.
func (v VM) templateReady(ctx context.Context, repo string) (template, []machine, error) {
	_, _, t, err := v.trunk(ctx, repo)
	if err != nil {
		return t, nil, err
	}
	all, err := v.list(ctx)
	if err == nil && !has(all, t.name()) {
		err = &environment.NotReadyError{Environment: v.name, Repo: repo,
			Lacks: fmt.Sprintf("no template ready for the flake.lock of %s's trunk", repo)}
	}
	return t, all, err
}

// builds are the programs that Build and Template run.
var builds = []string{"tart", "ssh", "nix", "git"}

// Build makes the base, if it is not there yet, and then repo's Template when repo is not "". It says
// each thing it did, or found done. What is wrong with repo is said before the base is made, which
// takes minutes.
func (v VM) Build(ctx context.Context, repo string, say func(line string)) error {
	if err := v.able(builds...); err != nil {
		return err
	}
	base, err := v.base()
	if err != nil {
		return err
	}
	if repo != "" {
		if _, _, _, err := v.trunk(ctx, repo); err != nil {
			return err
		}
	}
	if err := v.sweepUnfinished(ctx, say); err != nil {
		return err
	}
	if err := v.make(ctx, base, say, func(as string) error { return v.install(ctx, as, say) }); err != nil {
		return fmt.Errorf("the base: %w", err)
	}
	if repo == "" {
		return nil
	}
	return v.Template(ctx, repo, say)
}

// Template makes repo's template, if it is not there yet, from the base that Build made, and removes
// the templates of repo that a changed flake.lock left with no guest. It says what Build does.
func (v VM) Template(ctx context.Context, repo string, say func(line string)) error {
	if err := v.able(builds...); err != nil {
		return err
	}
	dir, rev, t, err := v.trunk(ctx, repo)
	if err != nil {
		return err
	}
	if err := v.unlisted(ctx, t, say); err != nil {
		return err
	}
	if err := v.make(ctx, t.name(), say, func(as string) error { return v.warm(ctx, t, as, repo, dir, rev, say) }); err != nil {
		return fmt.Errorf("the template of %s: %w", repo, err)
	}
	// Trunk may have moved in the minutes that took, and another preparation made its template.
	_, _, now, err := v.trunk(ctx, repo)
	if err != nil {
		return fmt.Errorf("the old templates of %s are left to the next prepare: %w", repo, err)
	}
	if now.lock != t.lock {
		say(fmt.Sprintf("the flake.lock of %s's trunk changed meanwhile: prepare it again, unless another preparation has", repo))
	}
	return v.prune(ctx, now, say)
}

// unlisted deletes the template t when what it can run was never listed, as an earlier worklog made it.
func (v VM) unlisted(ctx context.Context, t template, say func(string)) error {
	release, err := v.lock(ctx, t.name())
	if err != nil {
		return err
	}
	defer release()
	all, err := v.list(ctx)
	if err != nil || !has(all, t.name()) {
		return err
	}
	if _, err := os.Stat(v.programs(t.name())); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := v.discard(ctx, t.name()); err != nil {
		return err
	}
	say(t.name() + ": deleted, made before its programs were listed")
	return nil
}

// make has the machine called name there: made by the function given, under another name it is to
// leave stopped, unless it is there already. One preparation makes it at a time.
func (v VM) make(ctx context.Context, name string, say func(string), by func(as string) error) (err error) {
	release, err := v.lock(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	if has(all, name) {
		say(name + ": already there")
		return nil
	}
	as := unfinished(name)
	defer func() { err = errors.Join(err, v.discard(ctx, as)) }()
	if err := by(as); err != nil {
		return err
	}
	if err := v.clone(ctx, as, name); err != nil {
		return err
	}
	say(name + ": made")
	return nil
}

// lock holds what name says: the making of the machine called so, or a start in a guest (startLock).
func (v VM) lock(ctx context.Context, name string) (release func(), err error) {
	return filelock.Lock(ctx, filepath.Join(v.at.Dir, "locks", name+".lock"))
}

// errHeld is a lock that another holds.
var errHeld = errors.New("another holds the lock")

// tryLock is lock, but an errHeld when another holds it.
func (v VM) tryLock(ctx context.Context, name string) (release func(), err error) {
	once, cancel := context.WithCancel(ctx)
	cancel() // Lock tries before it waits, so this takes a free lock and waits for no other
	if release, err = v.lock(once, name); errors.Is(err, context.Canceled) {
		err = errHeld
	}
	return release, err
}

// link is the link to what nix built, of the kind given, for the base made as the machine called name. It
// keeps that from nix's garbage collector.
func (v VM) link(kind, name string) string { return filepath.Join(v.at.Dir, kind+name) }

// The kinds of link: to the installer's image, and to the system of the whole configuration.
const (
	installerLink = "installer-"
	systemLink    = "system-"
)

var links = []string{installerLink, systemLink}

// sweepUnfinished deletes the unfinished machines that nobody is making, and the links to what nix built: a
// preparation that was killed left them, a machine running perhaps, a link with no machine yet. One
// that cannot be deleted is told of and left: nothing else is made from it.
func (v VM) sweepUnfinished(ctx context.Context, say func(string)) error {
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	var left []string
	for _, m := range all {
		left = append(left, m.Name)
	}
	for _, kind := range links {
		found, err := filepath.Glob(v.link(kind, newPrefix+"*"))
		if err != nil {
			return err
		}
		for _, l := range found {
			left = append(left, strings.TrimPrefix(filepath.Base(l), kind))
		}
	}
	slices.Sort(left)
	for _, name := range slices.Compact(left) {
		rest, ok := strings.CutPrefix(name, newPrefix)
		if !ok {
			continue
		}
		release, err := v.tryLock(ctx, prefix+rest)
		if errors.Is(err, errHeld) {
			continue
		}
		if err == nil {
			err = v.discard(ctx, name)
			for _, kind := range links {
				if err == nil {
					err = removeFile(v.link(kind, name))
				}
			}
			release()
		}
		if err != nil {
			say(fmt.Sprintf("%s: left by a preparation that was killed, and still there: %v", name, err))
			continue
		}
		say(name + ": deleted, left by a preparation that was killed")
	}
	return nil
}

// install makes the base called name: an empty machine, booted with the installer's image attached,
// which installs a small system of devbox's own and powers off. It is then booted and switched to the
// system of the whole configuration, and booted again: every template of a base that does not come up
// as that system, or is not fit, would fail or be open to a password.
func (v VM) install(ctx context.Context, name string, say func(string)) error {
	if err := v.probe(ctx); err != nil {
		return err
	}
	flake, _, _ := strings.Cut(v.env.Base, "#")
	fixed, err := v.pinned(ctx, flake)
	if err != nil {
		return err
	}
	if !fixed {
		say(fmt.Sprintf("environment.%s.base %q is not pinned: when what it names changes, no new base is made; name a revision in it, as ?rev=<commit>", v.name, v.env.Base))
	}
	say("building the installer of " + v.env.Base)
	installerAt := v.link(installerLink, name)
	defer func() { _ = os.Remove(installerAt) }()
	if err := v.realise(ctx, devbox.Installer, installerAt); err != nil {
		return err
	}
	images, err := filepath.Glob(filepath.Join(installerAt, "iso", "*.iso"))
	if err != nil {
		return err
	}
	if len(images) != 1 {
		return fmt.Errorf("the installer of %s holds %d images in iso/, not one", v.env.Base, len(images))
	}
	// Before the install, as a configuration that does not build is best told of at once.
	say("building the system of " + v.env.Base)
	systemAt := v.link(systemLink, name)
	defer func() { _ = os.Remove(systemAt) }()
	if err := v.realise(ctx, toplevel, systemAt); err != nil {
		return err
	}
	system, err := os.Readlink(systemAt)
	if err != nil {
		return err
	}
	if err := v.create(ctx, name); err != nil {
		return err
	}
	if err := v.setMemory(ctx, name); err != nil {
		return err
	}
	say("installing " + v.env.Base)
	exited, err := v.start(name, "--disk", images[0]+":ro")
	if err != nil {
		return err
	}
	if err := wait(ctx, exited, v.at.Bounds.Install); err != nil {
		return fmt.Errorf("installing %s: %w", v.env.Base, err)
	}
	address, exited, err := v.boot(ctx, name, v.at.Bounds.Boot)
	if err != nil {
		return fmt.Errorf("%s was installed, but does not work: %w", v.env.Base, err)
	}
	say("switching it to its whole configuration")
	if err := v.bootNext(ctx, address, system); err != nil {
		return fmt.Errorf("switching %s to its whole configuration: %w", v.env.Base, err)
	}
	if err := v.powerOff(ctx, name, exited); err != nil {
		return err
	}
	if address, exited, err = v.boot(ctx, name, v.at.Bounds.Boot); err != nil {
		if ctx.Err() != nil {
			return err // given up on, which says nothing of the configuration
		}
		return fmt.Errorf("%s does not work once switched to its whole configuration: %w\n"+
			"one of its modules may break the boot, sshd or the network, or its lib.mkGuest may be older than this quartermaster's and not let ssh_key in", v.env.Base, err)
	}
	if err := v.ssh(ctx, address, `test "$(readlink -f /run/current-system)" = `+system+` || { echo 'it booted another system' >&2; exit 1; }`); err != nil {
		return fmt.Errorf("switching %s to its whole configuration: %w", v.env.Base, err)
	}
	if err := v.fit(ctx, address); err != nil {
		return fmt.Errorf("the whole configuration of %s: %w", v.env.Base, err)
	}
	if err := v.forgetInstaller(ctx, address, system); err != nil {
		return fmt.Errorf("removing the installer's system from %s: %w", v.env.Base, err)
	}
	return v.powerOff(ctx, name, exited)
}

// forgetInstaller leaves the guest at address, which runs system, no way back to the installer's, which
// lets root in and takes passwords: neither its generation, with its entry in the boot menu, nor the
// configuration that a nixos-rebuild with no flake would build. A link there is the caller's own file.
func (v VM) forgetInstaller(ctx context.Context, address, system string) error {
	const file = "/etc/nixos/configuration.nix"
	// The boot menu is written anew from the generations left. Synced, as Tart may stop it with no shutdown.
	return v.ssh(ctx, address, "sudo -n nix-env --profile /nix/var/nix/profiles/system --delete-generations old"+
		" && sudo -n "+system+"/bin/switch-to-configuration boot"+
		" && { test -L "+file+" || sudo -n rm -f "+file+"; } && sync")
}

// fit is what the guest at address, which runs its whole configuration, has wrong for a base. lib.mkGuest
// sees to both, but a module of the caller's can undo them, and an older lib.mkGuest left passwords on.
func (v VM) fit(ctx context.Context, address string) error {
	// Every template needs it, for its machine id, minutes into its making.
	if err := v.ssh(ctx, address, "sudo -n true"); err != nil {
		return fmt.Errorf("%s must have sudo with no password (security.sudo.wheelNeedsPassword = false): %w", v.env.SSHUser, err)
	}
	// A Match block can say otherwise than the rest, so sshd is asked what holds for an account, connecting
	// as this very ssh does. nobody stands for the accounts that no block names.
	for _, user := range []string{v.env.SSHUser, "root", "nobody"} {
		// All that a block can test is given: sshd fails on one that tests what it was not told. Counted as
		// the lines that say no, so that an sshd that does not answer is not taken for one that refuses.
		// The case of its keywords differs between OpenSSH's versions.
		if err := v.ssh(ctx, address, `test "$(sudo -n /run/current-system/sw/bin/sshd -T -C "user=`+user+
			`,$(echo $SSH_CONNECTION | awk '{ print "host=" $1 ",addr=" $1 ",laddr=" $3 ",lport=" $4 }')"`+
			` | grep -cixE '(password|kbdinteractive)authentication no')" = 2`); err != nil {
			return fmt.Errorf("sshd must refuse passwords for %s (PasswordAuthentication and KbdInteractiveAuthentication off, in Match blocks too), as this quartermaster's lib.mkGuest has it: %w", user, err)
		}
	}
	return nil
}

// toplevel is the attribute, under a NixOS configuration's `config`, of its whole system.
const toplevel = "system.build.toplevel"

// realise builds attribute, one under the `config` of the environment's guest, and links it at link.
func (v VM) realise(ctx context.Context, attribute, link string) error {
	flake, host, _ := strings.Cut(v.env.Base, "#")
	// devbox bakes the private key it is told of into the image: a guest is given none.
	_, err := v.call(ctx, "nix build", v.at.Nix, []string{devbox.ParentPublicKeyVar + "=" + v.publicKey(), devbox.PrivateKeyVar + "="},
		append(append([]string{"build", "--quiet", "--impure", "--out-link", link}, v.builders()...),
			flake+"#nixosConfigurations."+host+".config."+attribute)...)
	if err != nil && strings.Contains(err.Error(), noAttribute) {
		return fmt.Errorf("%s must name a guest made with this quartermaster's lib.mkGuest: %w", v.env.Base, err)
	}
	return err
}

// bootNext has the guest at address boot system, a NixOS system in the host's store, from its next
// start on. The running one is left as it is: it is devbox's, with another user and network setup.
func (v VM) bootNext(ctx context.Context, address, system string) error {
	if err := v.copy(ctx, address, system); err != nil {
		return err
	}
	// Synced, as Tart may stop it with no shutdown.
	return v.ssh(ctx, address, "sudo -n nix-env --profile /nix/var/nix/profiles/system --set "+system+
		" && sudo -n "+system+"/bin/switch-to-configuration boot && sync")
}

// powerOff stops the machine called name, which boot started, and waits until it is stopped. That is
// Tart's to say: the status that a stopped `tart run` exits with is not known to be 0.
func (v VM) powerOff(ctx context.Context, name string, exited <-chan error) error {
	if err := v.stop(ctx, name); err != nil {
		return err
	}
	err := wait(ctx, exited, v.at.Bounds.Stop)
	if exit := (*command.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		return fmt.Errorf("stopping %s: %w", name, err)
	}
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	for _, m := range all {
		if m.Name == name && m.State != stopped {
			return fmt.Errorf("stopping %s: it is %s", name, m.State)
		}
	}
	return nil
}

// warm makes the template t as the machine called name: a clone of its base given repo, whose checkout is dir, at its
// trunk rev, whose devshell is entered once, and what can run in there listed (equipped), then stopped. Last, it forgets its machine id, so that each guest
// makes its own as it boots: a DHCP client named after a shared one may be given another guest's address.
func (v VM) warm(ctx context.Context, t template, name, repo, dir, rev string, say func(string)) error {
	if err := v.clone(ctx, basePrefix+t.base, name); err != nil {
		return err
	}
	address, exited, err := v.boot(ctx, name, v.at.Bounds.Boot)
	if err != nil {
		return err
	}
	if err := v.ssh(ctx, address, "git init --quiet "+project); err != nil {
		return err
	}
	if err := v.push(ctx, dir, rev, address); err != nil {
		return fmt.Errorf("sending the project's trunk: %w", err)
	}
	say(fmt.Sprintf("entering the devshell at trunk %.12s, which takes minutes", rev))
	if err := v.ssh(ctx, address, "cd "+project+" && git checkout --quiet --detach "+trunkRef+" && "+v.evaluateLine(repo)+" && sync"); err != nil {
		return fmt.Errorf("entering the devshell: %w", err)
	}
	has, err := v.call(ctx, "ssh", v.at.SSH, nil, append(v.sshArgs(), v.login(address), "cd "+project+" && "+inDevshell+listPrograms)...)
	if err != nil {
		return fmt.Errorf("listing what the devshell can run: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(v.programs(t.name())), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(v.programs(t.name()), []byte(has), 0o644); err != nil {
		return err
	}
	// Emptied, not removed: systemd takes a missing one for a machine's first boot. The
	// user has sudo with no password, or the base would not have been kept.
	if err := v.ssh(ctx, address, "sudo -n truncate -s 0 /etc/machine-id && sync"); err != nil {
		return fmt.Errorf("resetting the machine id: %w", err)
	}
	return v.powerOff(ctx, name, exited)
}

// push sends rev of the main checkout in dir to the clone in the guest at address, running none of
// the project's hooks.
func (v VM) push(ctx context.Context, dir, rev, address string) error {
	from := []string{"-C", dir}
	if checkout.IsJJ(dir) {
		root, err := hosttools.Run(ctx, "jj", v.at.Host.JJ, dir, "-R", dir, "--ignore-working-copy", "git", "root")
		if err != nil {
			return err
		}
		from = []string{"--git-dir", strings.TrimSpace(root)}
	}
	// The variable, not core.sshCommand: one in the developer's environment would win over that.
	_, err := v.call(ctx, "git push", v.at.Git, []string{"GIT_SSH_COMMAND=" + v.sshCommand()}, append(from,
		"push", "--quiet", "--no-verify", "--no-follow-tags", "--recurse-submodules=no", v.login(address)+":"+project, rev+":"+trunkRef)...)
	return err
}

// prune deletes the templates of t's project made for another flake.lock than t's, but one a guest is
// cloned from. One of another base may be another environment's, so it is only told of.
func (v VM) prune(ctx context.Context, t template, say func(string)) error {
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range all {
		old, ok := parseTemplate(m.Name)
		if !ok || old.project != t.project {
			continue
		}
		guest := slices.IndexFunc(all, func(g machine) bool { return old.cloneOf(g.Name) })
		switch {
		case old.lock == t.lock && old.base == t.base:
		case old.lock == t.lock:
			say(fmt.Sprintf("%s: kept, of another base: `tart delete %s` if no environment uses that base", m.Name, m.Name))
		case guest >= 0:
			say(fmt.Sprintf("%s: kept, of another flake.lock, for its guest %s", m.Name, all[guest].Name))
		default:
			if err := v.discard(ctx, m.Name); err != nil {
				errs = append(errs, err)
				continue
			}
			say(m.Name + ": deleted, of another flake.lock")
		}
	}
	return errors.Join(errs...)
}

// Guest is a run's guest, started.
type Guest struct {
	Name string
	// SSH is the command line that reaches it, to which the command to run there is added.
	SSH []string
}

// StartGuest makes the guest of the run called run of repo, a clone of repo's template, and starts it.
// It returns once the guest answers over ssh; one that does not in time is deleted. The guest runs
// until StopGuest, whatever becomes of this process.
//
// A run that has a guest already is refused. When the caller knows of none, a worklog killed in here
// left it, running perhaps and given to nobody, and its template is kept for it: the caller must call
// StopGuest, then start again. Sweep deletes one that no caller comes back for (disposableMark).
func (v VM) StartGuest(ctx context.Context, repo, run string) (Guest, error) {
	if err := v.able("tart", "ssh"); err != nil {
		return Guest{}, err
	}
	release, err := v.lock(ctx, guestRun(repo, run))
	if err != nil {
		return Guest{}, err
	}
	defer release()
	t, all, err := v.templateReady(ctx, repo)
	if err != nil {
		return Guest{}, err
	}
	for _, m := range all {
		if strings.HasPrefix(m.Name, guestRun(repo, run)) {
			return Guest{}, fmt.Errorf("the run already has a guest, %s, which must be stopped first", m.Name)
		}
	}
	name := t.guest(repo, run)
	// Before it is there, as this process may be killed at any time.
	if err := v.markDisposable(guestRun(repo, run)); err != nil {
		return Guest{}, err
	}
	if err := v.clone(ctx, t.name(), name); err != nil {
		return Guest{}, errors.Join(err, removeFile(v.disposableMark(guestRun(repo, run)))) // Tart clones whole or not at all
	}
	address, _, err := v.boot(ctx, name, v.at.Bounds.Boot)
	if err != nil {
		_, derr := v.discardRun(ctx, []machine{{Name: name}}, guestRun(repo, run))
		return Guest{}, errors.Join(err, derr)
	}
	return v.guest(name, address), nil
}

// guest is the guest called name, which answers at address.
func (v VM) guest(name, address string) Guest {
	return Guest{Name: name, SSH: append(append([]string{v.at.SSH}, v.sshArgs()...), v.login(address))}
}

// StopGuest stops and deletes the guest of the run called run of repo, if there is one, then the
// templates of repo that were kept for it alone. An err is a guest that may still be there; once it is
// gone, what went wrong with the templates is a warning, as the next Build deletes them.
func (v VM) StopGuest(ctx context.Context, repo, run string) (warnings []string, err error) {
	if err := v.ready(); err != nil {
		return nil, err
	}
	release, err := v.lock(ctx, guestRun(repo, run))
	if err != nil {
		return nil, err
	}
	defer release()
	all, err := v.list(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := v.discardRun(ctx, all, guestRun(repo, run)); err != nil {
		return nil, err
	}
	_, _, t, err := v.trunk(ctx, repo)
	if err == nil {
		err = v.prune(ctx, t, func(string) {})
	}
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("the old templates of %s are left to the next prepare: %v", repo, err))
	}
	return warnings, nil
}

// boot starts the machine called name, with the environment's memory, and waits up to bound until it
// answers over ssh at address. One that does not in time goes on starting. From here on it is no guest at
// rest (restedMark).
func (v VM) boot(ctx context.Context, name string, bound time.Duration) (address string, exited <-chan error, err error) {
	if err := removeFile(v.restedMark(name)); err != nil {
		return "", nil, err
	}
	if err := v.setMemory(ctx, name); err != nil {
		return "", nil, err
	}
	if exited, err = v.start(name); err != nil {
		return "", nil, err
	}
	address, err = v.answer(ctx, name, exited, bound)
	return address, exited, err
}

// answer waits until the machine called name, which was started, answers over ssh at address. Every guest
// has the same keys, so it is known by its MAC address, asked for inside: another one that answers there,
// given the same address, is not taken for it. exited ends the wait; nil is a machine that another process
// started.
func (v VM) answer(ctx context.Context, name string, exited <-chan error, bound time.Duration) (address string, err error) {
	mac, err := v.mac(ctx, name)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	last := errors.New("it was not asked yet")
	for {
		out, err := v.tart(ctx, "ip", name)
		if address = strings.TrimSpace(out); err == nil {
			err = v.ssh(ctx, address, "grep -qixF "+mac+" /sys/class/net/*/address || { echo 'another machine answers at its address' >&2; exit 1; }")
		}
		if err == nil {
			return address, nil
		}
		if ctx.Err() == nil {
			last = err
		}
		select {
		case err := <-exited:
			return "", fmt.Errorf("%s stopped before it answered over ssh: %w", name, orStopped(err))
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return "", fmt.Errorf("waiting for %s: %w", name, ctx.Err())
			}
			return "", fmt.Errorf("%s did not answer over ssh within %s: %w", name, bound, last)
		case <-time.After(v.at.Bounds.Poll):
		}
	}
}

func orStopped(err error) error {
	if err == nil {
		return errors.New("it powered off")
	}
	return err
}

// discard stops and deletes the machine called name, if there is one, and its log. It goes on when
// ctx has ended, for a time: what a caller gave up on is still cleaned up.
func (v VM) discard(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), v.at.Bounds.Stop)
	defer cancel()
	state := func() (string, error) { // "" when there is none
		all, err := v.list(ctx)
		if i := slices.IndexFunc(all, func(m machine) bool { return m.Name == name }); i >= 0 {
			return all[i].State, err
		}
		return "", err
	}
	if err := v.halt(ctx, name); err != nil {
		return err
	}
	was, err := state()
	if err != nil || was == "" {
		return err
	}
	if was == running {
		if err := v.stop(ctx, name); err != nil {
			// It may have powered off by itself meanwhile, which Tart calls an error.
			if now, listErr := state(); listErr != nil || now == running {
				return errors.Join(err, listErr)
			}
		}
	}
	if err := v.delete(ctx, name); err != nil {
		return err
	}
	return errors.Join(removeFile(v.log(name)), removeFile(v.programs(name)), removeFile(v.restedMark(name)))
}

// discardRun discards the guest that all has of run, as guestRun names it, then its disposableMark, which
// stays when the guest does. gone is what it deleted. The guest's lock is the caller's.
func (v VM) discardRun(ctx context.Context, all []machine, run string) (gone []string, err error) {
	for _, m := range all {
		if !strings.HasPrefix(m.Name, run) {
			continue
		}
		if err := v.discard(ctx, m.Name); err != nil {
			return gone, err
		}
		gone = append(gone, m.Name)
	}
	return gone, removeFile(v.disposableMark(run))
}

// halt stops the machine called name and waits for the end of its `tart run`, when this process started
// it. Tart lists a machine as running, and stops it, only some time after its start: one deleted before
// that would run on, with no name left to stop it by. So it is stopped until it ends, and kept, with an
// error, when it does not before ctx does.
func (v VM) halt(ctx context.Context, name string) error {
	held, ok := v.started.Load(name)
	if !ok {
		return nil
	}
	exited := held.(<-chan error) // closed at its end, so it may have been read already
	var refused error
	for pause := time.Duration(0); ; pause = v.at.Bounds.Poll {
		select {
		case <-exited: //nolint:errcheck // whatever its status, it ended
			v.started.Delete(name)
			return nil
		case <-ctx.Done():
			return fmt.Errorf("%s is kept, as it did not stop within %s: %w", name, v.at.Bounds.Stop, errors.Join(ctx.Err(), refused))
		case <-time.After(pause):
			refused = v.stop(ctx, name)
		}
	}
}

// removeFile removes the file at path, if there is one.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// probe is why the base's builder cannot build, nil when it does: a build of one line, new each time,
// for the guest's system, so nix asks the builder that the base would go to. A builder that is stopped
// makes nix wait for minutes.
func (v VM) probe(ctx context.Context) error {
	bound, cancel := context.WithTimeout(ctx, v.at.Bounds.Builder)
	defer cancel()
	expr := fmt.Sprintf(`derivation { name = "qm-vm-probe"; system = %q; builder = "/bin/sh"; args = [ "-c" "echo %s > $out" ]; }`, guestSystem, rand.Text())
	_, err := v.call(bound, "nix build", v.at.Nix, nil,
		append(append([]string{"build", "--quiet", "--no-link", "--option", "substitute", "false"}, v.builders()...), "--expr", expr)...)
	switch {
	case err == nil:
		return nil
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("the builder of its base did not answer within %s: start it, or name another with environment.%s.builders", v.at.Bounds.Builder, v.name)
	}
	return fmt.Errorf("the builder of its base cannot build for %s: %w", guestSystem, err)
}

// builders is the option that says which builder builds the base; none leaves it to nix's own setting.
func (v VM) builders() []string {
	if v.env.Builders == nil {
		return nil
	}
	return []string{"--option", "builders", *v.env.Builders}
}

// wait waits, up to bound, for the end of a machine started, which exited gives.
func wait(ctx context.Context, exited <-chan error, bound time.Duration) error {
	select {
	case err := <-exited:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(bound):
		return fmt.Errorf("it was still running after %s", bound)
	}
}

func has(all []machine, name string) bool {
	return slices.ContainsFunc(all, func(m machine) bool { return m.Name == name })
}
