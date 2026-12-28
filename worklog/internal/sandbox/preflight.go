package sandbox

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// Preflight is what a sandboxed launch of harness lacks on env's PATH, one line each, none when
// it lacks nothing: the harness's program, nix, command, the environment's playpen, and the program of each minter of its account. A program that is a `#!` script
// is a warning, not a failure: a wrapper launches when what it runs lies under the harness's
// sandbox_toolchain, which the script is not read to find out. It only reads files: nothing is
// started, minted or fetched.
func Preflight(cfg config.Config, command string, env []string, harness string) (failures, warnings []string) {
	h := cfg.Harness[harness]
	need := func(what, name string) (string, bool) {
		path, err := resolve(name, env)
		if err != nil {
			failures = append(failures, fmt.Sprintf("harness %s: %s %v", harness, what, err))
			return "", false
		}
		return path, true
	}
	if exe, ok := need("program", h.SandboxProgram()); ok {
		switch script, err := isScript(exe); {
		case err != nil:
			failures = append(failures, fmt.Sprintf("harness %s: program %s cannot be read: %v", harness, exe, err))
		case script:
			warnings = append(warnings, fmt.Sprintf("harness %s: program %s is a script: what it runs must lie under the harness's sandbox_toolchain, or the launch is refused", harness, exe))
		}
	}
	need("tool", "nix")
	need("playpen.command", command)
	account := cfg.Account[h.AccountName()]
	for _, m := range []struct {
		what string
		argv []string
	}{{"model_minter", account.ModelMinter}, {"github_minter", account.GitHubMinter}} {
		if len(m.argv) > 0 {
			need(m.what, m.argv[0])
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

// isScript reports whether the file at path, symlinks followed, starts with `#!`.
func isScript(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	var head [2]byte
	switch _, err := io.ReadFull(f, head[:]); {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return false, nil
	case err != nil:
		return false, err
	}
	return string(head[:]) == "#!", nil
}
