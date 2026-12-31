package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// waitDelay bounds the wait for what a killed program started and left holding its output.
const waitDelay = 5 * time.Second

// maxSaid bounds what a program writes, the log of a build above all: a guest that an agent worked in may
// write to its ssh without end.
const maxSaid = 64 << 20

// call runs the program at path, named what in errors, with env added to the host's environment.
func (v VM) call(ctx context.Context, what, path string, env []string, args ...string) (string, error) {
	if path == "" {
		program, _, _ := strings.Cut(what, " ")
		return "", fmt.Errorf("%s not found on PATH", program)
	}
	if err := os.MkdirAll(v.at.Dir, 0o755); err != nil {
		return "", err
	}
	out, err := v.at.Run(ctx, command.Call{Path: path, Dir: v.at.Dir, Env: slices.Concat(v.at.Host.Env, env), Args: args,
		MaxOutput: maxSaid, WaitDelay: waitDelay})
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s: %w", what, ctx.Err())
	}
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return "", fmt.Errorf("%s: %s", what, tail(exit.Message()))
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	return string(out), nil
}

// pinned reports whether flake names one content for good: by a revision or a hash, or in nix's store.
// Nix reads the reference, and fetches it, as the build that follows does.
func (v VM) pinned(ctx context.Context, flake string) (bool, error) {
	out, err := v.call(ctx, "nix flake metadata", v.at.Nix, nil, "flake", "metadata", "--quiet", "--json", flake)
	if err != nil {
		return false, err
	}
	// The reference as given; "locked" beside it is what it names now, which has a revision always.
	var m struct {
		Original struct{ Rev, NarHash, Path string }
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return false, fmt.Errorf("nix flake metadata: %w", err)
	}
	o := m.Original
	return o.Rev != "" || o.NarHash != "" || strings.HasPrefix(o.Path, "/nix/store/"), nil
}

// noAttribute is what nix says of a flake that lacks the attribute it is asked to build.
const noAttribute = "does not provide attribute"

// tail is the last lines of s: a build says why it failed at its end.
func tail(s string) string {
	lines := strings.Split(s, "\n")
	return strings.Join(lines[max(0, len(lines)-20):], "\n")
}

// machine is one of Tart's local VMs.
type machine struct {
	Name  string
	State string // "running", "suspended" or "stopped"
	Size  int    // what its disk takes on this one, in GB, counting what it shares with its clones
}

const (
	running = "running"
	stopped = "stopped"
)

// noPrune stops Tart from deleting the images the developer pulled when a clone's disk, sparse as it
// is, could outgrow the free space.
const noPrune = "TART_NO_AUTO_PRUNE=1"

// tart runs one tart verb.
func (v VM) tart(ctx context.Context, verb string, args ...string) (string, error) {
	return v.call(ctx, "tart "+verb, v.at.Tart, []string{noPrune}, append([]string{verb}, args...)...)
}

// change runs a tart command that makes, changes, stops or deletes the machine called name, which must
// be one of this kind's: every such call goes through here, or through start. The line is before, a verb
// and what goes ahead of the name, then name itself, put there here so that it is the one checked, then
// after.
func (v VM) change(ctx context.Context, before []string, name string, after ...string) error {
	verb := before[0]
	if err := owned(name); err != nil {
		return fmt.Errorf("tart %s: %w", verb, err)
	}
	_, err := v.tart(ctx, verb, slices.Concat(before[1:], []string{name}, after)...)
	return err
}

// list is every local machine of Tart's, the developer's too. A Tart that hangs is given up on.
func (v VM) list(ctx context.Context) ([]machine, error) {
	ctx, cancel := context.WithTimeout(ctx, v.at.Bounds.List)
	defer cancel()
	out, err := v.tart(ctx, "list", "--source", "local", "--format", "json")
	if err != nil {
		return nil, err
	}
	var all []machine
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return nil, fmt.Errorf("tart list: %w", err)
	}
	return all, nil
}

// mac is the MAC address of the machine called name, which Tart gives each clone anew.
func (v VM) mac(ctx context.Context, name string) (string, error) {
	out, err := v.tart(ctx, "get", "--format", "json", name)
	if err != nil {
		return "", err
	}
	var m struct{ MACAddress string }
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return "", fmt.Errorf("tart get: %w", err)
	}
	mac, err := net.ParseMAC(m.MACAddress)
	if err != nil {
		return "", fmt.Errorf("tart get %s: its MACAddress, which Tart 2.43.0 gives: %w", name, err)
	}
	return mac.String(), nil
}

// create makes name, an empty machine for a Linux guest.
func (v VM) create(ctx context.Context, name string) error {
	return v.change(ctx, []string{"create", "--linux"}, name, "--disk-size", strconv.Itoa(v.env.Disk()))
}

// clone makes to, a copy of from that shares its disk until either writes. With replace, one called to is
// there, and Tart puts the copy in its place at once.
func (v VM) clone(ctx context.Context, from, to string, replace bool) error {
	before := []string{"clone", from}
	if replace {
		before = []string{"clone", "--overwrite", from}
	}
	return v.change(ctx, before, to)
}

func (v VM) setMemory(ctx context.Context, name string) error {
	return v.change(ctx, []string{"set"}, name, "--memory", strconv.Itoa(v.env.MemoryGB<<10))
}

func (v VM) stop(ctx context.Context, name string) error {
	return v.change(ctx, []string{"stop"}, name)
}

func (v VM) delete(ctx context.Context, name string) error {
	return v.change(ctx, []string{"delete"}, name)
}

// start boots name, with no window or sound, in a process that outlives this one; exited gives that
// process's end, which is the machine's.
func (v VM) start(name string, options ...string) (exited <-chan error, err error) {
	if err := owned(name); err != nil {
		return nil, fmt.Errorf("tart run: %w", err)
	}
	if v.at.Tart == "" {
		return nil, errors.New("tart run: tart not found on PATH")
	}
	log := v.log(name)
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		return nil, err
	}
	args := append(append([]string{"run", "--no-graphics", "--no-audio"}, options...), name)
	if exited, err = v.at.Start(command.Call{Path: v.at.Tart, Dir: v.at.Dir, Env: slices.Concat(v.at.Host.Env, []string{noPrune}), Args: args}, log); err != nil {
		return nil, fmt.Errorf("tart run: %w", err)
	}
	v.started.Store(name, exited)
	return exited, nil
}

// log is the file that `tart run` of the machine called name writes to.
func (v VM) log(name string) string { return filepath.Join(v.at.Dir, "logs", name+".log") }

// sshArgs reach a guest with the environment's key and none of the developer's own configuration or
// agent. A guest's host key is its base's, on an address given out again to the next guest, so none is
// kept or compared.
func (v VM) sshArgs() []string { return append([]string{"-i", v.env.SSHKey}, sshOptions()...) }

// sshOptions are sshArgs but for the key. None holds a space.
func sshOptions() []string {
	args := []string{"-F", "/dev/null"}
	for _, o := range []string{"IdentitiesOnly=yes", "IdentityAgent=none", "BatchMode=yes", "StrictHostKeyChecking=no",
		"UserKnownHostsFile=/dev/null", "LogLevel=ERROR", "ConnectTimeout=5", "ServerAliveInterval=15", "ServerAliveCountMax=4"} {
		args = append(args, "-o", o)
	}
	return args
}

// ssh runs line, a shell command, in the guest at address.
func (v VM) ssh(ctx context.Context, address, line string) error {
	_, err := v.call(ctx, "ssh", v.at.SSH, nil, append(v.sshArgs(), v.login(address), line)...)
	return err
}

// copy sends what the store of the guest at address lacks of the closure of path, in the host's. What was
// built here has no signature, and nix takes that from a user it trusts only, so root receives it: logged in
// as, with the environment's key, by the installer's system alone (installed), and by sudo in any other.
func (v VM) copy(ctx context.Context, address, path string, installed bool) error {
	to, receiver := "root@"+address, ""
	if !installed {
		to, receiver = v.login(address), "&remote-program=sudo%20-n%20nix-daemon"
	}
	// Nix splits the variable at spaces, so the key, whose path may hold one, goes in the address.
	key := strings.ReplaceAll(url.QueryEscape(v.env.SSHKey), "+", "%20")
	_, err := v.call(ctx, "nix copy", v.at.Nix, []string{"NIX_SSHOPTS=" + strings.Join(sshOptions(), " ")},
		"copy", "--quiet", "--no-check-sigs", "--to", "ssh-ng://"+to+"?ssh-key="+key+receiver, path)
	return err
}

func (v VM) login(address string) string { return v.env.SSHUser + "@" + address }

// sshCommand is ssh as git's GIT_SSH_COMMAND, a line for a shell.
func (v VM) sshCommand() string {
	words := append([]string{v.at.SSH}, v.sshArgs()...)
	for i, w := range words {
		words[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(words, " ")
}
