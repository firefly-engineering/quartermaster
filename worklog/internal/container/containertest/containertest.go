// Package containertest is a fake Docker, and the nix that builds its base image, for the tests of what runs in a
// container: images, volumes and containers in memory, given to a machinetest.Fake as programs.
package containertest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// Archive is the image that the fake's nix builds.
const Archive = "/nix/store/aaa-image.tar.gz"

// Loaded is the name that the image has in it. It is not lib.mkContainer's: what Docker says it loaded is what tells it.
const Loaded = "loaded-image:latest"

// Docker is a daemon. Its fields are read and set between commands.
type Docker struct {
	Options  string   // `docker info`'s security options, as JSON
	Down     bool     // it does not answer
	Programs []string // what a prepared devshell has
	Fails    string   // why entering a devshell fails, "" when it does not
	Image    string   // the id of the image that is loaded next
	Removed  func()   // called as a volume is gone, before the command ends; nil for nothing
	// Versions maps program names inside the image/volume to their version command stdout;
	// absent names exit with machine.ExitMissing. VersionErrors maps names to a stderr failure.
	Versions      map[string]string
	VersionErrors map[string]string

	mu         sync.Mutex
	images     map[string]string // the id of each name
	volumes    map[string]volume
	containers map[string][]string // the labels and mounts of each
	made       int
	ran        []string
}

type volume struct{ created, label string }

// New is a rootful daemon with nothing in it, whose devshells have what a run on claude needs.
func New() *Docker {
	return &Docker{Options: `["name=seccomp,profile=builtin","name=cgroupns"]`, Programs: []string{"claude", "git", "jj"}, Image: "sha256:abc",
		images: map[string]string{}, volumes: map[string]volume{}, containers: map[string][]string{}}
}

// Run is the `docker` of a machinetest.Fake.
func (d *Docker) Run(_ context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ran = append(d.ran, strings.Join(c.Args, " "))
	if d.Down {
		return nil, []byte("Cannot connect to the Docker daemon"), 1
	}
	if len(c.Args) > 0 && c.Args[0] == "run" && slices.Contains(values(c.Args, "--network"), "none") {
		if i := slices.Index(c.Args, "sh"); i >= 0 && i+1 < len(c.Args) {
			prog := c.Args[i+1]
			if msg, fail := d.VersionErrors[prog]; fail {
				return nil, []byte(msg), 1
			}
			if out, ok := d.Versions[prog]; ok {
				return []byte(out), nil, 0
			}
		}
		return nil, nil, machine.ExitMissing
	}
	out, err := d.do(c.Args)
	if err != nil {
		return nil, []byte(err.Error()), 1
	}
	return []byte(out), nil, 0
}

// Nix is the `nix` that builds the base.
func (d *Docker) Nix(_ context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ran = append(d.ran, "nix "+strings.Join(c.Args, " "))
	return []byte(Archive + "\n"), nil, 0
}

func (d *Docker) do(args []string) (string, error) {
	last := args[len(args)-1]
	switch verb := strings.Join(args[:min(2, len(args))], " "); {
	case args[0] == "info":
		return d.Options, nil
	case verb == "image ls" && slices.Contains(args, "--format"):
		return strings.Join(slices.DeleteFunc(d.names(), func(n string) bool { return !strings.HasPrefix(n, last+":") }), "\n"), nil
	case verb == "image ls":
		return d.images[last], nil
	case verb == "image rm":
		id, ok := d.images[last]
		if !ok {
			break
		}
		names := 0
		for _, of := range d.images {
			if of == id {
				names++
			}
		}
		if users := d.matching([]string{"ancestor=" + last}); names == 1 && len(users) > 0 {
			return "", fmt.Errorf("conflict: unable to remove repository reference %q - container %s is using its referenced image", last, users[0])
		}
		delete(d.images, last)
		return "", nil
	case args[0] == "load" && last == Archive:
		d.images[Loaded] = d.Image
		return "Loaded image: " + Loaded + "\n", nil
	case args[0] == "tag":
		d.images[last] = d.images[args[1]]
		return "", nil
	case verb == "volume create":
		d.volume(last, values(args, "--label")...)
		return last, nil
	case verb == "volume ls":
		return d.list(values(args, "--filter")[0]), nil
	case verb == "volume inspect":
		if v, ok := d.volumes[last]; ok {
			return v.created, nil
		}
	case verb == "volume rm":
		for id, has := range d.containers {
			if slices.ContainsFunc(has, func(h string) bool { return strings.Contains(h, last) }) {
				return "", fmt.Errorf("volume is in use - [%s]", id)
			}
		}
		if _, ok := d.volumes[last]; ok {
			delete(d.volumes, last)
			if d.Removed != nil {
				d.Removed()
			}
			return last, nil
		}
	case args[0] == "ps":
		return strings.Join(d.matching(values(args, "--filter")), "\n"), nil
	case args[0] == "rm":
		for _, id := range args[2:] {
			delete(d.containers, id)
		}
		return "", nil
	case args[0] == "run":
		if d.Fails != "" {
			return "", fmt.Errorf("%s", d.Fails)
		}
		return strings.Join(d.Programs, "\n") + "\n", nil
	}
	return "", fmt.Errorf("containertest: no such thing for docker %q", args)
}

// values are what follows each flag among args.
func values(args []string, flag string) (out []string) {
	for i, a := range args[:len(args)-1] {
		if a == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func (d *Docker) volume(name string, labels ...string) {
	d.made++
	d.volumes[name] = volume{fmt.Sprint("created ", d.made), strings.Join(labels, " ")}
}

func (d *Docker) list(filter string) string {
	var out []string
	for name, v := range d.volumes {
		part, isName := strings.CutPrefix(filter, "name=")
		if isName && strings.Contains(name, part) || !isName && ("label="+v.label == filter || strings.HasPrefix("label="+v.label, filter+"=")) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (d *Docker) names() []string { return slices.Sorted(maps.Keys(d.images)) }

// matching are the containers that have each of filters, label=<key>[=<value>], volume=<path> or ancestor=<image>.
func (d *Docker) matching(filters []string) (ids []string) {
	filters = slices.Clone(filters)
	for i, f := range filters {
		if name, ok := strings.CutPrefix(f, "ancestor="); ok {
			filters[i] = "ancestor=" + d.images[name]
		}
	}
	for id, has := range d.containers {
		if !slices.ContainsFunc(filters, func(f string) bool {
			return !slices.ContainsFunc(has, func(h string) bool { return h == f || strings.HasPrefix(h, f+"=") })
		}) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// Volume makes a volume as Docker does for a mount of a name it does not have.
func (d *Docker) Volume(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.volume(name)
}

// Tag gives the image whose id is image the name too, as `docker tag` does.
func (d *Docker) Tag(image, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.images[name] = image
}

// Images are the names of the images, sorted.
func (d *Docker) Images() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.names()
}

// Start has a container called id, with has: label=<key>=<value>, volume=<path or name> and ancestor=<id of its image>.
func (d *Docker) Start(id string, has ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers[id] = has
}

// Volumes are the names of the volumes, sorted.
func (d *Docker) Volumes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.volumes))
}

// Containers are the ids of the containers, sorted.
func (d *Docker) Containers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.containers))
}

// Ran are the command lines run so far that start with one of prefixes; nix's start with "nix ".
func (d *Docker) Ran(prefixes ...string) (out []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, line := range d.ran {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(line, p) }) {
			out = append(out, line)
		}
	}
	return out
}

// On puts d on m, a Linux machine, as programs with its files in dir, which is on m's PATH.
func (d *Docker) On(ctx context.Context, m *machinetest.Fake, programs map[string]machinetest.Program, dir string) error {
	programs["docker"], programs["nix"] = d.Run, d.Nix
	m.Facts.System = "x86_64-linux"
	m.Mkdir(dir)
	return m.WriteFile(ctx, dir+"/docker", []byte("\x7fELF"), 0o755)
}
