package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// programs are those of a machine: find is the path of one by its name, or path, with an error that
// completes "<what> ", head how the file at a path starts (scriptHead), real a path with no link in it, and
// needs what the one at a path needs of the nix store.
type programs struct {
	find  func(name string) (string, error)
	head  func(path string) ([]byte, error)
	real  func(path string) (string, error)
	needs func(path string) (storeNeed, error)
}

// programsHere are this machine's, on its PATH, for b's launches.
func (b boundary) programsHere(ctx context.Context) programs {
	find := func(name string) (string, error) { return resolve(name, b.p.Host.Env) }
	return programs{find, headOf, b.realPath(ctx), once(b.needsBy(ctx, find))}
}

// programsOn are those of b's machine, another than this one, called one of names, which are looked up now. What a
// path is asked for is asked once, for as long as ctx lasts.
func (b boundary) programsOn(ctx context.Context, names []string) (programs, error) {
	m := b.p.Machine
	paths, missing, err := machine.Locate(ctx, m, names...)
	if err != nil {
		return programs{}, err
	}
	find := func(name string) (string, error) {
		if why := missing[name]; why != "" {
			return "", errors.New(why)
		}
		return paths[name], nil
	}
	head := func(path string) ([]byte, error) {
		b, err := m.Run(ctx, machine.Command{Program: "head", Args: []string{"-c", strconv.Itoa(scriptHead), path}})
		return b, command.Failure("head", nil, err)
	}
	return programs{find, once(head), once(b.realPath(ctx)), once(b.needsBy(ctx, find))}, nil
}

// realPath is machine.RealPath on b's machine.
func (b boundary) realPath(ctx context.Context) func(string) (string, error) {
	return func(path string) (string, error) { return machine.RealPath(ctx, b.p.machine(), path) }
}

// needsBy is b's Playpen.storeNeeds, with the nix that find finds.
func (b boundary) needsBy(ctx context.Context, find func(string) (string, error)) func(string) (storeNeed, error) {
	p := b.p
	if p.Nix == "" {
		p.Nix, _ = find("nix") // one that is missing is a failure of its own
	}
	return p.storeNeeds(ctx, b.noNix())
}

// once is f, asked once for each path.
func once[T any](f func(string) (T, error)) func(string) (T, error) {
	type answer struct {
		value T
		err   error
	}
	asked := map[string]answer{}
	return func(path string) (T, error) {
		a, ok := asked[path]
		if !ok {
			a.value, a.err = f(path)
			asked[path] = a
		}
		return a.value, a.err
	}
}

// lacks is what a sandboxed launch of harness lacks, one line each, none when it lacks nothing: the harness's program,
// the interpreter of any generated launch script (unresolved or with an unknown nix store closure, on any machine),
// nix, command, the environment's playpen, and the program of each minter of its account. It is of a launch on the machine
// called on, "" for this one, with its programs looked for in launch, and the minters', which run on this
// machine whatever the run's is, in here. Nothing is started but nix, asked what a store path needs, and nothing is minted or fetched.
//
// A harness program that is a script is a warning, as what it runs must be granted too and is not all known, unless it is in the
// nix store, whose closure is. On another machine it is a failure when it runs what neither the launch nor the system is known to
// grant; here it stays a warning, as a devshell's closure may hold that, which only a launch knows.
func lacks(cfg config.Config, command, on, harness string, launch, here programs) (failures, warnings []string) {
	program, toolchain := cfg.Sandboxed(on, harness)
	key := "the harness's sandbox_toolchain"
	if on != "" {
		key += " for machine " + on
	}
	fail := func(format string, args ...any) {
		failures = append(failures, "harness "+harness+": "+fmt.Sprintf(format, args...))
	}
	warn := func(format string, args ...any) {
		warnings = append(warnings, "harness "+harness+": "+fmt.Sprintf(format, args...))
	}
	storeMend := func(unknown error) string {
		if errors.Is(unknown, errNoNix) {
			if name := cmp.Or(on, cfg.MainMachine()); name != "" {
				return "add nix to the capabilities of machine " + name
			}
		}
		if on != "" {
			return "have the nix store of machine " + on + " answer"
		}
		return "have the nix store answer"
	}
	need := func(in programs, what, name string) (string, bool) {
		path, err := in.find(name)
		if err != nil {
			fail("%s %v", what, err)
			return "", false
		}
		return path, true
	}
	granted := slices.Clone(toolchain)
	exe, hasExe := need(launch, "program", program)
	if hasExe {
		granted = append([]string{exe}, granted...)
	}
	var its storeNeed
	for i, path := range slices.Clone(granted) {
		n, err := launch.needs(path)
		if err != nil {
			fail("what %s needs of the nix store cannot be asked: %v", path, err)
			continue
		}
		if n.unknown != nil {
			warn("what %s needs of the nix store is not known, and must lie under %s, or the launch is refused: %v", path, key, n.unknown)
		}
		if granted = append(granted, n.paths...); n.real != "" {
			granted = append(granted, n.real) // playpen follows the links of what it grants
		}
		if hasExe && i == 0 {
			its = n
		}
	}
	for _, s := range playpenScripts(cfg.Harness[harness].Kind) {
		interp, ok := need(launch, s.name+"'s interpreter", s.interpreter)
		if !ok {
			continue
		}
		n, err := launch.needs(interp)
		if err != nil {
			fail("what %s's interpreter %s needs of the nix store cannot be asked: %v", s.name, interp, err)
			continue
		}
		grants, complete := scriptGrants(n)
		granted = append(granted, grants...)
		if !complete {
			if n.unknown != nil {
				fail("%s's interpreter %s (%s) is in the nix store, whose closure is not known (%v): %s",
					s.name, interp, n.real, n.unknown, storeMend(n.unknown))
			} else {
				fail("%s's interpreter %s does not resolve", s.name, interp)
			}
		}
	}
	if hasExe {
		head, err := launch.head(exe)
		runs := scriptRuns(head)
		ungranted := slices.DeleteFunc(slices.Clone(runs), func(path string) bool {
			if under(path, slices.Concat(granted, systemDirs)) {
				return true
			}
			real, err := launch.real(path) // by the links that lead to it
			return err != nil && !errors.Is(err, fs.ErrNotExist) || under(real, granted)
		})
		switch {
		case err != nil:
			fail("program %s cannot be read: %v", exe, err)
		case !strings.HasPrefix(string(head), shebang):
		case len(ungranted) > 0 && on != "":
			for _, path := range ungranted {
				if its.unknown != nil && strings.HasPrefix(path, storeDir) { // its closure is likely to hold it
					fail("program %s is a script that runs %s, which is not granted, as what the program needs of the nix store is not known (%v): %s, or name the path in %s",
						exe, path, its.unknown, storeMend(its.unknown), key)
					continue
				}
				fail("program %s is a script that runs %s, which the launch does not grant: name it in %s", exe, path, key)
			}
		case !its.inStore() || its.unknown != nil || len(ungranted) > 0:
			warn("program %s is a script: what it runs must lie under %s, or the launch is refused", exe, key)
		}
	}
	need(launch, "tool", "nix")
	playpen := "playpen.command"
	if cfg.Elsewhere(on) && cfg.Machine[on].PlaypenCommand != "" {
		playpen = "machine." + on + ".playpen_command"
	}
	need(launch, playpen, command)
	account := cfg.Account[cfg.Harness[harness].AccountName()]
	for _, m := range []struct {
		what string
		argv []string
	}{{"model_minter", account.ModelMinter}, {"github_minter", account.GitHubMinter}} {
		if len(m.argv) > 0 {
			need(here, m.what, m.argv[0])
		}
	}
	return failures, warnings
}

// Absent is why the program name is not one that env runs, as Preflight says it; "" when it is.
func Absent(name string, env []string) string {
	if _, err := resolve(name, env); err != nil {
		return err.Error()
	}
	return ""
}

// resolve is the executable name names: itself when it is an absolute path to one, else the
// first of that name on env's PATH (lookPath). Its error completes "<what> ".
func resolve(name string, env []string) (string, error) {
	if !strings.ContainsRune(name, '/') {
		if path, err := lookPath(name, env); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("%s not found on PATH (%d entries)", name, len(filepath.SplitList(command.PathOf(env))))
	}
	if !filepath.IsAbs(name) {
		return "", fmt.Errorf("%s is not an absolute path", name)
	}
	fi, err := os.Stat(name) // follows a symlink
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%s does not exist", name)
	case err != nil:
		return "", fmt.Errorf("%s: %w", name, err)
	case fi.IsDir() || fi.Mode()&0o111 == 0:
		return "", fmt.Errorf("%s is not an executable file", name)
	}
	return name, nil
}

// headOf is how the file at path, symlinks followed, starts: its first scriptHead bytes at most.
func headOf(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, scriptHead))
}
