package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// foreign are machines that are not the worklog's, though some look like it.
var foreign = []string{"ash-devbox", "qm-agent-base", "my-qm-vm-run-1", "qm-vm-"}

// testHarness is the configured harness that a guest can run, and accounts its account, with a minter.
const testHarness = "claude"

var accounts = map[string]config.Account{"claude": {ModelMinter: []string{vmtest.Mint, "model"}, GitHubMinter: []string{vmtest.Mint, "github"}},
	"antigravity": {ModelMinter: []string{vmtest.Mint}, GitHubMinter: []string{vmtest.Mint}}}

// fixture is the environment "far" on a fake holding the foreign machines, and what Build said.
type fixture struct {
	*vmtest.Fake
	vm   VM
	said []string
}

func newFixture(t *testing.T, change func(*config.Environment)) *fixture {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "it's a key")
	if err := os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	none := ""
	env := config.Environment{Kind: config.KindVM, Base: "path:/guests#agent", SSHKey: key, SSHUser: "devbox", MemoryGB: 8, Builders: &none}
	if change != nil {
		change(&env)
	}
	f := &fixture{Fake: vmtest.New(t, foreign...)}
	v, err := New(config.Config{Environment: map[string]config.Environment{"far": env},
		Harness: map[string]config.Harness{testHarness: {Kind: "claude"}, "agy": {Kind: "antigravity"}}, Account: accounts,
		Projects: config.Projects{Root: filepath.Join(dir, "src")}}, "far",
		Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Host: f.Host(), Dir: filepath.Join(dir, "state"), Run: f.Run, Start: f.Start,
			AskBuilder: true,
			Bounds:     Bounds{Poll: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	f.vm = v
	return f
}

func (f *fixture) build(t *testing.T, repo string) {
	t.Helper()
	f.said = nil
	if err := f.vm.Build(t.Context(), repo, func(l string) { f.said = append(f.said, l) }); err != nil {
		t.Fatal(err)
	}
}

// ours are the machines of the worklog's whose name starts with start.
func (f *fixture) ours(start string) []string {
	var out []string
	for _, m := range f.Machines() {
		if strings.HasPrefix(m, start) && !slices.Contains(foreign, m) {
			out = append(out, m)
		}
	}
	return out
}

// untouched checks that the foreign machines are as they were, and were named by no call.
func (f *fixture) untouched(t *testing.T) {
	t.Helper()
	for _, name := range foreign {
		if m := f.Machine(name); m.Name != name || m.State != "stopped" || m.MemoryMB != "" {
			t.Errorf("the developer's %s is now %+v", name, m)
		}
		for _, c := range f.Calls() {
			if slices.Contains(strings.Fields(c), name) {
				t.Errorf("call on the developer's machine: %s", c)
			}
		}
	}
}

// Preparing a project makes one base and one template, whole, stopped and warm; a second time makes
// nothing; a changed lock makes a new template, and deletes the old one once no guest is its clone.
func TestBuild(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	if devbox.Installer == "" || devbox.ParentPublicKeyVar == "" || devbox.PrivateKeyVar == "" {
		t.Errorf("devbox.json lacks a name: %+v", devbox)
	}
	bases, templates := f.ours(basePrefix), f.ours(templatePrefix)
	if len(bases) != 1 || len(templates) != 1 || len(f.ours(prefix)) != 2 {
		t.Fatalf("machines %q", f.Machines())
	}
	if b := f.Machine(bases[0]); !b.Installed || b.Bootstrap || b.System != f.System() || b.Project || b.State != "stopped" || b.DiskGB != "80" || b.MemoryMB != "8192" {
		t.Errorf("base %+v", b)
	}
	if m := f.Machine(templates[0]); !m.Warm || m.State != "stopped" || m.MachineID != "" {
		t.Errorf("template %+v", m)
	}
	calls := strings.Join(f.Calls(), "\n")
	for _, want := range []string{
		"--option builders  path:/guests#nixosConfigurations.agent.config." + devbox.Installer,
		"--option builders  path:/guests#nixosConfigurations.agent.config.system.build.toplevel",
		"tart run --no-graphics --no-audio --disk ", ":ro qm-vm-new-base-",
		"nix copy --quiet --no-check-sigs --to ssh-ng://root@qm-vm-new-base-", "it%27s%20a%20key " + f.System(),
		" push --quiet --no-verify ", vmtest.Rev + ":" + trunkRef,
		` && nix develop --profile "$HOME/devshell" -c true && sync`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in the calls:\n%s", want, calls)
		}
	}
	for _, attribute := range []string{devbox.Installer, toplevel} {
		if env := f.BuildEnv(attribute); !slices.Contains(env, devbox.ParentPublicKeyVar+"="+f.vm.publicKey()) || !slices.Contains(env, devbox.PrivateKeyVar+"=") {
			t.Errorf("the build of %s ran with %q", attribute, env)
		}
	}
	if env := f.Env(vmtest.Nix); !strings.HasPrefix(env[len(env)-1], "NIX_SSHOPTS=-F /dev/null -o IdentitiesOnly=yes ") {
		t.Errorf("the copy ran with %q", env)
	}
	if env := f.Env(vmtest.Git); !strings.Contains(env[len(env)-1], "GIT_SSH_COMMAND='/fake/ssh' ") || !strings.Contains(env[len(env)-1], "it'\\''s a key' ") {
		t.Errorf("the push ran with %q", env)
	}
	if env := f.Env(vmtest.Tart); !slices.Contains(env, noPrune) {
		t.Errorf("tart ran with %q", env)
	}

	f.Forget()
	f.build(t, "o/r")
	for _, c := range f.Calls() {
		if !strings.HasPrefix(c, "tart list") && !strings.HasPrefix(c, "git ") || strings.Contains(c, " push ") {
			t.Errorf("a second prepare ran %s", c)
		}
	}
	if len(f.said) != 2 || !strings.HasSuffix(f.said[1], "already there") {
		t.Errorf("said %q", f.said)
	}

	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.build(t, "o/r")
	if got := f.ours(templatePrefix); len(got) != 2 || !slices.Contains(got, templates[0]) {
		t.Errorf("templates %q, want the old one kept for its guest", got)
	}
	if warnings, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil || len(warnings) != 0 {
		t.Fatal(warnings, err)
	}
	if got := f.ours(templatePrefix); len(got) != 1 || got[0] == templates[0] || len(f.ours(basePrefix)) != 1 {
		t.Errorf("templates %q, want the new one alone", got)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 3" })
	f.build(t, "o/r")
	if got := f.ours(templatePrefix); len(got) != 1 || !strings.Contains(strings.Join(f.said, "\n"), "deleted, of another flake.lock") {
		t.Errorf("templates %q, said %q", got, f.said)
	}
	f.untouched(t)
}

// A preparation that trunk moved under prunes by the trunk there is when it ends: it leaves the template
// that another preparation made meanwhile, and deletes its own.
func TestBuildWhileTrunkMoves(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	var newer []string
	var said []string
	err := f.vm.Build(t.Context(), "o/r", func(l string) {
		said = append(said, l)
		if strings.HasPrefix(l, "entering the devshell") {
			f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
			f.build(t, "o/r")
			newer = f.ours(templatePrefix)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.ours(templatePrefix); len(newer) != 1 || !slices.Equal(got, newer) {
		t.Errorf("templates %q, want the newer one, %q", got, newer)
	}
	if !strings.Contains(strings.Join(said, "\n"), "the flake.lock of o/r's trunk changed meanwhile") {
		t.Errorf("said %q", said)
	}
}

// Another base reference, key or disk is another base; the templates of the old one are kept, since
// another environment may use them, and told of.
func TestBuildAnotherBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.vm.env.Base = "path:/guests#other"
	f.build(t, "o/r")
	if len(f.ours(basePrefix)) != 2 || len(f.ours(templatePrefix)) != 2 || !strings.Contains(strings.Join(f.said, "\n"), "kept, of another base") {
		t.Errorf("machines %q, said %q", f.Machines(), f.said)
	}
	first, _ := f.vm.base()
	f.vm.env.DiskGB = 120
	if second, _ := f.vm.base(); first == second {
		t.Error("another disk size has the same base")
	}
}

// A base made before the recipe was in its name, which holds the installer's system alone, is not reused.
func TestOldBaseIsNotReused(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	old := basePrefix + digest(f.vm.env.Base, "ssh-ed25519 AAAA", "80")
	f.Edit(func(s *vmtest.State) {
		s.Machines = append(s.Machines, vmtest.Machine{Name: old, State: "stopped", Installed: true})
	})
	f.build(t, "")
	if got := f.ours(basePrefix); len(got) != 2 || f.Machine(old).System != "" {
		t.Errorf("bases %q", got)
	}
}

// A preparation that fails leaves no machine that reads as ready, nor a half-made one, and one left
// by a process that died is made again.
func TestBuildFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fail   func(*vmtest.State)
		bounds func(*Bounds)
		want   string
		left   int // of the worklog's
	}{
		"the image":                     {fail: func(s *vmtest.State) { s.Fail["nix build --quiet --impure"] = "boom" }, want: "boom"},
		"the install":                   {fail: func(s *vmtest.State) { s.Silent = true }, bounds: func(b *Bounds) { b.Install = 50 * time.Millisecond }, want: "still running after"},
		"an install that stopped early": {fail: func(s *vmtest.State) { s.BadInstall = true }, bounds: func(b *Bounds) { b.Boot = 100 * time.Millisecond }, want: "was installed, but does not work: "},
		"the system":                    {fail: func(s *vmtest.State) { s.Fail["config.system.build.toplevel"] = "boom" }, want: "nix build: boom"},
		"the copy":                      {fail: func(s *vmtest.State) { s.Fail["nix copy"] = "boom" }, want: "to its whole configuration: nix copy: boom"},
		"the switch":                    {fail: func(s *vmtest.State) { s.Fail["switch-to-configuration"] = "boom" }, want: "to its whole configuration: ssh: boom"},
		"a switch that did not take":    {fail: func(s *vmtest.State) { s.OldBoot = true }, want: "it booted another system"},
		"a system without the key":      {fail: func(s *vmtest.State) { s.LockedOut = true }, bounds: func(b *Bounds) { b.Boot = 2 * time.Second }, want: "ssh: permission denied\none of its modules may break the boot, sshd or the network, or its lib.mkGuest may be older"},
		"the installer's system":        {fail: func(s *vmtest.State) { s.Fail["--delete-generations"] = "boom" }, want: "removing the systems before it from path:/guests#agent: ssh: boom"},
		"a sudo that asks":              {fail: func(s *vmtest.State) { s.SudoAsks = true }, want: "devbox must have sudo with no password"},
		"a password for the user":       {fail: func(s *vmtest.State) { s.Passwords = "devbox" }, want: "sshd must refuse passwords for devbox"},
		"a password for root":           {fail: func(s *vmtest.State) { s.Passwords = "root" }, want: "sshd must refuse passwords for root"},
		"a password for others":         {fail: func(s *vmtest.State) { s.Passwords = "nobody" }, want: "sshd must refuse passwords for nobody"},
		"the machine id":                {fail: func(s *vmtest.State) { s.Fail["/etc/machine-id"] = "boom" }, want: "resetting the machine id: ssh: boom"},
		"the reference":                 {fail: func(s *vmtest.State) { s.Fail["nix flake metadata"] = "boom" }, want: "nix flake metadata: boom"},
		"the push":                      {fail: func(s *vmtest.State) { s.Fail[" push "] = "boom" }, want: "sending the project's trunk: git push: boom", left: 1},
		"the devshell":                  {fail: func(s *vmtest.State) { s.Fail["nix develop"] = "boom" }, want: "entering the devshell: ssh: boom", left: 1},
		"no flake.lock":                 {fail: func(s *vmtest.State) { s.Lock = "" }, want: "o/r has no flake.lock at trunk"},
		"the clone":                     {fail: func(s *vmtest.State) { s.Fail["tart clone qm-vm-base"] = "boom" }, want: "boom", left: 1},
		"a base of another make": {fail: func(s *vmtest.State) {
			s.Fail["nix build --quiet --impure"] = "error: flake 'path:/guests' does not provide attribute 'nixosConfigurations.agent'"
		}, want: "must name a guest made with this quartermaster's lib.mkGuest"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			if tc.bounds != nil {
				tc.bounds(&f.vm.at.Bounds)
			}
			f.Edit(tc.fail)
			err := f.vm.Build(t.Context(), "o/r", func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
			if got := f.ours(prefix); len(got) != tc.left {
				t.Errorf("left %q", got)
			}
			f.untouched(t)
		})
	}

	f := newFixture(t, nil)
	base, err := f.vm.base()
	if err != nil {
		t.Fatal(err)
	}
	f.Edit(func(s *vmtest.State) {
		s.Machines = append(s.Machines, vmtest.Machine{Name: unfinished(base), State: "stopped"},
			vmtest.Machine{Name: newPrefix + "template-old", State: "stopped"}, vmtest.Machine{Name: newPrefix + "template-busy", State: "stopped"})
	})
	// Killed while nix built, before there was a machine.
	links := []string{f.vm.link(installerLink, unfinished(base)), f.vm.link(systemLink, unfinished(base)), f.vm.link(systemLink, newPrefix+"base-old")}
	if err := os.MkdirAll(f.vm.at.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, l := range links {
		if err := os.Symlink("/nix/store/installer", l); err != nil {
			t.Fatal(err)
		}
	}
	release, err := f.vm.lock(t.Context(), prefix+"template-busy")
	if err != nil {
		t.Fatal(err)
	}
	f.build(t, "")
	if !slices.Contains(f.Machines(), newPrefix+"template-busy") {
		t.Error("another preparation's machine was deleted")
	}
	for _, l := range links {
		if _, err := os.Lstat(l); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", l, err)
		}
	}
	release()
	f.build(t, "")
	if got := f.ours(prefix); !slices.Equal(got, []string{base}) || !f.Machine(base).Installed {
		t.Errorf("machines %q", got)
	}
}

// A base that may change under its reference is warned of as it is made, one that cannot is not.
func TestUnpinnedBase(t *testing.T) {
	t.Parallel()
	for _, pinned := range []bool{false, true} {
		f := newFixture(t, nil)
		f.Edit(func(s *vmtest.State) { s.Pinned = pinned })
		f.build(t, "")
		if got := strings.Contains(strings.Join(f.said, "\n"), "environment.far.base \"path:/guests#agent\" is not pinned"); got == pinned {
			t.Errorf("pinned %v: said %q", pinned, f.said)
		}
	}
}

// A program that is missing is said before anything is made, not when its turn comes.
func TestMissingProgram(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*Paths){
		"tart": func(p *Paths) { p.Tart = "" }, "ssh": func(p *Paths) { p.SSH = "" },
		"nix": func(p *Paths) { p.Nix = "" }, "git": func(p *Paths) { p.Git = "" },
	} {
		f := newFixture(t, nil)
		lose(&f.vm.at)
		for what, err := range map[string]error{"build": f.vm.Build(t.Context(), "o/r", func(string) {}), "template": f.vm.Template(t.Context(), "o/r", func(string) {})} {
			if err == nil || err.Error() != name+" not found on PATH" || len(f.Calls()) != 0 {
				t.Errorf("%s without %s: %v, calls %q", what, name, err, f.Calls())
			}
		}
	}
	f := newFixture(t, nil)
	f.vm.at.SSH = ""
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || err.Error() != "ssh not found on PATH" || len(f.Calls()) != 0 {
		t.Errorf("a guest without ssh: %v, calls %q", err, f.Calls())
	}
}

// A jj project's trunk is pushed from its git store, wherever that is.
func TestBuildFromJJ(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	if err := os.MkdirAll(filepath.Join(f.vm.cfg.Projects.Project("o/r").Path, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.build(t, "o/r")
	if !slices.ContainsFunc(f.Calls(), func(c string) bool {
		return strings.HasPrefix(c, "git --git-dir /store/git ") && strings.Contains(c, " push ")
	}) {
		t.Errorf("calls %q", f.Calls())
	}
}

// A guest is a running clone of its project's template, one per run, reached by the line it gives, and
// gone once stopped, with no other run's.
func TestGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || !strings.Contains(err.Error(), "run `worklog environment prepare far o/r`") {
		t.Errorf("with no template: %v", err)
	}
	f.build(t, "o/r")
	one, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	ten, err := f.vm.StartGuest(t.Context(), "o/r", "issue-10")
	if err != nil {
		t.Fatal(err)
	}
	if m := f.Machine(one.Name); m.State != "running" || !m.Warm || !strings.HasSuffix(one.Name, "-r-issue-1") ||
		one.SSH[0] != vmtest.SSH || one.SSH[len(one.SSH)-1] != "devbox@"+one.Name {
		t.Errorf("guest %+v, machine %+v", one, m)
	}
	if a, b := f.Machine(one.Name).MachineID, f.Machine(ten.Name).MachineID; a == "" || a == b {
		t.Errorf("machine ids %q and %q", a, b)
	}
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || !strings.Contains(err.Error(), one.Name+", which must be stopped first") {
		t.Errorf("a second guest for the run: %v", err)
	}
	for range 2 { // stopping again finds nothing to do
		if warnings, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil || len(warnings) != 0 {
			t.Fatal(warnings, err)
		}
	}
	if got := f.ours(guestPrefix); !slices.Equal(got, []string{ten.Name}) || len(f.ours(templatePrefix)) != 1 {
		t.Errorf("machines %q", got)
	}
	f.untouched(t)
}

// Two starts of one run make one guest, which the one refused leaves alone.
func TestGuestStartedTwiceAtOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = f.vm.StartGuest(t.Context(), "o/r", "issue-1") })
	}
	wg.Wait()
	got := f.ours(guestPrefix)
	if (errs[0] == nil) == (errs[1] == nil) || len(got) != 1 || f.Machine(got[0]).State != "running" {
		t.Errorf("errors %v, guests %q", errs, got)
	}
	f.Edit(func(s *vmtest.State) { s.StopRaces = true })
	if _, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil || len(f.ours(guestPrefix)) != 0 {
		t.Errorf("a guest that powered off as it was stopped: %v, left %q", err, f.ours(guestPrefix))
	}
}

// A guest that is gone is stopped, whatever keeps the old templates from being looked at.
func TestStopGuestWithNoCheckout(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "" })
	warnings, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1")
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "has no flake.lock") || len(f.ours(guestPrefix)) != 0 {
		t.Errorf("err %v, warnings %q, machines %q", err, warnings, f.Machines())
	}
}

// A stopped machine is whole whatever status its `tart run` ended with.
func TestBuildWhenStoppedRunsFail(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.Edit(func(s *vmtest.State) { s.StopStatus = &command.ExitError{Stderr: []byte("stopped")} })
	f.build(t, "o/r")
	if len(f.ours(basePrefix)) != 1 || len(f.ours(templatePrefix)) != 1 {
		t.Errorf("machines %q", f.Machines())
	}
}

// A guest that does not answer in time, or whose caller gives up, is an error naming it, and deleted.
func TestGuestNeverAnswers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.vm.at.Bounds.Boot = time.Second
	f.Edit(func(s *vmtest.State) { s.Silent = true })
	_, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1")
	if err == nil || !strings.Contains(err.Error(), guestRun("o/r", "issue-1")) || !strings.Contains(err.Error(), "did not answer over ssh within 1s: ssh: connection refused") {
		t.Errorf("err %v", err)
	}
	if got := f.ours(guestPrefix); len(got) != 0 {
		t.Errorf("left %q", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	f.vm.at.Bounds.Boot = time.Minute
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := f.vm.StartGuest(ctx, "o/r", "issue-1"); !errors.Is(err, context.Canceled) {
		t.Errorf("given up: %v", err)
	}
	if got := f.ours(guestPrefix); len(got) != 0 {
		t.Errorf("given up, left %q", got)
	}

	f.Edit(func(s *vmtest.State) { s.Fail["tart run"] = "no space left" })
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || !strings.Contains(err.Error(), "stopped before it answered over ssh: exited non-zero: no space left") {
		t.Errorf("a boot that failed: %v", err)
	}
}

// A machine given up on before Tart lists it as running is stopped once it can be, and only then
// deleted; one that never stops is kept, so that its name is there to stop it by.
func TestGivenUpBeforeListed(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.vm.at.Bounds.Boot = 50 * time.Millisecond
	f.Edit(func(s *vmtest.State) { s.Late = 3 })
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("err %v", err)
	}
	check := func(want int) {
		t.Helper()
		f.Edit(func(s *vmtest.State) {
			if len(s.Orphans) != 0 {
				t.Errorf("deleted while running: %q", s.Orphans)
			}
		})
		if got := f.ours(guestPrefix); len(got) != want {
			t.Errorf("guests %q, want %d", got, want)
		}
	}
	check(0)
	f.Edit(func(s *vmtest.State) { s.Late = 1 << 30 })
	f.vm.at.Bounds.Stop = 50 * time.Millisecond
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err == nil || !strings.Contains(err.Error(), "is kept, as it did not stop within 50ms") {
		t.Errorf("err %v", err)
	}
	check(1)
	f.Edit(func(s *vmtest.State) { s.Late = 1 })
	f.vm.at.Bounds.Stop = time.Minute
	if _, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Error(err)
	}
	check(0)
}

// A guest is not taken for another that answers at its address.
func TestAnotherGuestAnswers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	one, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	f.vm.at.Bounds.Boot = time.Second
	f.Edit(func(s *vmtest.State) { s.Answers = one.Name })
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-2"); err == nil || !strings.Contains(err.Error(), "another machine answers at its address") {
		t.Errorf("err %v", err)
	}
	if got := f.ours(guestPrefix); !slices.Equal(got, []string{one.Name}) || f.Machine(one.Name).State != "running" {
		t.Errorf("guests %q", got)
	}
}

// What a killed preparation left, and Tart cannot delete, is told of and stops no other preparation.
func TestLeftoverThatStays(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	stuck := newPrefix + "template-stuck"
	f.Edit(func(s *vmtest.State) {
		s.Machines = append(s.Machines, vmtest.Machine{Name: stuck, State: "stopped"}, vmtest.Machine{Name: newPrefix + "template-z", State: "stopped"})
		s.Fail["tart delete "+stuck] = "busy"
	})
	f.build(t, "o/r")
	if len(f.ours(templatePrefix)) != 1 || !slices.Equal(f.ours(newPrefix), []string{stuck}) ||
		!strings.Contains(strings.Join(f.said, "\n"), stuck+": left by a preparation that was killed, and still there: tart delete: busy") {
		t.Errorf("machines %q, said %q", f.Machines(), f.said)
	}
}

// No call that changes a machine is made on one that is not the worklog's, whoever asks.
func TestForeignMachinesAreRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	for _, name := range foreign {
		f.Edit(func(s *vmtest.State) {
			for i := range s.Machines {
				s.Machines[i].State = "running"
			}
		})
		_, started := f.vm.start(name)
		for what, err := range map[string]error{
			"stop": f.vm.stop(t.Context(), name), "delete": f.vm.delete(t.Context(), name), "discard": f.vm.discard(t.Context(), name),
			"clone": f.vm.clone(t.Context(), "qm-vm-base-1", name, false), "set": f.vm.setMemory(t.Context(), name),
			"create": f.vm.create(t.Context(), name), "run": started,
		} {
			if err == nil || !strings.Contains(err.Error(), "is not a machine of the worklog's") {
				t.Errorf("%s %s: %v", what, name, err)
			}
		}
	}
	for _, c := range f.Calls() {
		if !strings.HasPrefix(c, "tart list") {
			t.Errorf("ran %s", c)
		}
	}
}

// Two projects, or two runs, never share a name, whatever their characters.
func TestNamesAreApart(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, c := range [][2]string{{"a-b/c", "x"}, {"a/b-c", "x"}, {"a/b.c", "x"}, {"a/b-c", "x-y"}, {"a/b-c", "x.y"}, {"a/b-c", strings.Repeat("x", 40)}, {"a/b-c", strings.Repeat("x", 41)}} {
		tpl := template{project: digest(c[0]), lock: "l", base: "b", repo: label(c[0])}
		name := tpl.guest(c[0], c[1])
		if seen[name] || !tpl.cloneOf(name) || len(name) > 110 {
			t.Errorf("%q: %s", c, name)
		}
		seen[name] = true
		if got, ok := parseTemplate(tpl.name()); !ok || got != tpl {
			t.Errorf("%s reads as %+v", tpl.name(), got)
		}
	}
}

// Preflight says what is missing, and asks the builder only when a base has yet to be built.
func TestPreflight(t *testing.T) {
	t.Parallel()
	check := func(f *fixture, want ...string) {
		t.Helper()
		ready := f.vm.Preflight(t.Context(), testHarness, "agy") // agy never runs in one
		got, warnings := ready[0].Failures, ready[0].Warnings
		if len(ready) != 2 || len(ready[1].Failures) != 0 || len(got) != len(want) || len(warnings) != 0 {
			t.Errorf("failures %q, warnings %q, want %q", got, warnings, want)
			return
		}
		for i := range want {
			if !strings.Contains(got[i], want[i]) {
				t.Errorf("failure %q, want %q", got[i], want[i])
			}
		}
	}
	f := newFixture(t, nil)
	check(f, "is not installed: run `worklog environment prepare far`")
	f.vm.at.Bounds.Builder = 100 * time.Millisecond
	f.Edit(func(s *vmtest.State) { s.Hung = true })
	check(f, "is not installed", "did not answer within 100ms: start it, or name another with environment.far.builders")
	if err := f.vm.Build(t.Context(), "", func(string) {}); err == nil || !strings.Contains(err.Error(), "did not answer within") || len(f.ours(prefix)) != 0 {
		t.Errorf("a build with that builder: %v", err)
	}
	f.vm.at.AskBuilder = false // as bosun's tick
	check(f, "is not installed")
	f.vm.at.Bounds.Builder = time.Minute
	f.Edit(func(s *vmtest.State) { s.Hung = false })
	f.build(t, "")
	f.Forget()
	check(f)
	if calls := f.Calls(); len(calls) != 1 {
		t.Errorf("calls %q", calls)
	}
	f.vm.cfg.Account = map[string]config.Account{"claude": {ModelMinter: []string{"/fake/mint"}, GitHubMinter: []string{"no-minter"}}}
	check(f, "github_minter no-minter not found on PATH")
	f.vm.cfg.Account = accounts
	f.vm.at.Bounds.List = 10 * time.Millisecond
	f.Edit(func(s *vmtest.State) { s.TartHung = true })
	check(f, "tart list: context deadline exceeded")
	f.vm.at.Tart = ""
	check(f, "tart not found on PATH")

	check(newFixture(t, func(e *config.Environment) { e.Base, e.SSHUser = "", "" }), `environment "far" lacks base, ssh_user`)
	check(newFixture(t, func(e *config.Environment) { e.SSHKey = "/nowhere/key" }), "the public half of ssh_key")
}

// A vm base records the versions of harnesses installed in it when built; Preflight compares them with this
// machine's without booting the base. Stderr is not merged into stdout, and ssh/command failures are recorded
// as errors so preflight warns.
func TestPreflightBaseHarnessVersion(t *testing.T) {
	t.Parallel()
	hereBin := t.TempDir()
	if err := exectest.WriteScript(filepath.Join(hereBin, "claude"), "echo '2.1.358 (Claude Code)'\n"); err != nil {
		t.Fatal(err)
	}
	if err := exectest.WriteScript(filepath.Join(hereBin, "mint"), "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		says     string
		fail     string
		wantWarn string
	}{
		"older":       {says: baseVersionOK + "2.1.318 (Claude Code)\n", wantWarn: "has version 2.1.318, older than this machine's 2.1.358"},
		"equal":       {says: baseVersionOK + "2.1.358 (Claude Code)\n"},
		"newer":       {says: baseVersionOK + "2.1.400 (Claude Code)\n"},
		"unparseable": {says: baseVersionOK + "not-a-version\n", wantWarn: "could not be read"},
		"cmd fails":   {fail: "broken", wantWarn: "could not be read: ssh: broken"},
		"not in base": {says: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			f.vm.at.Host.Env = []string{"PATH=" + hereBin}
			f.vm.cfg.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}
			f.Edit(func(s *vmtest.State) {
				if c.says != "" {
					s.Says = map[string]string{"--version": c.says}
				}
				if c.fail != "" {
					s.Fail = map[string]string{"--version": c.fail}
				}
			})
			f.build(t, "")
			for _, call := range f.Calls() {
				if strings.Contains(call, "--version") && strings.Contains(call, "2>&1") && strings.Contains(call, "exec ") {
					// Ensure the version command itself does not merge stderr into stdout.
					if _, after, ok := strings.Cut(call, "exec "); ok && strings.Contains(after, "2>&1") {
						t.Errorf("version probe merges stderr into stdout: %s", call)
					}
				}
			}
			f.Forget()
			r := f.vm.Preflight(t.Context(), testHarness)[0]
			if len(r.Failures) != 0 {
				t.Fatalf("unexpected failures: %q", r.Failures)
			}
			if calls := f.Calls(); len(calls) != 1 {
				t.Errorf("preflight booted or made extra calls: %q", calls)
			}
			if c.wantWarn == "" {
				if len(r.Warnings) != 0 {
					t.Errorf("got warnings %q, want none", r.Warnings)
				}
				return
			}
			if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], c.wantWarn) {
				t.Errorf("got warnings %q, want one containing %q", r.Warnings, c.wantWarn)
			}
		})
	}
}

// Prepare reads the guest's harness version before writing the launch credentials to the guest.
func TestPrepareVersionBeforeTokens(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.Edit(func(s *vmtest.State) {
		s.Says = map[string]string{
			"--version": "2.1.318 (Claude Code)\n",
			`"$HOME"`:   "/home/devbox\n",
			"rev-parse": vmtest.Rev + "\n",
		}
	})
	c := environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws"}
	// Wrap the host git so Prepare's populate succeeds while trunk's flake.lock still matches the built template.
	origGit := f.vm.at.Host.Git
	f.vm.at.Host.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "remote.origin.url"):
			return []byte("https://github.com/o/r.git\n"), nil
		case slices.Contains(args, "for-each-ref"):
			return nil, nil
		case slices.Contains(args, "bundle"):
			return nil, nil
		case slices.Contains(args, "symbolic-ref"):
			return []byte("main\n"), nil
		case slices.Contains(args, "user.name"):
			return []byte("Dev\n"), nil
		case slices.Contains(args, "user.email"):
			return []byte("dev@example.com\n"), nil
		default:
			return origGit(ctx, dir, args...)
		}
	}
	f.vm.at.Host.JJ = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte("dev@example.com\n"), nil
	}
	f.Forget()
	line, err := f.vm.Prepare(t.Context(), environment.Run{Checkout: c, Harness: testHarness})
	if err != nil {
		t.Fatal(err)
	}
	line.Started()
	if line.HarnessVersion != "2.1.318" {
		t.Errorf("HarnessVersion = %q, want 2.1.318", line.HarnessVersion)
	}
	verIdx, tokIdx := -1, -1
	for i, call := range f.Calls() {
		if strings.Contains(call, "--version") && verIdx < 0 {
			verIdx = i
		}
		if strings.Contains(call, "cat >"+tokens) && tokIdx < 0 {
			tokIdx = i
		}
	}
	if verIdx < 0 || tokIdx < 0 || verIdx > tokIdx {
		t.Errorf("version probe at %d, tokens write at %d; want version before tokens\ncalls:\n%s", verIdx, tokIdx, strings.Join(f.Calls(), "\n"))
	}
}

// The kind allows nix and every host and keeps a run's checkout itself. A run whose template is not ready,
// or lacks its harness, waits; one that has its guest does not.
func TestEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	if a := f.vm.Allows(); !a.Nix || a.Network != environment.NetworkOpen || a.SharedStore || !a.OffHost {
		t.Errorf("allows %+v", a)
	}
	c := environment.Checkout{Repo: "o/r", Name: "issue-1", Path: "/ws"}
	_, atPrepare := f.vm.Prepare(t.Context(), environment.Run{Checkout: c, Harness: testHarness})
	for what, err := range map[string]error{"asked": f.vm.ReadyFor(t.Context(), c, testHarness), "at Prepare": atPrepare} {
		if !isNotReady(err) || !strings.Contains(err.Error(), "run `worklog environment prepare far o/r`") {
			t.Errorf("with no template, %s: %v", what, err)
		}
	}
	if got := f.ours(prefix); len(got) != 0 {
		t.Errorf("it built %q", got)
	}
	f.build(t, "o/r")
	if err := f.vm.ReadyFor(t.Context(), c, testHarness); err != nil {
		t.Errorf("with its template: %v", err)
	}
	hung := f.vm
	hung.at.Bounds.List = 10 * time.Millisecond
	f.Edit(func(s *vmtest.State) { s.TartHung = true })
	if err := hung.ReadyFor(t.Context(), c, testHarness); err == nil || strings.Contains(err.Error(), vocab.EnvironmentNotReady) {
		t.Errorf("a tart that does not answer, which preparing does not help: %v", err)
	}
	f.Edit(func(s *vmtest.State) { s.TartHung = false })
	template := f.ours(templatePrefix)[0]
	f.vm.cfg.Harness = map[string]config.Harness{testHarness: {Kind: "claude", Command: "/opt/bin/other"}}
	if err := f.vm.ReadyFor(t.Context(), c, testHarness); !isNotReady(err) || !strings.Contains(err.Error(), `has guests of o/r with no "other"`) || !strings.Contains(err.Error(), "tart delete "+template) {
		t.Errorf("with no program of the harness's: %v", err)
	}
	if n := len(f.ours(guestPrefix)); n != 0 {
		t.Errorf("%d guests were made to ask", n)
	}
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.vm.cfg.Harness = map[string]config.Harness{testHarness: {Kind: "claude"}}
	if err := f.vm.ReadyFor(t.Context(), c, testHarness); err != nil {
		t.Errorf("a run with its guest waits for a template: %v", err)
	}
	// Its guest's own template says what it can run, whatever trunk's would.
	f.vm.cfg.Harness = map[string]config.Harness{testHarness: {Kind: "claude", Command: "/opt/bin/absent"}}
	if err := f.vm.ReadyFor(t.Context(), c, testHarness); err == nil || isNotReady(err) || !strings.Contains(err.Error(), `has no "absent"`) {
		t.Errorf("a guest with no program of the harness's: %v", err)
	}
	f.vm.cfg.Harness = map[string]config.Harness{testHarness: {Kind: "claude"}}
	if left := f.vm.Remove(c); len(left) != 0 || len(f.ours(guestPrefix)) != 0 {
		t.Errorf("left %q, machines %q", left, f.Machines())
	}
	// A template from before its programs were listed is made again.
	f.build(t, "o/r")
	template = f.ours(templatePrefix)[0]
	if err := os.Remove(f.vm.programs(template)); err != nil {
		t.Fatal(err)
	}
	if err := f.vm.ReadyFor(t.Context(), environment.Checkout{Repo: "o/r"}, testHarness); !isNotReady(err) || !strings.Contains(err.Error(), "must be made again") {
		t.Errorf("with no list: %v", err)
	}
	f.build(t, "o/r")
	if len(f.ours(templatePrefix)) != 1 || len(f.said) < 2 || !strings.Contains(f.said[1], "made before its programs were listed") {
		t.Errorf("said %q", f.said)
	}
	if _, err := New(config.Config{Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen}}}, "box", Paths{}); err == nil {
		t.Error("a playpen is a vm")
	}
}

// isNotReady reports whether err is an environment not prepared for the project.
func isNotReady(err error) bool {
	_, ok := errors.AsType[*environment.NotReadyError](err)
	return ok
}

// TestResting runs what asks a guest whether an agent is in it in the shells that a login may have: with no pid
// file, kill -0 "" fails in some and succeeds in others.
func TestResting(t *testing.T) {
	t.Parallel()
	shells := map[string][]string{"sh": {"/bin/sh"}}
	if bash, err := exec.LookPath("bash"); err == nil {
		shells["bash"], shells["bash as sh"] = []string{bash}, []string{bash, "--posix"}
	}
	for shell, argv := range shells {
		for _, c := range []struct {
			name  string
			files map[string]string
			want  int
		}{
			{"no agent yet", nil, 0},
			{"an empty pid", map[string]string{pid: ""}, 0},
			{"an agent that ended", map[string]string{pid: "99999999\n"}, 0}, // over any system's highest pid
			{"an agent at work", map[string]string{pid: strconv.Itoa(os.Getpid()) + "\n"}, inUse},
			{"an agent about to start", map[string]string{tokens: "x\n"}, inUse},
		} {
			t.Run(shell+", "+c.name, func(t *testing.T) {
				t.Parallel()
				home := t.TempDir()
				if err := os.Mkdir(filepath.Join(home, runDir), 0o755); err != nil {
					t.Fatal(err)
				}
				for name, content := range c.files {
					if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.CommandContext(t.Context(), argv[0], append(slices.Clone(argv[1:]), "-c", resting)...)
				cmd.Dir, cmd.Env = home, []string{"PATH=" + exectest.Path()}
				out, err := cmd.CombinedOutput()
				if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
					t.Fatal(err)
				}
				if got := cmd.ProcessState.ExitCode(); got != c.want {
					t.Errorf("status %d, want %d: %s", got, c.want, out)
				}
			})
		}
	}
}

// A guest is at rest only while it is stopped by Rest, told that its report was read. One that anything
// else stopped, or that was started since, by a collection or by hand, may hold a report nobody read.
func TestRestedGuest(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	g, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	c := environment.Checkout{Repo: "o/r", Name: "issue-1"}
	work := f.vm.Collect(c)
	is := func(when, state string, want bool) {
		t.Helper()
		if got, err := work.Rested(t.Context()); err != nil || got != want {
			t.Errorf("%s: rested %v, %v", when, got, err)
		}
		if m := f.Machine(g.Name); m.State != state {
			t.Errorf("%s: the guest is %q, want %s", when, m.State, state)
		}
	}
	rest := func(read environment.Reading) {
		t.Helper()
		if err := f.vm.Rest(t.Context(), c, read); err != nil {
			t.Fatal(err)
		}
	}
	read := func() {
		t.Helper()
		if _, err := work.File(t.Context(), environment.Report, 1<<10); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() { // as a restart of the host does
		t.Helper()
		if _, err := f.Run(t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", g.Name}}); err != nil {
			t.Fatal(err)
		}
	}
	is("started", "running", false)
	stop()
	is("the host restarted", "stopped", false)
	read()
	rest(environment.Unread)
	is("its report was not read", "stopped", false)
	read()
	rest(environment.AllRead)
	is("at rest", "stopped", true)
	rest(environment.Unread)
	is("asked to rest again", "stopped", true)
	read()
	is("read again", "running", false)
	stop()
	is("the host restarted after that", "stopped", false)

	read()
	rest(environment.AllRead)
	if _, err := f.Start(command.Call{Path: vmtest.Tart, Args: []string{"run", g.Name}}, filepath.Join(t.TempDir(), "log")); err != nil {
		t.Fatal(err)
	}
	is("started by hand", "running", false)
	read()
	stop()
	is("read, then stopped", "stopped", false)

	read()
	rest(environment.AllRead)
	if _, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	is("deleted", "", false)
	if _, err := os.Stat(f.vm.restedMark(g.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its mark is left: %v", err)
	}
}

// A sweep stops and deletes the guest that no run accounts for, and no other machine: not one that a run
// accounts for, one whose agent is being started, or one that was claimed, whatever became of its record.
func TestSweep(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	guest := func(run string) string {
		g, err := f.vm.StartGuest(t.Context(), "o/r", run)
		if err != nil {
			t.Fatal(err)
		}
		return g.Name
	}
	left, stopped, claimed, starting, read, elsewhere := guest("issue-1"), guest("issue-2"), guest("issue-3"), guest("issue-4"), guest("issue-5"), guest("issue-6")
	if err := f.vm.stop(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	var held []func()
	for _, name := range []string{startLock(environment.Checkout{Repo: "o/r", Name: "issue-4"}), guestRun("o/r", "issue-5")} {
		release, err := f.vm.lock(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	if err := os.Remove(f.vm.disposableMark(guestRun("o/r", "issue-6"))); err != nil {
		t.Fatal(err)
	}
	runs := func() ([]environment.Checkout, error) {
		return []environment.Checkout{{Repo: "o/r", Name: "issue-3"}, {Repo: "o/other", Name: "issue-1"}}, nil
	}
	sweep := func(deleted int, want ...string) {
		t.Helper()
		got, err := f.vm.Sweep(t.Context(), runs)
		if err != nil || len(got) != deleted {
			t.Errorf("deleted %q, err %v, want %d", got, err, deleted)
		}
		slices.Sort(want)
		if now := f.ours(guestPrefix); !slices.Equal(slices.Sorted(slices.Values(now)), want) {
			t.Errorf("guests %q, want %q", now, want)
		}
	}
	templates := f.ours(templatePrefix)
	sweep(2, claimed, starting, read, elsewhere)
	if !slices.Contains(f.Calls(), "tart stop "+left) {
		t.Errorf("%s was not stopped", left)
	}
	if m := f.Machine(claimed); m.State != "running" {
		t.Errorf("the guest of a run is %s", m.State)
	}
	for _, release := range held {
		release()
	}
	sweep(2, claimed, elsewhere)
	sweep(0, claimed, elsewhere)
	if now := f.ours(templatePrefix); !slices.Equal(now, templates) || len(f.ours(basePrefix)) != 1 {
		t.Errorf("machines %q", f.Machines())
	}
	f.untouched(t)
}

// A run claimed after the sweep first looked keeps its guest, and so does every guest while the runs cannot
// be told. One that cannot be deleted is named, and the next sweep tries again.
func TestSweepLooksAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	g, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1")
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	if got, err := f.vm.Sweep(t.Context(), func() ([]environment.Checkout, error) {
		if asked++; asked == 1 {
			return nil, nil
		}
		return []environment.Checkout{{Repo: "o/r", Name: "issue-1"}}, nil
	}); err != nil || len(got) != 0 || asked != 2 {
		t.Errorf("claimed meanwhile: deleted %q, err %v, asked %d", got, err, asked)
	}
	unread := errors.New("unread")
	for fails := 1; fails <= 2; fails++ {
		asked = 0
		if got, err := f.vm.Sweep(t.Context(), func() ([]environment.Checkout, error) {
			if asked++; asked == fails {
				return nil, unread
			}
			return nil, nil
		}); !errors.Is(err, unread) || len(got) != 0 {
			t.Errorf("read %d fails: deleted %q, err %v", fails, got, err)
		}
	}
	if m := f.Machine(g.Name); m.State != "running" {
		t.Fatalf("the guest is %+v", m)
	}
	none := func() ([]environment.Checkout, error) { return nil, nil }
	f.Edit(func(s *vmtest.State) { s.Fail = map[string]string{"tart delete": "busy"} })
	if got, err := f.vm.Sweep(t.Context(), none); err == nil || !strings.Contains(err.Error(), guestRun("o/r", "issue-1")) || len(got) != 0 {
		t.Errorf("deleted %q, err %v", got, err)
	}
	f.Edit(func(s *vmtest.State) { s.Fail = nil })
	if got, err := f.vm.Sweep(t.Context(), none); err != nil || len(got) != 1 || len(f.ours(guestPrefix)) != 0 {
		t.Errorf("deleted %q, err %v", got, err)
	}
}

// A guest that Remove could not even look for is still the next sweep's to delete, and the developer is told so
// only when it is. With nothing to delete, a sweep does not ask Tart, nor does it once the mark is of no guest.
func TestSweepAfterRemove(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	c := environment.Checkout{Repo: "o/r", Name: "issue-1"}
	mark := f.vm.disposableMark(guestRun(c.Repo, c.Name))
	if _, err := f.vm.StartGuest(t.Context(), c.Repo, c.Name); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(mark); err != nil { // claimed
		t.Fatal(err)
	}
	none := func() ([]environment.Checkout, error) { return nil, nil }
	sweep := func(deleted int, asks bool) {
		t.Helper()
		f.Forget()
		got, err := f.vm.Sweep(t.Context(), none)
		if err != nil || len(got) != deleted || (len(f.Calls()) > 0) != asks {
			t.Errorf("deleted %q, err %v, calls %q", got, err, f.Calls())
		}
	}
	remove := func(want string) {
		t.Helper()
		f.Edit(func(s *vmtest.State) { s.Fail = map[string]string{"tart list": "no answer"} })
		if left := f.vm.Remove(c); len(left) != 1 || !strings.Contains(left[0], want) {
			t.Errorf("left %q, want %q", left, want)
		}
		f.Edit(func(s *vmtest.State) { s.Fail = nil })
	}
	sweep(0, false)

	// A file where the marks' directory goes: none can be written.
	if err := errors.Join(os.Remove(filepath.Dir(mark)), os.WriteFile(filepath.Dir(mark), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	remove("as no refresh will")
	if err := os.Remove(filepath.Dir(mark)); err != nil {
		t.Fatal(err)
	}
	sweep(0, false)

	remove("a later refresh tries again")
	sweep(1, true)
	if left := f.ours(guestPrefix); len(left) != 0 {
		t.Errorf("guests %q", left)
	}
	sweep(0, false)

	remove("a later refresh tries again") // a run whose guest is gone
	sweep(0, true)
	sweep(0, false)
}
