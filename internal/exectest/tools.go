package exectest

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Tools are the system's programs that fixtures run by name. One that a fixture needs and a host may keep
// elsewhere than in /usr/bin and /bin is added here.
var Tools = []string{
	"cat", "chmod", "cp", "cut", "env", "grep", "head", "ln", "ls", "mkdir", "mkfifo", "mv", "readlink",
	"rm", "sed", "sleep", "stat", "sync", "test", "touch", "uname",
}

// system is where most hosts keep Tools.
var system = []string{"/usr/bin", "/bin"}

// Path is a PATH that holds Tools, for a fixture whose environment is otherwise scrubbed: /usr/bin and /bin,
// after the directories where the test's own PATH has the tools those two lack. On NixOS they lack all but
// env, and a shell started with no PATH looks nowhere else. It holds whatever else the host has in /usr/bin and
// /bin, so a test of a program that is missing sets a PATH of its own.
func Path() string { return strings.Join(slices.Concat(elsewhere(), system), ":") }

// elsewhere are the directories of the Tools that system lacks, as the test's PATH has them.
var elsewhere = sync.OnceValue(func() (dirs []string) {
	for _, tool := range Tools {
		if slices.ContainsFunc(system, func(dir string) bool { return executable(filepath.Join(dir, tool)) }) {
			continue
		}
		at, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		// Where the tool really is, as a profile that links it holds much else, git and nix among it, which a
		// fixture's PATH is not to have.
		if real, err := filepath.EvalSymlinks(at); err == nil {
			if real = filepath.Join(filepath.Dir(real), tool); executable(real) {
				at = real
			}
		}
		if dir := filepath.Dir(at); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
})

func executable(path string) bool {
	_, err := exec.LookPath(path)
	return err == nil
}

// toolsLine is the line that has a script find Tools after what its PATH holds, "" on a host where system
// has them all.
func toolsLine() string {
	dirs := elsewhere()
	if len(dirs) == 0 {
		return ""
	}
	return "PATH=${PATH:+$PATH:}'" + strings.ReplaceAll(strings.Join(dirs, ":"), "'", `'\''`) + "'\n"
}
