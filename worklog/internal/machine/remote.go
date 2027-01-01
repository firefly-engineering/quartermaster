package machine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
)

// Remote is the machine whose rex server is host, a host's label, reached through c, the main
// machine's client. temp is a directory of the main machine for what is on its way there or back,
// and lock a file of it that every process of this user names alike for this host, locked while the tab
// commands run in is made.
// leftBehind is told, maybe by several calls at once, of files that could not be removed after a
// command or a write that did its work, which is no error of it; a failed one's error says so itself.
//
// A command goes through files, since a terminal gives back a screen and not the bytes written to it:
//
//  1. `rex cp -r` brings a directory to the home there, with a script, the command and its input;
//  2. `rex run --wait` runs the script, in a pane of its own in the tab named Tab, and keeps the
//     command's outputs, cut at its bound, and its status as files;
//  3. `rex cp -r` brings those back;
//  4. `rex run --wait` removes the directory.
//
// The status is read from its file, so a rex that failed is never taken for the command. The files
// that hold the command, its environment and its input are only the user's to read, and are gone
// once it starts. That rests on `rex cp` keeping their modes, as its reference says it does. A
// command that is given up on has its pane closed.
//
// The tab stays, so a command opens and closes none: its first pane is a shell that does nothing, found
// again by its label, and each command is a pane split off it for as long as it runs. Commands at once
// are panes at once. Whoever finds no such pane makes it, so closing the tab ends the commands in it, as
// failures of the machine, and nothing else. A runner kept in the tab, fed through a spool directory,
// would need no pane per command, but would have to be polled by rex cp, watched, and replaced with each
// version of the worklog. That is why panes were chosen, and not a measurement: the cost per command of
// neither has been measured. By count, a command is six calls of rex, one more than with a tab of its own:
// the look for the pane.
//
// The machine needs sh, env, head, cat, mv, mkdir and rm, and a rex server that offers copies (no
// --no-fs). That server's --max-panes, 64 a window unless set, bounds the commands at once there, of all
// processes together: one less than it, for the pane that stays. One more fails with rex's error.
func Remote(c rex.Client, host, temp, lock string, leftBehind func(error)) Machine {
	return remote{host: host, client: c.On(host), temp: temp, lock: lock, leftBehind: leftBehind, system: systemPath}
}

// Session is the label of the rex session commands run in, made when there is none. A project's tabs
// go to the session labelled with its repo's name, so this is no name a repo can have.
const Session = "quartermaster commands"

// Tab is the label of the tab of Session that commands run in, and of the pane that keeps it open.
const Tab = "quartermaster: internal commands, leave open"

// cleanWait bounds removing a command's directory, which is done even once the caller gave up.
const cleanWait = 30 * time.Second

type remote struct {
	host, temp, lock string
	client           rex.Client
	leftBehind       func(error)
	system           []string // systemPath
}

// Rex implements Machine.
func (r remote) Rex() rex.Client { return r.client }

// The files of a command's directory; the ones in results come back.
const (
	scriptFile  = "run"
	commandFile = "command"
	stdinFile   = "stdin"
	results     = "result"
	stdoutFile  = "stdout"
	stderrFile  = "stderr"
	statusFile  = "status"
	// unstarted holds why the command never ran.
	unstarted = "unstarted"
)

// script runs the command of the directory $1: `take` keeps one output, its first $2 bytes when $2
// is not 0, and drains the rest. File descriptor 3 carries standard error past the first pipe.
// The command gets the PATH the script was given, and not the system's directories the script adds for itself.
const script = `d=$1 max=$2 path=$PATH
` + findPrograms + `
mkdir "$d/result" || exit 1
take() {
	if [ "$max" = 0 ]; then cat; else head -c "$max"; cat >/dev/null; fi
}
{
	{ PATH=$path /bin/sh "$d/command" "$d" "$path" <"$d/stdin" 2>&3 3>&-; echo $? >"$d/status"; } | take >"$d/result/stdout"
} 3>&1 | take >"$d/result/stderr"
mv "$d/status" "$d/result/status"
`

// Run implements Machine.
func (r remote) Run(ctx context.Context, c Command) (out []byte, err error) {
	text, err := commandText(c, r.system)
	if err != nil {
		return nil, err
	}
	stage, err := r.stage()
	if err != nil {
		return nil, err
	}
	var left error // what could not be removed, here or there
	defer func() {
		err = r.cleaned(err, errors.Join(left, os.RemoveAll(stage)))
	}()
	name := ".quartermaster-" + rand.Text()
	dir := filepath.Join(stage, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	for file, data := range map[string][]byte{scriptFile: []byte(script), commandFile: []byte(text), stdinFile: c.Stdin} {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			return nil, err
		}
	}
	pane, err := r.pane(ctx)
	if err != nil {
		return nil, r.failed(ctx, err)
	}
	copied := false
	defer func() {
		// A copy that failed left nothing, but one that was given up on may have arrived.
		if !copied && ctx.Err() == nil {
			return
		}
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanWait)
		defer cancel()
		if e := r.runBeside(clean, &pane, []string{"/bin/sh", "-c", findPrograms + `; rm -rf "$HOME/$1"`, "sh", name}); e != nil {
			left = fmt.Errorf("~/%s is left on %s: %w", name, r.host, e)
		}
	}()
	if err := r.client.Copy(ctx, true, dir, ":"+name); err != nil {
		return nil, r.failed(ctx, err)
	}
	copied = true
	keep := 0
	if c.MaxOutput > 0 {
		keep = c.MaxOutput + 1
	}
	if err := r.runBeside(ctx, &pane, []string{"/bin/sh", "-c", `exec /bin/sh "$HOME/$1/run" "$HOME/$1" "$2"`, "sh", name, strconv.Itoa(keep)}); err != nil {
		return nil, r.failed(ctx, err)
	}
	back := filepath.Join(stage, results)
	if err := r.client.Copy(ctx, true, ":"+name+"/"+results, back); err != nil {
		return nil, r.failed(ctx, err)
	}
	return outcome(c, back)
}

// cleaned is the error of work that came to err and left files behind for the reason left, nil when
// it left none: work that was done has none, and leftBehind is told.
func (r remote) cleaned(err, left error) error {
	if err == nil && left != nil {
		r.leftBehind(left)
		return nil
	}
	return errors.Join(err, left)
}

// failed is err, of rex and never of the command, on r; ctx's own when it ended.
func (r remote) failed(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("machine %s: %w", r.host, err)
}

// outcome is what c came to, by the files of dir.
func outcome(c Command, dir string) ([]byte, error) {
	if why, err := os.ReadFile(filepath.Join(dir, unstarted)); err == nil {
		if strings.TrimSpace(string(why)) == command.NotFound(c.Program).Error() {
			return nil, command.NotFound(c.Program)
		}
		return nil, errors.New(strings.TrimSpace(string(why)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var files [3][]byte
	for i, name := range []string{stdoutFile, stderrFile, statusFile} {
		var err error
		if files[i], err = os.ReadFile(filepath.Join(dir, name)); err != nil {
			return nil, fmt.Errorf("the command's outcome is not known: %w", err)
		}
	}
	stdout, stderr := files[0], files[1]
	code, err := strconv.Atoi(strings.TrimSpace(string(files[2])))
	if err != nil {
		return nil, fmt.Errorf("the command's status is not known: %w", err)
	}
	return Outcome(c, stdout, stderr, code)
}

// commandText is the script that becomes c, given its directory and the script's PATH; system is
// where its program is looked up after that. It first removes itself and the input, both open by then,
// and leaves why it cannot become c in unstarted.
//
// With an environment of its own, the first shell runs a second under an empty one. What a shell
// sets by itself is unset again, but for `_`, which some set as they exec.
func commandText(c Command, system []string) (string, error) {
	if c.Program == "" || strings.HasPrefix(c.Program, "-") {
		return "", fmt.Errorf("%q is not a program", c.Program)
	}
	for _, s := range append(append([]string{c.Program, c.Dir}, c.Args...), c.Env...) {
		if strings.ContainsRune(s, 0) {
			return "", errors.New("a command cannot hold a NUL")
		}
	}
	var b strings.Builder
	if c.Env != nil {
		b.WriteString("[ -n \"$3\" ] || exec /usr/bin/env -i /bin/sh \"$0\" \"$1\" \"$2\" bare\nPATH=$2\n")
	}
	path := `"$PATH"`
	if c.Env != nil {
		path = Quote(command.PathOf(c.Env))
	}
	b.WriteString("(" + findPrograms + "; rm -f \"$0\" \"$1/stdin\")\n")
	b.WriteString("fail() { printf '%s\\n' \"$2\" >\"$1/result/unstarted\"; exit 127; }\n")
	if c.Dir != "" {
		dir := Quote(c.Dir)
		if strings.HasPrefix(c.Dir, "-") {
			dir = Quote("./" + c.Dir)
		}
		fmt.Fprintf(&b, "cd %s 2>/dev/null || fail \"$1\" %s\n", dir, Quote("no directory "+c.Dir+" to run in"))
	}
	// Before the environment is set, whose names could be the shell's own variables.
	if strings.Contains(c.Program, "/") {
		fmt.Fprintf(&b, "{ [ -f %[1]s ] && [ -x %[1]s ]; } || fail \"$1\" %[2]s\nset -- \"$1\" %[1]s\n", Quote(c.Program), Quote("no program "+c.Program))
	} else {
		fmt.Fprintf(&b, "set -- \"$1\" \"$(%s\n)\"\n[ -n \"$2\" ] || fail \"$1\" %s\n",
			fmt.Sprintf(lookUpScript, path, Quote(c.Program), " "+strings.Join(system, " ")), Quote(command.NotFound(c.Program).Error()))
	}
	if c.Env != nil {
		b.WriteString("unset PATH PWD OLDPWD SHLVL\n")
		for _, kv := range c.Env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || !shellName(k) {
				return "", fmt.Errorf("%q is not a name a shell can export", k)
			}
			fmt.Fprintf(&b, "export %s=%s\n", k, Quote(v))
		}
	}
	b.WriteString("exec \"$2\"")
	for _, a := range c.Args {
		b.WriteString(" " + Quote(a))
	}
	b.WriteString("\n")
	return b.String(), nil
}

// shellName reports whether s is a name a POSIX shell can export, and none that bash keeps read-only.
func shellName(s string) bool {
	if slices.Contains([]string{"UID", "EUID", "PPID"}, s) {
		return false
	}
	for i, r := range s {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return s != ""
}

// AnswerWait bounds asking a machine whether it answers, as the first call of a command does, and the few
// quick calls that make the tab commands run in.
const AnswerWait = 10 * time.Second

// runBeside runs argv beside the pane at pane, and beside the one there is now, then put there, when that
// one was closed since it was found: argv has not run then. A rex that made no pane does not say why, so
// the pane is looked for again, and the failure stands when it is still there.
func (r remote) runBeside(ctx context.Context, pane *string, argv []string) error {
	err := r.client.RunWait(ctx, *pane, argv)
	if !errors.Is(err, rex.ErrNoPane) {
		return err
	}
	now, lookErr := r.pane(ctx)
	if lookErr != nil {
		// Not wrapped: as ErrNotReachable it would say that nothing ran, which a rex cut off does not show.
		return fmt.Errorf("%w; and looking for the tab again: %v", err, lookErr)
	}
	if now == *pane {
		return err
	}
	*pane = now
	return r.client.RunWait(ctx, now, argv)
}

// pane is the pane that keeps the tab named Tab open, made with its tab, and its session, when there is
// none. It is made under the lock, so commands at once, of any process here, make one.
func (r remote) pane(ctx context.Context) (string, error) {
	if pane, _, err := r.find(ctx); err != nil || pane != "" {
		return pane, err
	}
	release, err := filelock.Lock(ctx, r.lock)
	if err != nil {
		return "", err
	}
	defer release()
	pane, session, err := r.find(ctx)
	if err != nil || pane != "" {
		return pane, err
	}
	// Bounded, as others wait for the lock, but not given up on with ctx: a tab made and not yet
	// labelled is one that nobody finds again.
	making, cancel := context.WithTimeout(context.WithoutCancel(ctx), AnswerWait)
	defer cancel()
	if session == "" {
		p, err := r.client.WorkspaceCreate(making, "", Session)
		if err != nil {
			return "", unanswered(err)
		}
		pane, err = p.ID, r.client.TabRename(making, p.Tab, Tab)
		if err != nil {
			return "", r.unmade(ctx, pane, err)
		}
	} else if pane, err = r.client.TabCreate(making, session, "", Tab); err != nil {
		return "", unanswered(err)
	}
	// Last, as it is what the others find it by.
	if err := r.client.PaneRename(making, pane, Tab); err != nil {
		return "", r.unmade(ctx, pane, err)
	}
	return pane, nil
}

// unanswered is err, of a call before anything was run, as ErrNotReachable unless rex answered with it.
func unanswered(err error) error {
	if rex.Answered(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrNotReachable, err)
}

// unmade is err, for which pane or its tab could not be labelled, as unanswered has it, once pane is
// closed: nobody would find it again.
func (r remote) unmade(ctx context.Context, pane string, err error) error {
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), AnswerWait)
	defer cancel()
	return errors.Join(unanswered(err), r.client.PaneClose(closing, pane))
}

// find is the pane labelled Tab in a session named Session, and that session, or the first such session
// when none has the pane; "" for each there is none of.
func (r remote) find(ctx context.Context) (pane, session string, err error) {
	asking, cancel := context.WithTimeout(ctx, AnswerWait)
	defer cancel()
	all, err := r.client.WorkspaceList(asking)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrNotReachable, err)
	}
	for _, w := range all {
		if w.Label != Session {
			continue
		}
		pane, err := r.client.PaneLabelled(asking, w.ID, Tab)
		if rex.Code(err) == rex.PaneNotFound {
			continue // closed since it was listed
		}
		if err != nil {
			return "", "", unanswered(err)
		}
		if pane != "" {
			return pane, w.ID, nil
		}
		if session == "" {
			session = w.ID
		}
	}
	return "", session, nil
}

// stage is a new directory on the main machine, which the caller removes.
func (r remote) stage() (string, error) {
	if r.temp == "" {
		return "", errors.New("no temporary directory for what goes to another machine")
	}
	return os.MkdirTemp(r.temp, "qm-machine-*")
}

// exitDirectory is the status of makeWayScript for a directory that is there.
const exitDirectory = 68

// makeWayScript readies $1 for a copy: rex cp would put it in a directory that is there, or merge the
// two, and call it done, and would write through a link.
var makeWayScript = fmt.Sprintf(findPrograms+`
if [ -d "$1" ]; then exit %d; fi
if [ -L "$1" ]; then exec rm -f -- "$1"; fi`, exitDirectory)

// CopyIn implements Machine.
func (r remote) CopyIn(ctx context.Context, src, dst string) error {
	if err := errors.Join(absolute(src), absolute(dst)); err != nil {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	_, err = r.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", makeWayScript, "sh", dst}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == exitDirectory {
		return occupied(dst)
	}
	if err != nil {
		return command.Failure("making way for "+dst, nil, err)
	}
	if err := r.client.Copy(ctx, fi.IsDir(), src, ":"+dst); err != nil {
		return r.failed(ctx, err)
	}
	return nil
}

// WriteFile implements Machine.
func (r remote) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode) (err error) {
	stage, err := r.stage()
	if err != nil {
		return err
	}
	defer func() { err = r.cleaned(err, os.RemoveAll(stage)) }()
	file := filepath.Join(stage, "file")
	if err := ReplaceFile(file, data, perm); err != nil {
		return err
	}
	return r.CopyIn(ctx, file, path)
}

// readScript writes the first $2 bytes of the file $1. rex cp has no bound of its own.
var readScript = fmt.Sprintf(findPrograms+`
if [ -L "$1" ]; then exit %[2]d; fi
if [ ! -e "$1" ]; then exit %[1]d; fi
if [ ! -f "$1" ]; then exit %[2]d; fi
exec head -c "$2" <"$1"`, ExitMissing, ExitNotRegular)

// CopyOut implements Machine, by a command that reads no more of the file than shows it is too large.
//
// shortcut: a link put in the file's place between its check and its read is followed; the
// interface keeps what an agent can write out of here.
func (r remote) CopyOut(ctx context.Context, path string, limit int) ([]byte, error) {
	if err := absolute(path); err != nil {
		return nil, err
	}
	refused := func(err error) error { return &fs.PathError{Op: "copy", Path: path, Err: err} }
	b, err := r.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", readScript, "sh", path, strconv.Itoa(limit + 1)}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		switch exit.Code {
		case ExitMissing:
			return nil, refused(fs.ErrNotExist)
		case ExitNotRegular:
			return nil, refused(ErrNotRegular)
		}
		return nil, refused(errors.New(exit.Message()))
	}
	if err := command.Failure("reading "+path, nil, err); err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, refused(ErrTooLarge)
	}
	return b, nil
}
