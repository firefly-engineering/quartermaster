package container

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Stock is what the worklog made in the Docker of a machine, for any base and project: names alone, sorted. One that only
// looks like the worklog's is none of them.
type Stock struct {
	Bases   []string // of images, as Store.Tag
	Volumes []string // as Store.Volume
}

// archived is the name that nix/container.nix gave every image when PrepareBase did not drop the name an image was loaded with: one of then may
// have it still, beside its Tag.
const archived = "quartermaster-agent:latest"

// Stock looks at what is there. It needs no Base.
func (s Store) Stock(ctx context.Context) (Stock, error) {
	images, err := s.docker(ctx, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repository)
	if err != nil {
		return Stock{}, err
	}
	volumes, err := s.volumes(ctx, "label="+projectLabel)
	if err != nil {
		return Stock{}, err
	}
	out := Stock{
		Bases:   slices.DeleteFunc(strings.Fields(images), func(name string) bool { return !isBase(name) }),
		Volumes: slices.DeleteFunc(volumes, func(name string) bool { return !isVolume(name) }),
	}
	slices.Sort(out.Bases)
	slices.Sort(out.Volumes)
	return out, nil
}

// Of reports whether volume, one of a Stock's, is a volume of repo.
func Of(volume, repo string) bool { return strings.HasPrefix(volume, prefix+digest(repo)+"-") }

// InUse reports whether there is a container, running or not, of the image called name or with the volume called name mounted.
func (s Store) InUse(ctx context.Context, name string) (bool, error) {
	filter := "volume=" + name
	if isBase(name) {
		filter = "ancestor=" + name
	}
	out, err := s.docker(ctx, "ps", "--all", "--quiet", "--filter", filter)
	return strings.TrimSpace(out) != "", err
}

// Remove removes the base or the volume called name, one of a Stock's, with what is kept of it. Docker refuses one that a
// container uses.
func (s Store) Remove(ctx context.Context, name string) error {
	switch {
	case isVolume(name):
		return s.removeVolume(ctx, name)
	case !isBase(name):
		return fmt.Errorf("%q is nothing of the worklog's", name)
	}
	id, err := s.imageID(ctx, name)
	if err != nil {
		return err
	}
	last, err := s.imageID(ctx, archived)
	if err != nil {
		return err
	}
	// Docker frees an image with its last name. The worklog's own goes last: with it alone gone, no later look would find the image.
	if id != "" && id == last {
		if _, err := s.docker(ctx, "image", "rm", archived); err != nil {
			return err
		}
	}
	_, err = s.docker(ctx, "image", "rm", name)
	return err
}

// isBase reports whether name is of the form of a Tag.
func isBase(name string) bool {
	key, ok := strings.CutPrefix(name, repository+":")
	return ok && isDigest(key)
}

func isVolume(name string) bool {
	_, ok := lockOf(name)
	return ok
}

// isDigest reports whether s is as digest, and a lockKey, are.
func isDigest(s string) bool { return len(s) == 10 && strings.Trim(s, "0123456789abcdef") == "" }
