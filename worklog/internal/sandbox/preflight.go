package sandbox

import (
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
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Preflight is what a sandboxed launch of harness lacks on env's PATH, one line each, none when
// it lacks nothing: the harness's program, nix, command, the environment's playpen, and the program of each minter of its account. A program that is a `#!` script
// is a warning, not a failure: a wrapper launches when what it runs lies under the harness's
// sandbox_toolchain, which the script is not read to find out. It only reads files: nothing is
// started, minted or fetched.
func Preflight(cfg config.Config, command string, env []string, harness string) (failures, warnings []string) {
	return lacks(cfg, command, harness, programsHere(env), programsHere(env))
}

// programs are those of a machine: find is the path of one by its name, or path, with an error that
// completes "<what> ", and script reports whether the one at a path is a `#!` script.
type programs struct {
	find   func(name string) (string, error)
	script func(path string) (bool, error)
}

// programsHere are this machine's, on env's PATH.
func programsHere(env []string) programs {
	return programs{func(name string) (string, error) { return resolve(name, env) }, isScript}
}

// programsOn are those of m, another machine, called one of names, which are looked up now. Its script asks
// m, once for each path, for as long as ctx lasts.
func programsOn(ctx context.Context, m machine.Machine, names []string) (programs, error) {
	paths, missing, err := Locate(ctx, m, names...)
	if err != nil {
		return programs{}, err
	}
	type answer struct {
		script bool
		err    error
	}
	asked := map[string]answer{}
	return programs{
		find: func(name string) (string, error) {
			if why := missing[name]; why != "" {
				return "", errors.New(why)
			}
			return paths[name], nil
		},
		script: func(path string) (bool, error) {
			a, ok := asked[path]
			if !ok {
				head, err := m.Run(ctx, machine.Command{Program: "head", Args: []string{"-c", strconv.Itoa(len(shebang)), path}})
				a = answer{string(head) == shebang, command.Failure("head", nil, err)}
				asked[path] = a
			}
			return a.script, a.err
		},
	}, nil
}

// Locate looks up programs on m, another machine, by name on its PATH or by absolute path: the path of each
// that can be executed there, and why each other cannot, in words that complete "<what> ". As here
// (resolve), a relative path is none. The error is of a machine that could not be looked at.
func Locate(ctx context.Context, m machine.Machine, programs ...string) (paths, missing map[string]string, err error) {
	paths, missing = map[string]string{}, map[string]string{}
	programs = slices.Compact(slices.Sorted(slices.Values(programs)))
	found, errs := make([]string, len(programs)), make([]error, len(programs))
	var wg sync.WaitGroup
	for i, p := range programs {
		name, env, why := p, []string(nil), " not found on PATH there"
		if strings.ContainsRune(p, '/') {
			if !filepath.IsAbs(p) {
				missing[p] = p + " is not an absolute path"
				continue
			}
			// Looked up in its own directory, which finds only what can be executed.
			name, env, why = filepath.Base(p), []string{"PATH=" + filepath.Dir(p)}, " is not an executable file there"
		}
		missing[p] = p + why // until it is found
		wg.Go(func() {
			found[i], errs[i] = machine.LookPath(ctx, m, name, env)
			if errors.Is(errs[i], command.NotFound(name)) {
				errs[i] = nil
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	for i, p := range programs {
		if found[i] != "" {
			paths[p] = found[i]
			delete(missing, p)
		}
	}
	return paths, missing, nil
}

// lacks is Preflight with the launch's programs looked for in launch, and the minters', which run on this
// machine whatever the run's is, in here.
func lacks(cfg config.Config, command, harness string, launch, here programs) (failures, warnings []string) {
	h := cfg.Harness[harness]
	need := func(on programs, what, name string) (string, bool) {
		path, err := on.find(name)
		if err != nil {
			failures = append(failures, fmt.Sprintf("harness %s: %s %v", harness, what, err))
			return "", false
		}
		return path, true
	}
	if exe, ok := need(launch, "program", h.SandboxProgram()); ok {
		switch script, err := launch.script(exe); {
		case err != nil:
			failures = append(failures, fmt.Sprintf("harness %s: program %s cannot be read: %v", harness, exe, err))
		case script:
			warnings = append(warnings, fmt.Sprintf("harness %s: program %s is a script: what it runs must lie under the harness's sandbox_toolchain, or the launch is refused", harness, exe))
		}
	}
	need(launch, "tool", "nix")
	need(launch, "playpen.command", command)
	account := cfg.Account[h.AccountName()]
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

// shebang is what a script starts with.
const shebang = "#!"

// isScript reports whether the file at path, symlinks followed, starts with shebang.
func isScript(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	var head [len(shebang)]byte
	switch _, err := io.ReadFull(f, head[:]); {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return false, nil
	case err != nil:
		return false, err
	}
	return string(head[:]) == shebang, nil
}
