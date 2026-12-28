// Package vmtest is a fake of the programs the vm environments run, for the tests of what drives
// them: Tart and its machines, ssh into them, nix's builds, and the git of one project, all in
// memory and in process. No machine is started; a machine "runs" until it is stopped.
package vmtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// The paths of the fake's programs.
const (
	Tart = "/fake/tart"
	SSH  = "/fake/ssh"
	Nix  = "/fake/nix"
	Git  = "/fake/git"
)

// Rev is the trunk commit of every project.
const Rev = "0123456789abcdef0123456789abcdef01234567"

// State is everything the fake knows, and how a test steers it.
type State struct {
	Machines []Machine
	// Lock is the flake.lock at every project's trunk; "" is a project without one.
	Lock string
	// Fail makes a call fail with this text, by a part of its line in Calls.
	Fail map[string]string
	// StopRaces makes a machine power off by itself just before it is stopped, which fails.
	StopRaces bool
	// Silent makes every machine booted without a disk run and never answer, and Hung makes nix wait
	// until it is given up on.
	Silent, Hung bool
	// TartHung makes `tart list` wait until it is given up on.
	TartHung bool
	// BadInstall makes an installer power off with nothing installed.
	BadInstall bool
	// LockedOut makes a machine that booted its whole configuration refuse ssh, and OldBoot makes one
	// boot the installer's system again after a switch.
	LockedOut, OldBoot bool
	// SudoAsks makes the whole configuration's sudo want a password, and Passwords, when not "", is the
	// account its sshd takes one for.
	SudoAsks  bool
	Passwords string
	// Pinned makes nix say that every flake reference it is asked of names a revision.
	Pinned bool
	// Late is how many times a machine started is refused a stop, as one that Tart does not list as
	// running yet.
	Late int
	// Answers, when not "", is the machine that answers at every address.
	Answers string
	// Orphans are the machines deleted while their `tart run` went on.
	Orphans []string
	// StopStatus is what a `tart run` that was stopped ends with, nil for status 0.
	StopStatus error
}

// Machine is one of Tart's VMs.
type Machine struct {
	Name, State string // State is "running" or "stopped"
	MemoryMB    string
	DiskGB      string
	Installed   bool   // an installer ran in it, or in what it was cloned from
	Copied      string // the system that nix copied to it
	Boots       string // the one it was switched to, for its next boot; "" is the installer's
	System      string // the one it booted last
	Bootstrap   bool   // the installer's system is in it, to go back to
	Project     bool   // it was sent a project
	Warm        bool   // a devshell was entered in it
	MACAddress  string
	MachineID   string     // a clone has its source's, and one without makes its own as it boots
	exited      chan error // not nil while its `tart run` goes on
}

// Fake is the programs, safe for parallel use.
type Fake struct {
	mu    sync.Mutex
	s     State
	calls []string
	store string              // nix's
	env   map[string][]string // each program's last one, by its path, and each nix build's, by its attribute
	macs  int                 // given out, as ids are
	ids   int
}

// New is a fake whose projects have a flake.lock, and with these machines, stopped.
func New(t testing.TB, machines ...string) *Fake {
	t.Helper()
	f := &Fake{s: State{Lock: "lock 1", Fail: map[string]string{}}, store: t.TempDir(), env: map[string][]string{}}
	for _, m := range machines {
		f.s.Machines = append(f.s.Machines, Machine{Name: m, State: "stopped", MACAddress: f.mac()})
	}
	return f
}

// mac is a new MAC address.
func (f *Fake) mac() string {
	f.macs++
	return fmt.Sprintf("0a:00:00:00:00:%02x", f.macs)
}

// Edit changes the state.
func (f *Fake) Edit(change func(*State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.s)
}

// Machines are the names of the machines there are.
func (f *Fake) Machines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.s.Machines {
		out = append(out, m.Name)
	}
	return out
}

// Machine is the machine called name, the zero one when there is none.
func (f *Fake) Machine(name string) Machine {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.find(name); m != nil {
		return *m
	}
	return Machine{}
}

// Calls are the calls made, one line each, as `tart stop x`, in order.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Forget empties Calls.
func (f *Fake) Forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// Env is the environment that the program at path was last run with.
func (f *Fake) Env(path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.env[path])
}

// BuildEnv is the environment that nix last built attribute with, one under a guest's `config`.
func (f *Fake) BuildEnv(attribute string) []string { return f.Env(attribute) }

// Host is jj and git, as every project's.
func (f *Fake) Host() hosttools.Tools {
	return hosttools.Tools{Env: []string{"PATH=/fake"},
		Git: func(_ context.Context, _ string, args ...string) ([]byte, error) { return f.vcs("git", args) },
		JJ:  func(_ context.Context, _ string, args ...string) ([]byte, error) { return f.vcs("jj", args) }}
}

func (f *Fake) find(name string) *Machine {
	i := slices.IndexFunc(f.s.Machines, func(m Machine) bool { return m.Name == name })
	if i < 0 {
		return nil
	}
	return &f.s.Machines[i]
}

func refuse(format string, args ...any) error {
	return &command.ExitError{Stderr: fmt.Appendf(nil, format, args...)}
}

// log notes a call and gives the failure a test asked for.
func (f *Fake) log(program string, args []string) error {
	line := program + " " + strings.Join(args, " ")
	f.calls = append(f.calls, line)
	for part, why := range f.s.Fail {
		if strings.Contains(line, part) {
			return refuse("%s", why)
		}
	}
	return nil
}

// push is `git push … <user>@<address>:project <refspec>`.
func (f *Fake) push(args []string) error {
	to := args[len(args)-2]
	m := f.at(strings.TrimSuffix(to[strings.Index(to, "@")+1:], ":project"))
	if m == nil {
		return refuse("no route to %s", to)
	}
	m.Project = true
	return nil
}

func (f *Fake) vcs(program string, args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.log(program, args); err != nil {
		return nil, err
	}
	last := args[len(args)-1]
	switch {
	case strings.HasSuffix(last, "flake.lock"):
		if f.s.Lock == "" {
			return nil, refuse("no such path")
		}
		return []byte(f.s.Lock), nil
	case slices.Contains(args, "root"):
		return []byte("/store/git\n"), nil
	}
	return []byte(Rev + "\n"), nil // trunk
}

// at is the running machine at address, which is its name.
func (f *Fake) at(address string) *Machine {
	if f.s.Answers != "" {
		address = f.s.Answers
	}
	if m := f.find(address); m != nil && m.State == "running" && !f.s.Silent {
		return m
	}
	return nil
}

// Run is vm.Paths.Run.
func (f *Fake) Run(ctx context.Context, c command.Call) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := f.log(filepath.Base(c.Path), c.Args); err != nil {
		return nil, err
	}
	f.env[c.Path] = c.Env
	if _, attribute, ok := strings.Cut(c.Args[len(c.Args)-1], ".config."); ok && c.Path == Nix {
		f.env[attribute] = c.Env
	}
	switch c.Path {
	case Git:
		return nil, f.push(c.Args)
	case Tart:
		if f.s.TartHung && c.Args[0] == "list" {
			return nil, f.hang(ctx)
		}
		return f.tart(c.Args)
	case SSH:
		return nil, f.ssh(c.Args)
	case Nix:
		if f.s.Hung {
			return nil, f.hang(ctx)
		}
		if c.Args[0] == "flake" { // metadata --quiet --json <ref>
			original := map[string]string{"type": "path", "path": "/guests"}
			if f.s.Pinned {
				original["rev"] = Rev
			}
			return json.Marshal(map[string]any{"original": original, "locked": map[string]string{"rev": Rev}})
		}
		if c.Args[0] == "copy" {
			return nil, f.copy(c.Args)
		}
		return nil, f.nix(c)
	}
	return nil, errors.New("no such program: " + c.Path)
}

// hang waits until ctx ends, with f.mu, which its caller holds, free meanwhile.
func (f *Fake) hang(ctx context.Context) error {
	f.mu.Unlock()
	defer f.mu.Lock()
	<-ctx.Done()
	return ctx.Err()
}

func (f *Fake) ssh(args []string) error {
	to, line := args[len(args)-2], args[len(args)-1]
	_, address, _ := strings.Cut(to, "@")
	m := f.at(address)
	switch {
	case m == nil || !m.Installed:
		return refuse("connection refused")
	case f.s.LockedOut && m.System != "":
		return refuse("permission denied")
	case f.s.SudoAsks && m.System != "" && strings.Contains(line, "sudo -n "):
		return refuse("sudo: a password is required")
	case strings.Contains(line, "/sshd -T"):
		if m.System == "" || f.s.Passwords != "" && strings.Contains(line, `"user=`+f.s.Passwords+`,`) {
			return refuse("exit status 1")
		}
	case strings.HasPrefix(line, "grep ") && !strings.Contains(line, m.MACAddress):
		return refuse("another machine answers at its address")
	case strings.Contains(line, "/bin/switch-to-configuration boot"):
		if m.Copied == "" || !strings.Contains(line, " "+m.Copied+"/bin/") {
			return refuse("no such system")
		}
		m.Boots = m.Copied
		if strings.Contains(line, "--delete-generations old") && strings.Contains(line, "rm -f /etc/nixos/configuration.nix") {
			m.Bootstrap = false
		}
	case strings.Contains(line, "/run/current-system"):
		if m.System == "" || !strings.Contains(line, " = "+m.System+" ") {
			return refuse("it booted another system")
		}
	case strings.Contains(line, "/etc/machine-id"):
		m.MachineID = ""
	case !strings.Contains(line, "nix develop"):
	case !m.Project:
		return refuse("no project")
	default:
		m.Warm = true
	}
	return nil
}

// copy is `nix copy … --to ssh-ng://root@<address>?… <path>`, which the installer's system alone lets in.
func (f *Fake) copy(args []string) error {
	_, to, _ := strings.Cut(args[len(args)-2], "ssh-ng://root@")
	address, _, _ := strings.Cut(to, "?")
	m := f.at(address)
	if m == nil || !m.Installed || m.System != "" {
		return refuse("cannot open connection to %s", to)
	}
	m.Copied = args[len(args)-1]
	return nil
}

// System is the system of the whole configuration, in nix's store.
func (f *Fake) System() string { return filepath.Join(f.store, "system") }

// nix makes the installer's image, or the whole system, in its store, and a link to it where --out-link
// says.
func (f *Fake) nix(c command.Call) error {
	i := slices.Index(c.Args, "--out-link")
	if i < 0 {
		return nil
	}
	if strings.HasSuffix(c.Args[len(c.Args)-1], ".config.system.build.toplevel") {
		return os.Symlink(f.System(), c.Args[i+1])
	}
	image := filepath.Join(f.store, "iso", "nixos.iso")
	if err := os.MkdirAll(filepath.Dir(image), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(image, nil, 0o644); err != nil {
		return err
	}
	return os.Symlink(f.store, c.Args[i+1])
}

func (f *Fake) tart(args []string) ([]byte, error) {
	verb, args := args[0], args[1:]
	switch verb {
	case "list":
		return json.Marshal(f.s.Machines)
	case "create": // --linux <name> --disk-size <GB>
		f.s.Machines = append(f.s.Machines, Machine{Name: args[1], State: "stopped", DiskGB: args[3], MACAddress: f.mac()})
		return nil, nil
	case "get": // --format json <name>
		args = args[2:]
	}
	m := f.find(args[0])
	if m == nil {
		return nil, refuse("the specified VM %q does not exist", args[0])
	}
	switch verb {
	case "get":
		return json.Marshal(m)
	case "clone":
		if f.find(args[1]) != nil {
			return nil, refuse("VM %q already exists", args[1])
		}
		to := *m
		to.Name, to.State, to.exited = args[1], "stopped", nil
		to.MACAddress = f.mac()
		f.s.Machines = append(f.s.Machines, to)
	case "set": // <name> --memory <MB>
		m.MemoryMB = args[2]
	case "ip":
		if m.State != "running" {
			return nil, refuse("no IP address found")
		}
		return []byte(m.Name + "\n"), nil
	case "stop":
		if m.exited != nil && f.s.Late > 0 {
			f.s.Late--
			if m.State = "stopped"; f.s.Late == 0 {
				m.State = "running"
			}
			return nil, refuse("VM %q is not running", m.Name)
		}
		if m.State != "running" {
			return nil, refuse("VM %q is not running", m.Name)
		}
		m.State = "stopped"
		m.exited <- f.s.StopStatus
		close(m.exited)
		m.exited = nil
		if f.s.StopRaces {
			return nil, refuse("VM %q is not running", m.Name)
		}
	case "delete":
		if m.State == "running" {
			return nil, refuse("VM %q is running", m.Name)
		}
		if m.exited != nil {
			f.s.Orphans = append(f.s.Orphans, m.Name)
		}
		f.s.Machines = slices.DeleteFunc(f.s.Machines, func(o Machine) bool { return o.Name == args[0] })
	default:
		return nil, refuse("unexpected verb %s", verb)
	}
	return nil, nil
}

// Start is vm.Paths.Start, of `tart run`: a machine booted with a disk installs and powers off.
func (f *Fake) Start(c command.Call, log string) (<-chan error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.WriteFile(log, nil, 0o644); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	if err := f.log(filepath.Base(c.Path), c.Args); err != nil {
		exited <- err
		close(exited)
		return exited, nil
	}
	m := f.find(c.Args[len(c.Args)-1])
	if m == nil {
		return nil, errors.New("no such machine")
	}
	if slices.Contains(c.Args, "--disk") && !f.s.Silent {
		m.Installed = !f.s.BadInstall
		m.Bootstrap = m.Installed
		close(exited)
		return exited, nil
	}
	if !f.s.OldBoot {
		m.System = m.Boots
	}
	if m.MachineID == "" {
		f.ids++
		m.MachineID = fmt.Sprint("id ", f.ids)
	}
	if m.exited = exited; f.s.Late == 0 {
		m.State = "running"
	}
	return exited, nil
}
