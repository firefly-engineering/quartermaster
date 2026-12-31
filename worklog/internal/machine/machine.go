// Package machine is the place a run happens (ADR 0033), as the [Machine] interface: Run a
// command to its end, CopyIn a file or directory, WriteFile, CopyOut as capped bytes, and Rex for
// its tabs; plus functions over it, each a command or a small sh script: [MkdirAll], [MkdirIn]
// (under a root an agent can write, no link followed), [Remove], [Rename], [Undo] (of something half made,
// once given up on too), [Replace] (which puts one file in the place of another at once), [Facts] (its state directory and nix system), [Exists], [Look] (what is at each of many paths, links told), [Dirs],
// [RealPath], [LookPath], [Locate] (many programs, and why each that is missing is) and [Take] (CopyOut of a file an agent may be swapping for a link). [Within] bounds what is asked of one that may stop answering. [Servers] is the rex
// server of every machine by its name, each asked within a bound and one found silent asked no more.
//
// [Local] is the worklog's own machine over hosttools and internal/command; [Remote] is one
// reached through `rex -S <host>` and nothing else, whose commands go through files (`rex cp`,
// `rex run --wait`, a pane for each in one tab that stays), as a terminal gives back no bytes. dispatch makes a clone and sandbox
// prepares a run on one, all of it but its locks and the staged copy of the developer's files,
// which stay on the main machine; sandbox's environment of the runs on another machine is written over
// one too. main makes one for each configured machine that is not this one.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package machine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// Machine is a place a run happens. Every path is absolute, and on it but for CopyIn's src. It holds
// what Run cannot express; the rest, as MkdirAll and Remove, are functions over it.
type Machine interface {
	// Run runs c to its end, directly with no shell, and returns its standard output, byte for byte.
	// One that exits non-zero returns a *command.ExitError, with its status and both its outputs; one
	// that writes more than its MaxOutput, command.ErrOutput; one that ctx ended, ctx's error, soon
	// after, with what it started killed too, but for what left its process group. Any other error is a
	// command that never ran, or whose outcome is not known; no program of its name is a
	// command.NotFound.
	Run(ctx context.Context, c Command) ([]byte, error)
	// CopyIn copies src, a file or a directory of the main machine, to dst, with its permissions. A
	// src that is a link is followed; one inside a directory stays a link, to a path of m's: a caller
	// whose links name files of the main machine, as a developer's skills do, copies in a staged copy
	// with none. dst's parent is there already; a file at dst is replaced, and a directory, or a
	// link to one, is ErrDirectory. A link to anything else is replaced itself, never what it names.
	// Nothing is at dst until all of src is.
	CopyIn(ctx context.Context, src, dst string) error
	// WriteFile is CopyIn of a file that holds data, with mode perm.
	WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode) error
	// CopyOut is the file at path, which has at most limit bytes: ErrTooLarge for one with more,
	// ErrNotRegular for anything but a regular file, a link included, and an fs.ErrNotExist for none.
	//
	// A link in place of one of path's directories is followed, so an agent that can write them could
	// have any file read. It is for a file of an agent's only once the caller has checked those
	// directories with MkdirIn, and where what an agent still at work there may swap after, as MkdirIn
	// says, can be borne. Any other is for Take.
	CopyOut(ctx context.Context, path string, limit int) ([]byte, error)
	// Rex is the client of the machine's rex server, for its tabs.
	Rex() rex.Client
}

// Command is one command to run on a machine.
type Command struct {
	// Program is a path, or a name looked up on the PATH the command runs with.
	Program string
	Args    []string
	// Dir is where it runs; "" is wherever the machine starts a command.
	Dir string
	// Env is its whole environment; nil is the machine's own. A name in it is one a shell can export.
	Env []string
	// Stdin is its standard input; nil is an empty one.
	Stdin []byte
	// MaxOutput is the most bytes kept of each of its outputs; 0 is no limit. A command that writes
	// more is drained, not stopped.
	MaxOutput int
}

// ErrNotReachable is a machine whose rex server does not answer: nothing was run there. What was asked
// can be tried again.
var ErrNotReachable = errors.New("not reachable")

// The errors of a copy that is refused: ErrDirectory of one in, the others of one out, ErrLink of Take's.
var (
	ErrDirectory  = errors.New("a directory is there")
	ErrTooLarge   = errors.New("larger than allowed")
	ErrNotRegular = errors.New("not a regular file")
	ErrLink       = errors.New("a symlink")
)

// MkdirScript is the script of the sh that MkdirAll runs, given the path. The mode of mkdir's -m would
// not be the parents'.
const MkdirScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin; umask g-w,o-w; exec mkdir -p -- "$1"`

// MkdirAll makes the directory path on m, and its parents, unless it is there, none of which others
// than its user can write.
func MkdirAll(ctx context.Context, m Machine, path string) error {
	if err := absolute(path); err != nil {
		return err
	}
	_, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", MkdirScript, "sh", path}})
	return command.Failure("making "+path, nil, err)
}

// Remove removes path from m, with everything in it. A path that is not there is no error.
func Remove(ctx context.Context, m Machine, path string) error {
	_, err := m.Run(ctx, Command{Program: "rm", Args: []string{"-rf", "--", path}})
	return command.Failure("removing "+path, nil, err)
}

// What is asked of a machine by a caller that holds a lock meanwhile is bounded (Within), so one that
// stops answering midway is found not to: StepWait bounds a look, a file, a removal or a call of its rex,
// and TransferWait what moves or makes a whole repository.
const (
	StepWait     = 2 * time.Minute
	TransferWait = 10 * time.Minute
)

// Within has do done on the machine called name in no more than wait, but for what it cleans up after, and
// says that a machine it is still waiting for then is not reachable (ErrNotReachable). What ends ctx is
// ctx's own error.
func Within(ctx context.Context, name string, wait time.Duration, do func(context.Context) error) error {
	bounded, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	err := do(bounded)
	if err != nil && bounded.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("machine %s: %w: it did not finish within %s: %w", name, ErrNotReachable, wait, err)
	}
	return err
}

// RenameScript is the script of the sh that Rename runs, given the paths. A mv to a directory that is
// there would move into it.
const RenameScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin
if [ -e "$2" ] || [ -L "$2" ]; then printf '%s is there already\n' "$2" >&2; exit 1; fi
exec mv -- "$1" "$2"`

// Rename moves from, a file or a directory with everything in it, to to on m, in the same file system. It
// is refused when anything is at to.
func Rename(ctx context.Context, m Machine, from, to string) error {
	if err := errors.Join(absolute(from), absolute(to)); err != nil {
		return err
	}
	_, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", RenameScript, "sh", from, to}})
	return command.Failure("moving "+from+" to "+to, nil, err)
}

// ReplaceScript is the script of the sh that Replace runs, given the paths.
const ReplaceScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin
if [ -d "$2" ]; then printf '%s is a directory\n' "$2" >&2; exit 1; fi
exec mv -f -- "$1" "$2"`

// Replace moves the file from to to on m, in the same file system, in the place of what is there: whoever
// opens to finds the one or the other, whole. It is refused when a directory is at to.
func Replace(ctx context.Context, m Machine, from, to string) error {
	if err := errors.Join(absolute(from), absolute(to)); err != nil {
		return err
	}
	_, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", ReplaceScript, "sh", from, to}})
	return command.Failure("moving "+from+" to "+to, nil, err)
}

// Facts are what a machine says of itself.
type Facts struct {
	// State is the directory of its user's state, $XDG_STATE_HOME, else ~/.local/state, as the programs its
	// rex server starts find it. A tab's login shell may set the variable to another, which is not seen here
	// (docs/spec.md, §9.2).
	State string
	// System is its nix system, as aarch64-darwin.
	System string
}

// FactsScript is the script of the sh that FactsOf runs: a line each for two directories, "" for one not
// set, the kernel's name and the processor's.
const FactsScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin
printf '%s\n' "$XDG_STATE_HOME" "$HOME" && uname -s && uname -m`

// FactsOf asks m for its Facts.
func FactsOf(ctx context.Context, m Machine) (Facts, error) {
	out, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", FactsScript, "sh"}})
	if err != nil {
		return Facts{}, command.Failure("asking what it is", nil, err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != 4 {
		return Facts{}, fmt.Errorf("asking what it is: %d answers, want 4", len(lines))
	}
	state, home := lines[0], lines[1]
	if !filepath.IsAbs(state) {
		if !filepath.IsAbs(home) {
			return Facts{}, errors.New("it has no state directory: neither HOME nor XDG_STATE_HOME is set there")
		}
		state = filepath.Join(home, ".local", "state")
	}
	arch := lines[3]
	if arch == "arm64" {
		arch = "aarch64"
	}
	return Facts{State: filepath.Clean(state), System: arch + "-" + strings.ToLower(lines[2])}, nil
}

// undoWait bounds an Undo.
const undoWait = time.Minute

// Undo is Remove of something half made, done even once ctx has ended, but for no longer than a
// machine that answers needs.
func Undo(ctx context.Context, m Machine, path string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoWait)
	defer cancel()
	return Remove(ctx, m, path)
}

// Exists reports whether anything is at path on m, a link to nothing included.
func Exists(ctx context.Context, m Machine, path string) (bool, error) {
	_, err := m.Run(ctx, Command{Program: "test", Args: []string{"-e", path, "-o", "-L", path}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == 1 {
		return false, nil
	}
	err = command.Failure("looking for "+path, nil, err)
	return err == nil, err
}

// Found is what is at a path. Dir, File and Other are of what a link there leads to, and none of them
// is set when nothing is there, or a link that leads to nothing.
type Found struct {
	Link             bool // the path itself is a link
	Dir, File, Other bool // a directory, a regular file, anything else
}

// Exists reports whether anything is at the path, a link to nothing included.
func (f Found) Exists() bool { return f != Found{} }

// Leads reports whether anything is at the path, a link to nothing aside.
func (f Found) Leads() bool { return f.Dir || f.File || f.Other }

// LookScript is the script of the sh that Look runs, given the paths: a line of two letters for each.
// A link that seems to lead to nothing is told from one to what cannot be reached by the nearest
// directory above its target that is there.
const LookScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin
for p; do
	l=-; if [ -L "$p" ]; then l=l; fi
	if [ -d "$p" ]; then k=d; elif [ -f "$p" ]; then k=f; elif [ -e "$p" ]; then k=o; else k=-; fi
	if [ $l$k = l- ]; then
		t=$(readlink "$p"); case $t in (/*) ;; (*) t=${p%/*}/$t ;; esac
		while [ ! -e "$t" ]; do t=${t%/*}; t=${t:-/}; done
		if [ -d "$t" ] && [ ! -x "$t" ]; then printf '%s: permission denied\n' "$t" >&2; exit 1; fi
	fi
	printf '%s\n' "$l$k"
done`

// Look is what is at each of paths on m, in their order, by one command. What m's user cannot reach
// is not there, but for the target of a link, which is an error.
func Look(ctx context.Context, m Machine, paths ...string) ([]Found, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	for _, path := range paths {
		if err := absolute(path); err != nil {
			return nil, err
		}
	}
	out, err := m.Run(ctx, Command{Program: "/bin/sh", Args: append([]string{"-c", LookScript, "sh"}, paths...)})
	if err != nil {
		return nil, command.Failure("looking at "+paths[0], nil, err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(paths) {
		return nil, fmt.Errorf("looking at %s: %d answers for %d paths", paths[0], len(lines), len(paths))
	}
	found := make([]Found, len(paths))
	for i, l := range lines {
		if len(l) != 2 {
			return nil, fmt.Errorf("looking at %s: the answer %q", paths[i], l)
		}
		found[i] = Found{Link: l[0] == 'l', Dir: l[1] == 'd', File: l[1] == 'f', Other: l[1] == 'o'}
	}
	return found, nil
}

// DirsScript is the script of the sh that Dirs runs, given the path. A name may hold a newline, so
// each ends with a NUL.
const DirsScript = `if [ ! -d "$1" ]; then exit 0; fi
if [ ! -r "$1" ] || [ ! -x "$1" ]; then echo "permission denied" >&2; exit 1; fi
for e in "$1"/* "$1"/.[!.]* "$1"/..?*; do
	if [ -d "$e" ] && [ ! -L "$e" ]; then printf '%s\0' "${e##*/}"; fi
done`

// Dirs are the names of the directories in the directory path on m, sorted, the links to one left out;
// none when no directory is there.
func Dirs(ctx context.Context, m Machine, path string) ([]string, error) {
	out, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", DirsScript, "sh", path}})
	if err != nil {
		return nil, command.Failure("listing "+path, nil, err)
	}
	names := strings.Split(string(out), "\x00")
	names = names[:len(names)-1] // each ends with one
	slices.Sort(names)
	return names, nil
}

// MkdirInScript is the script of the sh that MkdirIn runs, given the mode, the root and the names.
const MkdirInScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin; mode=$1 d=$2; shift 2
for n; do
	d=$d/$n
	if [ ! -L "$d" ] && [ ! -e "$d" ]; then mkdir -m "$mode" -- "$d"; fi
	if [ -L "$d" ] || [ ! -d "$d" ]; then printf '%s is not a directory\n' "$d" >&2; exit 1; fi
done`

// MkdirIn makes the directory names[0] in root, a directory on m, the next in that one, and so on,
// each with mode perm unless it is there. It is for a root an agent can write: a link, or anything
// else that is no directory, in the place of one is refused, so what is then written in the last is
// written under root. An agent at work there may still swap one after.
func MkdirIn(ctx context.Context, m Machine, root string, perm fs.FileMode, names ...string) error {
	args := append([]string{"-c", MkdirInScript, "sh", fmt.Sprintf("%o", perm.Perm()), root}, names...)
	_, err := m.Run(ctx, Command{Program: "/bin/sh", Args: args})
	return command.Failure("making "+filepath.Join(append([]string{root}, names...)...), nil, err)
}

// RealPathScript is the script of the sh that RealPath runs, given the path. A link that is not to a directory is
// followed by hand, as few systems have a program for it in common.
var RealPathScript = fmt.Sprintf(`PATH=${PATH:+$PATH:}/usr/bin:/bin; p=$1 n=0
while [ ! -d "$p" ]; do
	if [ ! -L "$p" ]; then
		if [ ! -e "$p" ]; then exit %d; fi
		d=$(cd -P -- "${p%%/*}/" && pwd -P) && printf '%%s\n' "${d%%/}/${p##*/}"; exit
	fi
	n=$((n+1)); if [ $n -gt 40 ]; then echo 'too many links' >&2; exit 1; fi
	t=$(readlink "$p"); case $t in (/*) p=$t ;; (*) p=${p%%/*}/$t ;; esac
done
cd -P -- "$p" && pwd -P`, ExitMissing)

// RealPath is the path of the file or directory path on m with no link in it, an fs.ErrNotExist for none.
func RealPath(ctx context.Context, m Machine, path string) (string, error) {
	if err := absolute(path); err != nil {
		return "", err
	}
	out, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", RealPathScript, "sh", path}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == ExitMissing {
		return "", &fs.PathError{Op: "resolve", Path: path, Err: fs.ErrNotExist}
	}
	return strings.TrimSuffix(string(out), "\n"), command.Failure("resolving "+path, nil, err)
}

// The statuses of a script for a file that is not read: none there, one that is no regular file, and a
// link, in the file's place or its directory's. 68 is exitDirectory.
const (
	ExitMissing    = 66
	ExitNotRegular = 67
	ExitLink       = 69
)

// TakeScript is the script of the sh that Take runs, given the root, the directory in it, the file's
// name, the private directory, the path in that for the file, and how many bytes to write. What it is in
// once it has entered the directory is a directory of the root's, whatever is put in its place after, and
// the hard link is to what is at the name then, a link itself included, where no agent can change which.
var TakeScript = fmt.Sprintf(`PATH=${PATH:+$PATH:}/usr/bin:/bin
cd -P -- "$1" 2>/dev/null && at=$(pwd -P) || exit %[1]d
if [ -L "./$2" ]; then exit %[3]d; fi
cd -P -- "./$2" 2>/dev/null || exit %[1]d
if [ "$(pwd -P)" != "${at%%/}/$2" ] || [ -L "./$3" ]; then exit %[3]d; fi
if [ ! -e "./$3" ]; then exit %[1]d; fi
if [ ! -f "./$3" ]; then exit %[2]d; fi
umask 077
mkdir -p -- "$4" && ln -P -- "./$3" "$5" || exit 1
if [ -L "$5" ]; then s=%[3]d; elif [ ! -f "$5" ]; then s=%[2]d; else head -c "$6" <"$5"; s=$?; fi
rm -f -- "$5"
exit $s`, ExitMissing, ExitNotRegular, ExitLink)

// Take is CopyOut of the file called name in the directory dir of root, for a dir an agent may be at work
// in: no link in the place of either is followed, one swapped in meanwhile included, and one is ErrLink.
// root and what leads to it are not the agent's to write, nor is private, a directory in the same file
// system, made when it is not there.
func Take(ctx context.Context, m Machine, root, dir, name, private string, limit int) ([]byte, error) {
	if err := errors.Join(absolute(root), absolute(private)); err != nil {
		return nil, err
	}
	path := filepath.Join(root, dir, name)
	b, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", TakeScript, "sh", root, dir, name,
		private, filepath.Join(private, "taken-"+rand.Text()), strconv.Itoa(limit + 1)}})
	why := map[int]error{ExitMissing: fs.ErrNotExist, ExitNotRegular: ErrNotRegular, ExitLink: ErrLink}
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && why[exit.Code] != nil {
		return nil, &fs.PathError{Op: "copy", Path: path, Err: why[exit.Code]}
	}
	if err != nil {
		return nil, command.Failure("reading "+path, nil, err)
	}
	if len(b) > limit {
		return nil, &fs.PathError{Op: "copy", Path: path, Err: ErrTooLarge}
	}
	return b, nil
}

// LookPathScript is the script of the sh that LookPath runs, given the program.
var LookPathScript = fmt.Sprintf(lookUpScript, `"$PATH"`, `"$1"`, "")

// LookPath is command.LookPath on m: program itself when it holds a slash, else the first executable
// of that name on the PATH of env, m's own when env is nil. None is a command.NotFound.
func LookPath(ctx context.Context, m Machine, program string, env []string) (string, error) {
	if strings.ContainsRune(program, '/') {
		return program, nil
	}
	out, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", LookPathScript, "sh", program}, Env: env})
	if err != nil {
		return "", command.Failure("looking for "+program, nil, err)
	}
	if len(out) == 0 {
		return "", command.NotFound(program)
	}
	return filepath.Clean(string(out)), nil
}

// Locate looks up programs on m by name on its PATH or by absolute path: the path of each
// that can be executed there, and why each other cannot, in words that complete "<what> ". A
// relative path is none. The error is of a machine that could not be looked at.
func Locate(ctx context.Context, m Machine, programs ...string) (paths, missing map[string]string, err error) {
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
			found[i], errs[i] = LookPath(ctx, m, name, env)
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

// lookUpScript writes the path of the program %[2]s on the PATH %[1]s, then in the directories
// %[3]s, looked up as command.LookPath does.
const lookUpScript = `
	set -f; path=%[1]s; IFS=:
	for dir in $path%[3]s; do
		case $dir in (/*) ;; (*) continue ;; esac
		if [ -f "$dir"/%[2]s ] && [ -x "$dir"/%[2]s ]; then printf '%%s' "$dir"/%[2]s; break; fi
	done`

// Outcome is what Run returns for c, which wrote stdout and stderr, whole or cut anywhere past c's
// bound, and exited with code.
func Outcome(c Command, stdout, stderr []byte, code int) ([]byte, error) {
	over := c.MaxOutput > 0 && len(stdout) > c.MaxOutput
	if c.MaxOutput > 0 {
		stdout, stderr = stdout[:min(len(stdout), c.MaxOutput)], stderr[:min(len(stderr), c.MaxOutput)]
	}
	switch {
	case code != 0:
		return nil, &command.ExitError{Args: c.Args, Code: code, Stdout: stdout, Stderr: stderr}
	case over:
		return nil, command.ErrOutput
	}
	return stdout, nil
}

// Quote is s as one word of a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// absolute refuses a path that is not absolute, which each machine would read from a place of its own.
func absolute(path string) error {
	if !filepath.IsAbs(path) {
		return &fs.PathError{Op: "use", Path: path, Err: errors.New("not an absolute path")}
	}
	return nil
}

// occupied refuses a copy to dst, where a directory is.
func occupied(dst string) error {
	return &fs.PathError{Op: "copy", Path: dst, Err: ErrDirectory}
}
