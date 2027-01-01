// Package container keeps what the runs of a `container` environment start from on a machine (ADR 0037): the base image,
// built there with nix from the flake the configuration names, and for each project a Docker volume with nix's store, made
// from the image and holding the devshell of the project's trunk. It drives the `docker` and `nix` of a [machine.Machine]
// and knows nothing of runs but how the agent of one starts ([Launch]) and how its container is removed ([Store.RemoveRun]):
// the launch itself is package sandbox's, through playpen, which starts the container.
//
// container.go is the client of Docker and what is looked at before a launch ([Store.Lacks], [Store.Find]); prepare.go
// makes the image and the volume ([Store.Prepare]) and removes the volumes of older locks ([Store.Prune]); stock.go lists and
// removes what there is of every base and project ([Store.Stock]), for package upkeep to prune; launch.go holds the scripts
// that run inside.
package container

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Store is the images and volumes of one base on a machine.
type Store struct {
	Machine machine.Machine
	Base    string // the flake reference of the image, <flake>#<name>
	Dir     string // on Machine: what is kept of each volume
	Locks   string // on this machine, for this Machine alone: one preparation of a thing at a time
}

// The names of what the worklog makes in Docker, whose <> are hashes but for the last, which is for a reader.
//
//	qm-container-base:<base>                       an image
//	qm-container-<project>-<lock>-<base>-<repo>    a volume
const (
	prefix     = "qm-container-"
	repository = prefix + "base"
)

// The labels on what the worklog makes: a volume's project, and the volume that a container prepares.
const (
	projectLabel = "quartermaster.project"
	prepareLabel = "quartermaster.prepares"
)

// runLabel is playpen's, on the container and the network of each of its runs.
const runLabel = "playpen.run"

// recipe is the way a volume is made. Change it with whatever makes another volume of the same base and lock.
const recipe = "recipe 1"

// maxSaid bounds what a program there writes.
const maxSaid = 64 << 20

func (s Store) baseKey() string { return digest(s.Base, recipe) }

// Tag is the name of the base image.
func (s Store) Tag() string { return repository + ":" + s.baseKey() }

// Volume is the name of the volume of project repo for a flake.lock whose hash is lock.
func (s Store) Volume(repo, lock string) string {
	_, name, _ := strings.Cut(repo, "/")
	return prefix + strings.Join([]string{digest(repo), lockKey(lock), s.baseKey(), label(name)}, "-")
}

func lockKey(lock string) string { return lock[:min(len(lock), 10)] }

// lockOf is the lock in a volume's name, ok false for a name that is none of the worklog's.
func lockOf(volume string) (lock string, ok bool) {
	rest, ok := strings.CutPrefix(volume, prefix)
	parts := strings.SplitN(rest, "-", 4)
	if !ok || len(parts) != 4 || parts[3] == "" || !isDigest(parts[0]) || !isDigest(parts[1]) || !isDigest(parts[2]) {
		return "", false
	}
	return parts[1], true
}

func digest(parts ...string) string {
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = strconv.Quote(p)
	}
	sum := sha256.Sum256([]byte(strings.Join(quoted, " ")))
	return hex.EncodeToString(sum[:5])
}

func label(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return '-'
	}, s)
	return s[:min(len(s), 24)]
}

// Ready is a project's volume that a run may start from.
type Ready struct {
	Volume string
	Image  string // the id of the image it was made from
	// Programs is the name of each program there is inside, in the project's devshell, sorted.
	Programs []string
}

// record is what is kept of a volume once it is whole. One with none, or whose record is of another volume of its
// name, was left half made, or made by Docker for a mount of a name it did not have.
type record struct {
	Created  string    `json:"created"` // when Docker says it was created
	Image    string    `json:"image"`
	Made     time.Time `json:"made"`
	Programs []string  `json:"programs"`
}

func (s Store) record(volume string) string { return path.Join(s.Dir, volume+".json") }

// recall is the record of volume, ok false for none that reads.
func (s Store) recall(ctx context.Context, volume string) (r record, ok bool, err error) {
	b, err := s.Machine.CopyOut(ctx, s.record(volume), maxSaid)
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, false, err
	}
	return r, json.Unmarshal(b, &r) == nil && r.Created != "", nil
}

// Lacks is why the Docker there will not do for a run, "" when it will. A rootless one is refused as playpen
// refuses it: its networks are in a namespace of their own, where playpen's proxy cannot listen.
func (s Store) Lacks(ctx context.Context) (string, error) {
	args := []string{"info", "--format", "{{json .SecurityOptions}}"}
	out, err := s.Machine.Run(ctx, machine.Command{Program: "docker", Args: args, MaxOutput: maxSaid})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return fmt.Sprintf("Docker does not answer: %s", exit.Message()), nil
	}
	if err != nil {
		return "", err
	}
	var options []string // null for a daemon with none
	if err := json.Unmarshal(out, &options); err != nil {
		return fmt.Sprintf("Docker does not state its security options: %v", err), nil
	}
	for _, o := range options {
		if slices.Contains(strings.Split(o, ","), "name=rootless") {
			return "its Docker daemon is rootless, and playpen's proxy, a container's one way out, can only listen on the networks of a rootful one", nil
		}
	}
	return "", nil
}

// Find is repo's volume for the flake.lock whose hash is lock, ok false when it, or the image it was made from, is not
// there whole. It makes nothing, and runs neither nix nor a container.
func (s Store) Find(ctx context.Context, repo, lock string) (r Ready, ok bool, err error) {
	image, err := s.image(ctx)
	if err != nil || image == "" {
		return Ready{}, false, err
	}
	return s.find(ctx, s.Volume(repo, lock), image)
}

func (s Store) find(ctx context.Context, volume, image string) (Ready, bool, error) {
	kept, ok, err := s.recall(ctx, volume)
	if err != nil || !ok || kept.Image != image {
		return Ready{}, false, err
	}
	there, err := s.volumes(ctx, "name="+volume)
	if err != nil || !slices.Contains(there, volume) { // Docker matches a part of a name
		return Ready{}, false, err
	}
	created, err := s.created(ctx, volume)
	return Ready{Volume: volume, Image: image, Programs: kept.Programs}, err == nil && created == kept.Created, err
}

// Image is the id of the base image, "" when it is not there.
func (s Store) Image(ctx context.Context) (string, error) { return s.image(ctx) }

// image is the id of the base image, "" when it is not there.
func (s Store) image(ctx context.Context) (string, error) { return s.imageID(ctx, s.Tag()) }

// ImageVersion runs program with args inside the base image (with no network and no volume).
// present is false when program is not on PATH in the image.
func (s Store) ImageVersion(ctx context.Context, image, program string, args ...string) (out []byte, present bool, err error) {
	cmdArgs := append([]string{"run", "--rm", "--network", "none", "--pull", "never",
		"--entrypoint", "/bin/sh", image, "-c", versionScript, "sh", program}, args...)
	return s.probeVersion(ctx, cmdArgs)
}

// VolumeVersion runs program with args inside image with volume mounted read-only at StoreTarget,
// after entering the volume's devshell. present is false when program is not on PATH there.
func (s Store) VolumeVersion(ctx context.Context, image, volume, program string, args ...string) (out []byte, present bool, err error) {
	cmdArgs := append([]string{"run", "--rm", "--network", "none", "--pull", "never",
		"--mount", mount("volume", volume, StoreTarget, true),
		"--entrypoint", "/bin/sh", image, "-c", volumeVersionScript, "sh", program}, args...)
	return s.probeVersion(ctx, cmdArgs)
}

func (s Store) probeVersion(ctx context.Context, args []string) (out []byte, present bool, err error) {
	out, err = s.Machine.Run(ctx, machine.Command{Program: "docker", Args: args, MaxOutput: 4096})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == machine.ExitMissing {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, command.Failure("docker", args[:min(len(args), 2)], err)
	}
	return out, true, nil
}

func (s Store) imageID(ctx context.Context, name string) (string, error) {
	out, err := s.docker(ctx, "image", "ls", "--quiet", "--no-trunc", name)
	return strings.TrimSpace(out), err
}

func (s Store) volumes(ctx context.Context, filter string) ([]string, error) {
	out, err := s.docker(ctx, "volume", "ls", "--quiet", "--filter", filter)
	return strings.Fields(out), err
}

func (s Store) created(ctx context.Context, volume string) (string, error) {
	out, err := s.docker(ctx, "volume", "inspect", "--format", "{{.CreatedAt}}", volume)
	return strings.TrimSpace(out), err
}

// RemoveRun removes the containers of playpen's runs in the checkout at path, if one is still there: playpen removes a
// run's own as it ends.
func (s Store) RemoveRun(ctx context.Context, path string) error {
	return s.removeContainers(ctx, "label="+runLabel, "volume="+path)
}

func (s Store) removeContainers(ctx context.Context, filters ...string) error {
	args := []string{"ps", "--all", "--quiet"}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := s.docker(ctx, args...)
	if ids := strings.Fields(out); err == nil && len(ids) > 0 {
		_, err = s.docker(ctx, append([]string{"rm", "--force"}, ids...)...)
	}
	return err
}

func (s Store) docker(ctx context.Context, args ...string) (string, error) {
	return s.run(ctx, "docker", args...)
}

func (s Store) run(ctx context.Context, program string, args ...string) (string, error) {
	out, err := s.Machine.Run(ctx, machine.Command{Program: program, Args: args, MaxOutput: maxSaid})
	return string(out), command.Failure(program, args[:min(len(args), 2)], err)
}
