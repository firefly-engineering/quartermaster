// Package vmtest is a fake of the programs the vm environments run, for the tests of what drives
// them: Tart and its machines, ssh into them, nix's builds, and the git of one project, all in
// memory and in process. No machine is started; a machine "runs" until it is stopped.
//
// With Real, a guest is a directory of the test's too, its user's home, and what is run in it over ssh is
// run there by sh, with the test's own git and jj: only nix, sync and the harness are stand-ins (bin).
package vmtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// The paths of the fake's programs.
const (
	Tart = "/fake/tart"
	SSH  = "/fake/ssh"
	Nix  = "/fake/nix"
	Git  = "/fake/git"
	// Mint is a minter, which gives the token of MintedModel or MintedGitHub for the host it is asked of.
	Mint         = "/fake/mint"
	MintedModel  = "SECRET-model"
	MintedGitHub = "SECRET-github"
)

// Harness is the harness's program in a guest. It prints its credentials, whether their file is still
// there, its directory and its arguments.
const Harness = "claude"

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
	// Programs are what every devshell can run.
	Programs []string
	// Exits makes each line run in a guest, by a part of it, end with this status.
	Exits map[string]int
	// Says is what a line run in a guest, by a part of it, prints in place of running.
	Says map[string]string
	// Definition is what the guest's configuration says now: each has another system.
	Definition string
	// StopStatus is what a `tart run` that was stopped ends with, nil for status 0.
	StopStatus error
}

// Machine is one of Tart's VMs.
type Machine struct {
	Name, State string // State is "running" or "stopped"
	MemoryMB    string
	DiskGB      string
	Size        int    // what it takes on the disk, in GB
	Installed   bool   // an installer ran in it, or in what it was cloned from
	Copied      string // the system that nix copied to it
	Boots       string // the one it was switched to, for its next boot; "" is the installer's
	System      string // the one it booted last
	Bootstrap   bool   // the installer's system is in it, to go back to
	Project     bool   // it was sent a project
	Lock        string // the project's flake.lock as it was sent
	// Systems and Shells are the generations of its system and of its devshell, and Store what its nix store
	// holds: those, and what Inputs gives.
	Systems, Shells, Store []string
	Received               int  // by its network, in bytes
	Logs                   bool // it has logs and temporary files of its own
	Warm                   bool // a devshell was entered in it
	MACAddress             string
	MachineID              string     // a clone has its source's, and one without makes its own as it boots
	Home                   string     // its user's home, with Real
	exited                 chan error // not nil while its `tart run` goes on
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
	homes string // where the guests' homes are, with Real
	bin   string // what a guest runs in place of the real thing
	path  string // the PATH that git and jj are found on
	git   string // its path, as bash and cp are
	bash  string // a guest's login shell
	cp    string
}

// New is a fake whose projects have a flake.lock, and with these machines, stopped.
func New(t testing.TB, machines ...string) *Fake {
	t.Helper()
	f := &Fake{s: State{Lock: "lock 1", Fail: map[string]string{}, Exits: map[string]int{}, Programs: []string{"sh", Harness}}, store: t.TempDir(), env: map[string][]string{}}
	for _, m := range machines {
		f.s.Machines = append(f.s.Machines, Machine{Name: m, State: "stopped", MACAddress: f.mac()})
	}
	return f
}

// stand are the programs that stand in for a guest's own. nix enters no devshell: it runs what it is given.
var stand = map[string]string{
	"sync": "exit 0",
	"nix":  `while [ "$1" != -c ]; do shift; done; shift; exec "$@"`,
	Harness: `echo "model=$` + environment.ModelToken + ` github=$` + environment.GitHubToken + `"
[ -e "$HOME/run/tokens" ] && echo "the token file is there"
echo "in ${PWD#"$HOME"/}"
echo "args $*"`,
}

// Real has every machine made from now on keep a home, and run there what it is told over ssh, with the
// git, jj, bash and cp that env's PATH has.
func (f *Fake) Real(t testing.TB, env []string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.homes, f.bin, f.path = t.TempDir(), t.TempDir(), command.PathOf(env)
	t.Cleanup(func() { // what a guest made read-only is the test's to remove
		_ = filepath.WalkDir(f.homes, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(path, 0o755)
			}
			return nil
		})
	})
	for name, at := range map[string]*string{"git": &f.git, "bash": &f.bash, "cp": &f.cp} {
		var err error
		if *at, err = command.LookPath(name, env); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range stand {
		if err := exectest.WriteScript(filepath.Join(f.bin, name), body+"\n"); err != nil {
			t.Fatal(err)
		}
	}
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
	m.Project, m.Lock = true, f.s.Lock
	if m.Home == "" {
		return nil
	}
	args = slices.Clone(args)
	args[len(args)-2] = filepath.Join(m.Home, "project")
	cmd := exec.Command(f.git, args...)
	cmd.Env = f.guestEnv(m)
	if out, err := cmd.CombinedOutput(); err != nil {
		return refuse("%s", out)
	}
	return nil
}

// guestEnv is the environment of what runs in m.
func (f *Fake) guestEnv(m *Machine) []string {
	return []string{"HOME=" + m.Home, "PATH=" + f.bin + ":" + f.path, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0"}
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
	if c.Path == Nix {
		if _, attribute, ok := strings.Cut(c.Args[len(c.Args)-1], ".config."); ok {
			f.env[attribute] = c.Env
		}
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
		return f.ssh(c)
	case Mint:
		return mint(c)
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

// mint is a minter's answer to the request on its standard input.
func mint(c command.Call) ([]byte, error) {
	var ask struct {
		Version int
		Route   struct{ Host string }
	}
	if err := json.Unmarshal(c.Stdin, &ask); err != nil || ask.Version != 1 {
		return nil, refuse("not a request: %s", c.Stdin)
	}
	token := map[string]string{environment.ModelHost: MintedModel, environment.GitHubHost: MintedGitHub}[ask.Route.Host]
	return json.Marshal(map[string]string{"token": token, "expires_at": "2027-01-01T00:00:00Z"})
}

// remote is what ssh is told in args: where to go, and the line to run there.
func remote(args []string) (address, line string) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-F", "-i", "-o":
			i++
		case "-t":
		default:
			_, address, _ = strings.Cut(args[i], "@")
			return address, strings.Join(args[i+1:], " ")
		}
	}
	return "", ""
}

func (f *Fake) ssh(c command.Call) ([]byte, error) {
	address, line := remote(c.Args)
	m := f.at(address)
	if m == nil || !m.Installed {
		return nil, &command.ExitError{Code: 255, Stderr: []byte("connection refused")}
	}
	for part, status := range f.s.Exits {
		if strings.Contains(line, part) {
			return nil, &command.ExitError{Code: status, Stderr: []byte("the guest's \x1b[2J words")}
		}
	}
	for part, says := range f.s.Says {
		if strings.Contains(line, part) {
			return []byte(says), nil
		}
	}
	// Never run for real: they would ask this machine, or change it.
	switch {
	case f.s.LockedOut && m.System != "":
		return nil, refuse("permission denied")
	case strings.HasPrefix(line, "grep "):
		if !strings.Contains(line, m.MACAddress) {
			return nil, refuse("another machine answers at its address")
		}
		return nil, nil
	case f.s.SudoAsks && m.System != "" && strings.Contains(line, "sudo -n "):
		return nil, refuse("sudo: a password is required")
	case strings.Contains(line, "/sshd -T"):
		if m.System == "" || f.s.Passwords != "" && strings.Contains(line, `"user=`+f.s.Passwords+`,`) {
			return nil, refuse("exit status 1")
		}
		return nil, nil
	case strings.Contains(line, "/bin/switch-to-configuration boot"):
		if m.Copied == "" || !strings.Contains(line, " "+m.Copied+"/bin/") {
			return nil, refuse("no such system")
		}
		m.Boots = m.Copied
		generation(&m.Systems, m.Copied)
		if strings.Contains(line, "--profile /nix/var/nix/profiles/system --delete-generations old") {
			m.Systems = m.Systems[len(m.Systems)-1:]
			if strings.Contains(line, "rm -f /etc/nixos/configuration.nix") {
				m.Bootstrap = false
			}
		}
		return nil, nil
	case strings.Contains(line, "rx_bytes"):
		return fmt.Appendln(nil, m.Received), nil
	case strings.HasPrefix(line, `nix-env --profile "$HOME/devshell" --delete-generations old`):
		m.Shells = m.Shells[len(m.Shells)-1:]
		return nil, nil
	case strings.HasPrefix(line, "sudo -n nix-store --gc"):
		m.Store = slices.DeleteFunc(m.Store, func(path string) bool {
			return path != m.System && !slices.Contains(m.Systems, path) && !slices.Contains(m.Shells, path)
		})
		return nil, nil
	case line == "sudo -n rm -rf project":
		m.Project = false
		if m.Home != "" {
			return nil, os.RemoveAll(filepath.Join(m.Home, "project"))
		}
		return nil, nil
	case strings.HasPrefix(line, "sudo -n find /var/log/journal /tmp /var/tmp "):
		m.Logs = false
		return nil, nil
	case strings.HasSuffix(line, "sudo -n fstrim /"):
		return nil, nil
	case strings.Contains(line, "/run/current-system"):
		if m.System == "" || !strings.Contains(line, " = "+m.System+" ") {
			return nil, refuse("it booted another system")
		}
		return nil, nil
	case line == "sudo -n true":
		return nil, nil
	case strings.Contains(line, "/etc/machine-id"):
		m.MachineID = ""
		return nil, nil
	}
	enters := strings.Contains(line, "nix develop")
	if enters && !m.Project {
		return nil, refuse("no project")
	}
	m.Warm = m.Warm || enters
	if strings.Contains(line, "nix develop ") && strings.Contains(line, `--profile "$HOME/devshell"`) {
		if shell := Shell(m.Lock); !slices.Contains(m.Store, shell) {
			m.Store = append(m.Store, shell, Inputs(m.Lock))
			m.Received += 1_500_000
		}
		generation(&m.Shells, Shell(m.Lock))
		// With its evaluation cached, nix asks for no input that a collection took.
		if strings.Contains(line, "--option eval-cache false") && !slices.Contains(m.Store, Inputs(m.Lock)) {
			m.Store = append(m.Store, Inputs(m.Lock))
			m.Received += 200_000
		}
	}
	if strings.Contains(line, "for d in $PATH") {
		return []byte(strings.Join(f.s.Programs, "\n") + "\n"), nil
	}
	if m.Home == "" {
		return nil, nil
	}
	// sshd gives the line to the login shell, which is no sh: bash 5.3 run as one has kill -0 "" succeed, and
	// so a guest with no agent seem in use.
	cmd := exec.Command(f.bash, "-c", line)
	cmd.Dir, cmd.Env, cmd.Stdin = m.Home, f.guestEnv(m), bytes.NewReader(c.Stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return nil, &command.ExitError{Code: exit.ExitCode(), Stderr: stderr.Bytes()}
	}
	if err == nil && c.MaxOutput > 0 && len(out) > c.MaxOutput {
		return nil, command.ErrOutput
	}
	return out, err
}

// home gives m, just made, a home: a copy of from's when it is not "".
func (f *Fake) home(m *Machine, from string) error {
	if f.homes == "" {
		return nil
	}
	f.ids++
	m.Home = filepath.Join(f.homes, strconv.Itoa(f.ids)) // never a deleted machine's
	if from == "" {
		return os.Mkdir(m.Home, 0o755)
	}
	if out, err := exec.Command(f.cp, "-Rp", from, m.Home).CombinedOutput(); err != nil {
		return refuse("%s", out)
	}
	return nil
}

// Shell and Inputs are the paths in a guest's store of the devshell of a project with that flake.lock, and of
// what the flake is evaluated from, which no profile holds.
func Shell(lock string) string  { return "/nix/store/shell of " + lock }
func Inputs(lock string) string { return "/nix/store/inputs of " + lock }

// generation makes path the last of a profile's, unless it is.
func generation(profile *[]string, path string) {
	if n := len(*profile); n == 0 || (*profile)[n-1] != path {
		*profile = append(*profile, path)
	}
}

// copy is `nix copy … --to ssh-ng://<user>@<address>?… <path>`: root is let in by the installer's system
// alone, and in any other the user's nix-daemon must be root's, by a sudo that asks nothing.
func (f *Fake) copy(args []string) error {
	_, to, _ := strings.Cut(args[len(args)-2], "ssh-ng://")
	login, options, _ := strings.Cut(to, "?")
	user, address, _ := strings.Cut(login, "@")
	m := f.at(address)
	if m == nil || !m.Installed || f.s.LockedOut && m.System != "" || (user == "root") != (m.System == "") {
		return refuse("cannot open connection to %s", to)
	}
	if user != "root" && (f.s.SudoAsks || !strings.HasSuffix(options, "&remote-program=sudo%20-n%20nix-daemon")) {
		return refuse("lacks a signature by a trusted key")
	}
	m.Copied = args[len(args)-1]
	if !slices.Contains(m.Store, m.Copied) {
		m.Store = append(m.Store, m.Copied)
	}
	return nil
}

// System is the system of the whole configuration as Definition has it, in nix's store.
func (f *Fake) System() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.system()
}

func (f *Fake) system() string { return filepath.Join(f.store, "system"+f.s.Definition) }

// nix makes the installer's image, or the whole system, in its store, and a link to it where --out-link
// says.
func (f *Fake) nix(c command.Call) error {
	i := slices.Index(c.Args, "--out-link")
	if i < 0 {
		return nil
	}
	if strings.HasSuffix(c.Args[len(c.Args)-1], ".config.system.build.toplevel") {
		return os.Symlink(f.system(), c.Args[i+1])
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
		m := Machine{Name: args[1], State: "stopped", DiskGB: args[3], MACAddress: f.mac()}
		err := f.home(&m, "")
		f.s.Machines = append(f.s.Machines, m)
		return nil, err
	case "get": // --format json <name>
		args = args[2:]
	}
	overwrite := verb == "clone" && args[0] == "--overwrite"
	if overwrite {
		args = args[1:]
	}
	m := f.find(args[0])
	if m == nil {
		return nil, refuse("the specified VM %q does not exist", args[0])
	}
	switch verb {
	case "get":
		return json.Marshal(m)
	case "clone":
		old := f.find(args[1])
		if old != nil && !overwrite {
			return nil, refuse("VM %q already exists", args[1])
		}
		to := *m
		to.Systems, to.Shells, to.Store = slices.Clone(m.Systems), slices.Clone(m.Shells), slices.Clone(m.Store)
		to.Name, to.State, to.exited = args[1], "stopped", nil
		to.MACAddress = f.mac()
		if err := f.home(&to, m.Home); err != nil {
			return nil, err
		}
		if old != nil {
			*old = to
			return nil, nil
		}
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
	m.Logs = true
	if m.MachineID == "" {
		f.ids++
		m.MachineID = fmt.Sprint("id ", f.ids)
	}
	if m.exited = exited; f.s.Late == 0 {
		m.State = "running"
	}
	return exited, nil
}
