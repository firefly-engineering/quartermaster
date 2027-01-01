package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// The environment of kind container (ADR 0037) is a boundary whose playpen starts the agent in a Docker container,
// which it supervises from outside, rather than in its own sandbox. All but that is a playpen's run: the checkout is a
// directory of its machine, mounted at its own path, the policy and the tokens are outside it, and what comes back is
// collected the same way. What differs is here: the toolchain is the container's own, from the image and the volume
// that package container keeps, and must be there before a launch, on this machine too.

// contained is what a run in a container has of its own.
type contained struct {
	container.Ready
	program string // the harness's, by its name inside
	impure  bool   // as container.Project's
}

// containerEnv is the environment of kind container that a boundary is.
type containerEnv struct {
	name string // the environment's, in the configuration
	base string
}

// asContainer is b as the environment of kind container called name.
func (b boundary) asContainer(name string) boundary {
	b.container = &containerEnv{name: name, base: b.cfg.Environment[name].Base}
	return b
}

// store is the images and volumes of b, a container's.
func (b boundary) store() container.Store {
	s := container.Store{Machine: b.p.machine(), Dir: filepath.Join(b.p.Dir, "containers"),
		Locks: filepath.Join(b.p.local(), "locks", "container", cmp.Or(b.on, "+here"))}
	if b.container != nil {
		s.Base = b.container.base
	}
	return s
}

// Containers is what the containers of a machine start from, whatever their environment and project, for package upkeep to
// prune.
type Containers struct{ b boundary }

// ContainersOf is the Containers of the machine that e, a playpen or a container, is on. ok is false when there is nothing of the
// worklog's to look for: this machine, where no preparation ever ran, so that one with no Docker is not asked for it, or another
// that has nowhere for a run.
func ContainersOf(e environment.Environment) (c Containers, ok bool) {
	b, ok := e.(boundary)
	if !ok || b.p.Dir == "" || b.p.local() == "" {
		return c, false
	}
	b.container = nil
	if b.p.Machine == nil {
		if _, err := os.Stat(b.store().Locks); err != nil {
			return c, false
		}
	}
	return Containers{b}, true
}

// Look has do look at them, bounded. The Store has no Base.
func (c Containers) Look(ctx context.Context, do func(context.Context, container.Store) error) error {
	return c.b.step(ctx, func(ctx context.Context) error { return do(ctx, c.b.store()) })
}

// Remove is container.Store.Remove, bounded: a volume is a whole nix store of small files, which takes a while.
func (c Containers) Remove(ctx context.Context, name string) error {
	return c.b.bounded(ctx, machine.TransferWait, machine.TransferWait, func(ctx context.Context) error { return c.b.store().Remove(ctx, name) })
}

// hereWait bounds a look at this machine's Docker, as the vm kind's at Tart is: a daemon that hangs would hold up bosun's
// tick, which looks at it.
const hereWait = 10 * time.Second

// step is do, a look at b's machine, bounded.
func (b boundary) step(ctx context.Context, do func(context.Context) error) error {
	return b.bounded(ctx, hereWait, machine.StepWait, do)
}

// bounded is do, on b's machine, for no longer than here on this one, and there on another.
func (b boundary) bounded(ctx context.Context, here, there time.Duration, do func(context.Context) error) error {
	if b.p.Machine == nil {
		bounded, cancel := context.WithTimeout(ctx, here)
		defer cancel()
		err := do(bounded)
		if err != nil && bounded.Err() != nil && ctx.Err() == nil {
			return fmt.Errorf("what was asked of this machine's Docker did not finish within %s, so its daemon may hang: %w", here, errors.Join(bounded.Err(), err))
		}
		return err
	}
	a := b.there()
	return a.said(a.within(ctx, there, do))
}

// containerSystem ends the nix system of a machine whose Docker playpen can supervise.
const containerSystem = "-linux"

// preflightContained is Preflight in a container: what every harness shares is looked at once, on the run's machine, and
// the minters here. The harness's own program is inside, which only ReadyFor can tell of, given a project.
// Base image version comparison lives in CheckVersions so dispatch does not start one-shot containers.
func (b boundary) preflightContained(ctx context.Context, harnesses []string) []environment.Readiness {
	out := make([]environment.Readiness, len(harnesses))
	var shared []string
	looked := false
	for i, h := range harnesses {
		if !b.cfg.Boxable(h) {
			continue
		}
		if err := b.cfg.CanGoElsewhere(h, config.KindContainer); err != nil {
			out[i].Failures = []string{err.Error()}
			continue
		}
		if !looked {
			looked = true
			var err error
			if shared, err = b.Ground(ctx); err != nil {
				shared = []string{err.Error()}
			}
		}
		for _, why := range shared {
			out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: %s", h, why))
		}
		for _, m := range b.there().minters(h, "") {
			if _, err := resolve(m.argv[0], b.p.Host.Env); err != nil {
				out[i].Failures = append(out[i].Failures, fmt.Sprintf("harness %s: %s %v", h, m.key, err))
			}
		}
	}
	return out
}

// CheckVersions implements environment.VersionChecker: when b is a container environment and its base
// image is built already, each harness's version in the image is compared with this machine's.
// Errors looking up the base image or probing a version become warnings, never failures.
func (b boundary) CheckVersions(ctx context.Context, harnesses ...string) [][]string {
	out := make([][]string, len(harnesses))
	if b.container == nil || len(harnesses) == 0 {
		return out
	}
	var imageID string
	var imageErr error
	looked := false
	type versionProbe struct {
		out     []byte
		present bool
		err     error
	}
	probed := map[string]versionProbe{}
	tag := b.store().Tag()
	for i, h := range harnesses {
		if !b.cfg.Boxable(h) || b.cfg.CanGoElsewhere(h, config.KindContainer) != nil {
			continue
		}
		hc := b.cfg.Harness[h]
		args, ok := environment.VersionArgs(hc.Kind)
		if !ok {
			continue
		}
		if !looked {
			looked = true
			imageErr = b.step(ctx, func(ctx context.Context) error {
				var err error
				imageID, err = b.store().Image(ctx)
				return err
			})
		}
		if imageErr != nil {
			if w := environment.CompareVersionWarning(h, "image "+tag, hc.Kind, nil, imageErr, nil); w != "" {
				out[i] = append(out[i], w)
			}
			continue
		}
		if imageID == "" {
			continue
		}
		prog := hc.SandboxName()
		res, done := probed[prog]
		if !done {
			if stepErr := b.step(ctx, func(ctx context.Context) error {
				res.out, res.present, res.err = b.store().ImageVersion(ctx, imageID, prog, args...)
				return res.err
			}); stepErr != nil {
				res.present, res.err = true, stepErr
			}
			probed[prog] = res
		}
		if res.present {
			w := environment.CompareVersionWarning(h, "image "+tag, hc.Kind, res.out, res.err, func() ([]byte, bool, error) {
				return environment.ReadLocalVersion(ctx, b.p.Host, []string{hc.SandboxProgram(), hc.Program()}, args)
			})
			if w != "" {
				out[i] = append(out[i], w)
			}
		}
	}
	return out
}

// containedVersion reads the harness's version inside the container image and volume.
// Returns "" when unknown, absent or unreadable; never fails a launch.
func (b boundary) containedVersion(ctx context.Context, c *contained, kind string) string {
	if c == nil {
		return ""
	}
	args, ok := environment.VersionArgs(kind)
	if !ok {
		return ""
	}
	var out []byte
	var present bool
	var err error
	if b.step(ctx, func(ctx context.Context) error {
		out, present, err = b.store().VolumeVersion(ctx, c.Image, c.Volume, c.program, args...)
		return nil
	}) != nil || !present || err != nil {
		return ""
	}
	v, err := environment.ParseVersion(kind, string(out))
	if err != nil {
		return ""
	}
	return v.String()
}

// Ground implements environment.Grounded: a container rests on a Docker that playpen can supervise.
func (b boundary) Ground(ctx context.Context) (lacks []string, err error) {
	if b.container == nil {
		return nil, nil
	}
	err = b.step(ctx, func(ctx context.Context) (err error) {
		lacks, err = b.lacksContainer(ctx)
		return err
	})
	return lacks, err
}

// lacksContainer is what b's machine lacks of what starts any container, one line each.
func (b boundary) lacksContainer(ctx context.Context) ([]string, error) {
	if keys := b.cfg.Environment[b.container.name].Missing(); len(keys) > 0 {
		return []string{fmt.Sprintf("environment %q lacks %s", b.container.name, strings.Join(keys, ", "))}, nil
	}
	if b.p.Machine != nil {
		var err error
		if b, err = b.known(ctx); err != nil {
			return nil, err
		}
	}
	if system := b.p.system(); !strings.HasSuffix(system, containerSystem) {
		return []string{fmt.Sprintf("a container needs a Linux machine, and this one is %s", system)}, nil
	}
	var out []string
	_, missing, err := machine.Locate(ctx, b.p.machine(), b.command, "docker")
	if err != nil {
		return nil, err
	}
	for _, program := range []string{b.command, "docker"} {
		if why := missing[program]; why != "" {
			out = append(out, why)
		}
	}
	if missing["docker"] == "" {
		why, err := b.store().Lacks(ctx)
		if err != nil {
			return nil, err
		}
		if why != "" {
			out = append(out, why)
		}
	}
	if b.p.Dir == "" || b.p.Agents == "" || b.p.local() == "" {
		return append(out, errNoState.Error()), nil
	}
	return out, nil
}

// trunk is the project of repo as its volume is made for, at the trunk of its checkout on this machine, with no Send.
func (b boundary) trunk(ctx context.Context, repo string) (p container.Project, rev string, err error) {
	at := b.cfg.Projects.Project(repo)
	if at.Path == "" {
		return p, "", fmt.Errorf("%s has no checkout: set projects.root or its path", repo)
	}
	rev, show, err := checkout.TrunkOf(ctx, b.p.tools(), at.Path, checkout.IsJJ(at.Path))
	if err != nil {
		return p, "", fmt.Errorf("%s: %w", repo, err)
	}
	lock, err := show("flake.lock")
	if err != nil {
		return p, "", fmt.Errorf("%s has no flake.lock at trunk %.12s: a container's devshell is the project's own flake's: %w", repo, rev, err)
	}
	return container.Project{Repo: repo, Lock: checkout.LockHash([]byte(lock)), Impure: at.IsDevenv()}, rev, nil
}

// complete refuses a b that has nowhere for what it keeps, or no base.
func (b boundary) complete() error {
	switch keys := b.cfg.Environment[b.container.name].Missing(); {
	case len(keys) > 0:
		return fmt.Errorf("environment %q lacks %s", b.container.name, strings.Join(keys, ", "))
	case b.p.Dir == "" && b.p.Machine != nil:
		return fmt.Errorf("machine.%s.workspace_root is not set: it names the directory there for the runs' checkouts", b.on)
	case b.p.Dir == "" || b.p.local() == "":
		return errNoState
	}
	return nil
}

// preparedContained is Prepared in a container.
func (b boundary) preparedContained(ctx context.Context, repo string) (name string, r container.Ready, ready bool, err error) {
	if err := b.complete(); err != nil {
		return "", r, false, err
	}
	s := b.store()
	if repo == "" {
		return s.Tag(), r, false, errors.New("a container's base is prepared with a project's volume")
	}
	p, _, err := b.trunk(ctx, repo)
	if err != nil {
		return "", r, false, err
	}
	err = b.step(ctx, func(ctx context.Context) (err error) {
		r, ready, err = s.Find(ctx, repo, p.Lock)
		return err
	})
	return s.Volume(repo, p.Lock), r, ready, err
}

// startsFrom is what a run of c's project on harness starts from in b, a container's. It is an environment.NotReadyError
// when there is no volume for the flake.lock of trunk, or when that has no program that the run needs. It makes nothing.
func (b boundary) startsFrom(ctx context.Context, repo, harness string) (*contained, error) {
	name, ready, ok, err := b.preparedContained(ctx, repo)
	if err != nil {
		return nil, err
	}
	refuse := func(lacks, first string) error {
		e := &environment.NotReadyError{Machine: b.on, Repo: repo, Lacks: lacks, First: first}
		if b.on == "" {
			e.Environment = b.container.name
		}
		return e
	}
	if !ok {
		return nil, refuse(fmt.Sprintf("no volume ready for the flake.lock of %s's trunk", repo), "")
	}
	at := b.cfg.Projects.Project(repo)
	run := &contained{Ready: ready, program: b.cfg.Harness[harness].SandboxName(), impure: at.IsDevenv()}
	needs := []string{run.program, "git"}
	if checkout.IsJJ(at.Path) {
		needs = append(needs, "jj")
	}
	for _, program := range needs {
		if !slices.Contains(ready.Programs, program) {
			return nil, refuse(fmt.Sprintf("containers of %s with no %q, which a run on harness %s needs, and the worklog installs none", repo, program, harness),
				fmt.Sprintf("add it to the image, whose `base` must then name the new one, or to the project's devshell, run `docker volume rm %s` where it is", name))
		}
	}
	return run, nil
}

// prepareContained is PrepareFor in a container. With no repo it makes the base alone.
func (b boundary) prepareContained(ctx context.Context, repo string, say func(string)) error {
	if err := b.complete(); err != nil {
		return err
	}
	s := b.store()
	if repo == "" {
		_, err := s.PrepareBase(ctx, say)
		return b.there().said(err)
	}
	p, rev, err := b.trunk(ctx, repo)
	if err != nil {
		return err
	}
	p.Send = func(ctx context.Context) (string, func() error, error) {
		m, sent := b.p.machine(), path.Join(s.Dir, "sent-"+s.Volume(repo, p.Lock))
		done := func() error { return machine.Undo(ctx, m, sent) }
		// What a preparation that was killed left goes first.
		err := errors.Join(machine.Remove(ctx, m, sent), machine.MkdirAll(ctx, m, sent))
		if err != nil {
			return "", done, err
		}
		archive, err := b.p.sendTrunk(ctx, b.run(environment.Run{Checkout: environment.Checkout{Repo: repo}}), rev, sent)
		if err != nil {
			return "", done, errors.Join(err, done())
		}
		return archive, done, nil
	}
	if err := s.Prepare(ctx, p, say); err != nil {
		return b.there().said(err)
	}
	// Trunk may have moved in the minutes that took, and an older volume be what another preparation makes.
	now, _, err := b.trunk(ctx, repo)
	if err != nil {
		return fmt.Errorf("the volume is prepared, but the older ones of %s are left to the next prepare: %w", repo, err)
	}
	if now.Lock != p.Lock {
		say(fmt.Sprintf("the flake.lock of %s's trunk changed meanwhile: prepare it again, unless another preparation has", repo))
		return nil
	}
	return b.there().said(s.Prune(ctx, p, say))
}

// removeContainer removes the container of the run in c, if playpen left one: before its checkout, which it has mounted.
func (b boundary) removeContainer(ctx context.Context, c environment.Checkout) error {
	if err := b.store().RemoveRun(ctx, c.Path); err != nil {
		return fmt.Errorf("its container may be there still: %w", err)
	}
	return nil
}

// givenDir holds, in a run's own directory, what its container is given: the script it starts, and the run's identity.
// The policy grants it as one directory, read-only.
const givenDir = "given"

// writeLaunch writes the script that r's container starts in dir, a givenDir, and returns its path.
func writeLaunch(ctx context.Context, m machine.Machine, dir string, r Run) (string, error) {
	at := filepath.Join(dir, "launch")
	return at, m.WriteFile(ctx, at, container.Launch(r.Contained.program, r.Checkout, r.Contained.impure), 0o755)
}

// containerTableOf is the policy's `container` table for c.
func containerTableOf(c *contained) *containerTable {
	if c == nil {
		return nil
	}
	return &containerTable{Image: c.Image, Egress: "open", User: container.Root,
		Mounts: []mount{{Source: c.Volume, Target: container.StoreTarget, Mode: "readwrite"}}}
}

// refusedInside is refused, or the refusal of the script in the container, as an error; nil when screen shows neither.
func refusedInside(screen []byte) error {
	if err := refused(screen); err != nil {
		return err
	}
	return awayRefused(screen)
}
