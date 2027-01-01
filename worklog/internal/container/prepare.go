package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Project is what a volume is made for.
type Project struct {
	Repo string // owner/repo
	Lock string // the hash of the flake.lock of its trunk
	// Send puts an archive of trunk's files on the machine, a .tar.gz with one directory, and gives its path; done
	// removes it. It is called only when the volume must be made.
	Send func(ctx context.Context) (archive string, done func() error, err error)
	// Impure is a devshell that evaluates only impurely, as devenv's.
	Impure bool
}

// undoWait bounds the removal of something half made.
const undoWait = time.Minute

// PrepareBase makes the base image, unless it is there, and gives its id. It says each thing it does, or found done.
func (s Store) PrepareBase(ctx context.Context, say func(string)) (id string, err error) {
	release, err := s.lock(ctx, s.baseKey())
	if err != nil {
		return "", err
	}
	defer release()
	if id, err = s.image(ctx); err != nil {
		return "", err
	}
	if id != "" {
		say(s.Tag() + ": already there")
		return id, nil
	}
	say(fmt.Sprintf("building the image of %s: it is made once, so name another revision there to have it made again", s.Base))
	out, err := s.run(ctx, "nix", "build", "--quiet", "--no-link", "--print-out-paths", s.Base)
	if err != nil {
		return "", fmt.Errorf("the base: %w", err)
	}
	archives := strings.Fields(out)
	if len(archives) != 1 {
		return "", fmt.Errorf("the base: %s builds %d things, not one image: it must be made with this quartermaster's lib.mkContainer", s.Base, len(archives))
	}
	said, err := s.docker(ctx, "load", "--quiet", "--input", archives[0])
	if err != nil {
		return "", fmt.Errorf("the base: %w", err)
	}
	loaded := loadedImage(said)
	if loaded == "" {
		return "", fmt.Errorf("the base: Docker names no image that it loaded from %s", archives[0])
	}
	if _, err := s.docker(ctx, "tag", loaded, s.Tag()); err != nil {
		return "", fmt.Errorf("the base: %w", err)
	}
	if id, err = s.image(ctx); err == nil && id == "" {
		err = errors.New("the base: Docker does not list the image it loaded")
	}
	if err != nil {
		return "", err
	}
	// With its Tag alone, the image is freed when that goes. An id is no name to drop.
	if !strings.HasPrefix(loaded, "sha256:") && loaded != s.Tag() {
		if _, err := s.docker(ctx, "image", "rm", loaded); err != nil {
			say(fmt.Sprintf("%s: it keeps the name %s too: %v", s.Tag(), loaded, err))
		}
	}
	say(s.Tag() + ": made")
	return id, nil
}

// loadedImage is the name, or the id, of the image that `docker load` says it loaded.
func loadedImage(said string) string {
	for l := range strings.Lines(said) {
		for _, start := range []string{"Loaded image: ", "Loaded image ID: "} {
			if name, ok := strings.CutPrefix(strings.TrimSpace(l), start); ok {
				return name
			}
		}
	}
	return ""
}

// Prepare makes the base image, then p's volume, unless they are there. Docker fills the new volume with the image's
// store as it is first mounted, and the devshell is entered once in a container with no agent and no credential, on
// Docker's ordinary network. What the project's last volume has of it is taken from there. A volume that is not
// finished is removed, and one that a killed preparation left is made again.
func (s Store) Prepare(ctx context.Context, p Project, say func(string)) (err error) {
	image, err := s.PrepareBase(ctx, say)
	if err != nil {
		return err
	}
	volume := s.Volume(p.Repo, p.Lock)
	release, err := s.lock(ctx, volume)
	if err != nil {
		return err
	}
	defer release()
	if _, ok, err := s.find(ctx, volume, image); err != nil {
		return err
	} else if ok {
		say(volume + ": already there")
		return nil
	}
	undo := func(ctx context.Context) error {
		if err := s.removeContainers(ctx, "label="+prepareLabel+"="+volume); err != nil {
			return err
		}
		return s.removeVolume(ctx, volume)
	}
	if err := undo(ctx); err != nil {
		return fmt.Errorf("removing what an earlier preparation left: %w", err)
	}
	last, err := s.Last(ctx, p.Repo, volume)
	if err != nil {
		return err
	}
	say("sending the files of trunk")
	archive, done, err := p.Send(ctx)
	if err != nil {
		return fmt.Errorf("sending the trunk's files: %w", err)
	}
	defer func() { err = errors.Join(err, done()) }()
	defer func() {
		if err != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoWait)
			defer cancel()
			err = errors.Join(err, undo(ctx))
		}
	}()
	if _, err := s.docker(ctx, "volume", "create", "--label", projectLabel+"="+digest(p.Repo), volume); err != nil {
		return err
	}
	say("entering the devshell of " + p.Repo + ", which may take minutes")
	args := []string{"run", "--rm", "--init", "--pull", "never", "--user", Root, "--label", prepareLabel + "=" + volume,
		"--mount", mount("volume", volume, StoreTarget, false), "--mount", mount("bind", archive, trunkArchive, true)}
	if last != "" {
		args = append(args, "--mount", mount("volume", last, lastStore+StoreTarget, false))
	}
	args = append(args, "--entrypoint", "/bin/sh", image, "-c", prepareScript, "sh", evaluation(p.Impure))
	listed, err := s.docker(ctx, args...)
	if err != nil {
		return fmt.Errorf("entering the devshell of %s: %w", p.Repo, err)
	}
	kept := record{Image: image, Made: time.Now().UTC(), Programs: strings.Fields(listed)}
	slices.Sort(kept.Programs)
	kept.Programs = slices.Compact(kept.Programs)
	if kept.Created, err = s.created(ctx, volume); err != nil {
		return err
	}
	b, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	if err := machine.MkdirAll(ctx, s.Machine, s.Dir); err != nil {
		return err
	}
	if err := s.Machine.WriteFile(ctx, s.record(volume), b, 0o644); err != nil {
		return err
	}
	say(volume + ": made")
	return nil
}

// Prune removes the volumes of p's project for another flake.lock than p's, but one that a container has mounted. One of
// p's lock and another base may be another environment's, and is told of: package upkeep removes it once it is none's.
func (s Store) Prune(ctx context.Context, p Project, say func(string)) error {
	all, err := s.volumes(ctx, "label="+projectLabel+"="+digest(p.Repo))
	if err != nil {
		return err
	}
	for _, v := range all {
		lock, ok := lockOf(v)
		switch {
		case !ok || v == s.Volume(p.Repo, p.Lock):
		case lock == lockKey(p.Lock):
			say(fmt.Sprintf("%s: kept, of another base: once no environment uses that, bosun's ticks remove it, or, with [prepare] auto off, `docker volume rm %s` does", v, v))
		default:
			if err := s.removeVolume(ctx, v); err != nil {
				if ctx.Err() != nil {
					return err
				}
				say(fmt.Sprintf("%s: kept, of another flake.lock: %v", v, err))
				continue
			}
			say(v + ": deleted, of another flake.lock")
		}
	}
	return nil
}

// Last is the volume of repo that was finished last, of any base, but the one called next: what next is filled from. It is
// "" for none.
func (s Store) Last(ctx context.Context, repo, next string) (name string, err error) {
	all, err := s.volumes(ctx, "label="+projectLabel+"="+digest(repo))
	var made time.Time
	for _, v := range all {
		if v == next {
			continue
		}
		kept, ok, err := s.recall(ctx, v)
		if err != nil {
			return "", err
		}
		if ok && kept.Made.After(made) {
			name, made = v, kept.Made
		}
	}
	return name, err
}

// removeVolume removes volume's record, then volume, if it is there. Docker refuses one that a container has mounted, which then keeps its
// record. One whose removal was given up on has none, as Docker may go on and finish it: it is half made until then, to be made again or removed.
func (s Store) removeVolume(ctx context.Context, volume string) error {
	there, err := s.volumes(ctx, "name="+volume)
	if err != nil {
		return err
	}
	kept, err := s.Machine.CopyOut(ctx, s.record(volume), maxSaid)
	recorded := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := machine.Remove(ctx, s.Machine, s.record(volume)); err != nil || !slices.Contains(there, volume) {
		return err
	}
	rm := []string{"volume", "rm", volume}
	_, err = s.Machine.Run(ctx, machine.Command{Program: "docker", Args: rm, MaxOutput: maxSaid})
	refused := (*command.ExitError)(nil)
	back := recorded && errors.As(err, &refused)
	err = command.Failure("docker", rm[:2], err)
	if back {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoWait)
		defer cancel()
		err = errors.Join(err, s.Machine.WriteFile(ctx, s.record(volume), kept, 0o644))
	}
	return err
}

func (s Store) lock(ctx context.Context, name string) (release func(), err error) {
	release, err = filelock.Lock(ctx, filepath.Join(s.Locks, name+".lock"))
	if err != nil {
		return nil, fmt.Errorf("waiting for another preparation: %w", err)
	}
	return release, nil
}

// mount is a value of docker's --mount, which it reads as a line of CSV.
func mount(kind, source, target string, readOnly bool) string {
	field := func(name, value string) string {
		return `"` + name + "=" + strings.ReplaceAll(value, `"`, `""`) + `"`
	}
	out := "type=" + kind + "," + field("source", source) + "," + field("target", target)
	if readOnly {
		out += ",readonly"
	}
	return out
}
