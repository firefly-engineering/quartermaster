// Package exectest writes the fake executables tests run (shell scripts standing in for gh, jj,
// git, rex and the like), finds the system's programs those scripts name wherever the host keeps them
// (see Tools), and builds the scrubbed environment real git and jj children run with.
//
// /usr/bin and /bin hold only env and sh on NixOS, and a fixture that assumes more passes everywhere else but
// in `just test-bare`, which CI runs. So a fixture:
//   - names a tool bare, cat and never /bin/cat, and adds one it is the first to use to Tools;
//   - writes a fake that is a script with WriteScript, which has it find Tools whatever its PATH;
//   - scrubs the PATH of anything else that runs Tools to Path(), and not to /usr/bin:/bin.
//
// Writing a file and then exec'ing it races with every other goroutine that forks: the child
// inherits the write descriptor until its exec closes it, so the kernel refuses to exec the file
// ("text file busy", ETXTBSY; golang/go#22315). Tests run in parallel, so every fake goes through
// WriteExecutable, which holds syscall.ForkLock for reading across the write: no fork can start
// while the descriptor is open.
package exectest

import (
	"os"
	"syscall"
)

// WriteExecutable writes content to path with mode 0o755, less the umask, while no other goroutine is forking.
func WriteExecutable(path string, content []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, content, 0o755)
}

// WriteScript writes "#!/bin/sh\n" followed by body to path as an executable. On a host that keeps Tools
// elsewhere than /usr/bin and /bin, body finds them after what the PATH it is given holds.
func WriteScript(path, body string) error {
	return WriteExecutable(path, []byte("#!/bin/sh\n"+toolsLine()+body))
}
