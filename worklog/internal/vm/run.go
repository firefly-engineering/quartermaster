package vm

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	remote "github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// What a run's guest has beside the project's clone, all under its user's home. runDir is only that
// user's to read, and holds what each launch writes anew: the wrapper that the tab's command line names,
// the token file it reads and deletes, the process it became, and the run's identity. readOnly holds the copies of what the
// agent may only read. forkRef, in the clone, is the commit the run started from.
const (
	runDir   = "run"
	wrapper  = runDir + "/launch"
	tokens   = runDir + "/tokens"
	pid      = runDir + "/pid"
	jjFile   = runDir + "/jj.toml"
	gitFile  = runDir + "/gitconfig"
	bundled  = runDir + "/in.bundle"
	readOnly = "read-only"
	forkRef  = "refs/quartermaster/fork"
)

// Prepare implements environment.Environment: r's agent is to run in the guest of its checkout, a new one
// cloned from the project's template, or the one an earlier agent worked in, started again when it was
// found stopped. The launch line is an ssh to the guest that runs the wrapper there, and holds no token.
//
// A new guest that cannot be made ready is deleted. One that was there is left as it is: it holds the
// run's only copy of the work.
//
// Rest and Sweep leave the guest alone from here until the agent has started and is claimed, or is given up on (startLock). Another
// launch waits until then, and is refused when the one it waited for left an agent there.
func (v VM) Prepare(ctx context.Context, r environment.Run) (_ environment.Launch, err error) {
	var none environment.Launch
	h := v.cfg.Harness[r.Harness]
	switch {
	case r.Review:
		return none, errors.New("a reviewer runs in a playpen, never in a guest")
	case !v.cfg.BoxableIn(config.KindVM, r.Harness):
		return none, fmt.Errorf("harness %s cannot run in a vm: only one of kind claude whose account has both minters can", r.Harness)
	case r.Shared:
		return none, errors.New(v.Allows().NoSharedStore)
	}
	release, err := v.tryLock(startLock(r.Checkout))
	waited := errors.Is(err, filelock.ErrHeld)
	if waited {
		release, err = v.lock(ctx, startLock(r.Checkout))
	}
	if err != nil {
		return none, fmt.Errorf("waiting for another agent to start in the run's guest: %w", err)
	}
	release = sync.OnceFunc(release)
	givenUp := false
	defer func() {
		if err != nil {
			release()
		}
	}()
	if waited {
		if err := v.vacant(ctx, r.Checkout); err != nil {
			return none, err
		}
	}
	name, err := v.guestOf(ctx, r.Checkout)
	if err != nil {
		return none, err
	}
	var warnings []string
	switch {
	case name != "" && r.Past == environment.PastNone:
		// A worklog killed before it claimed the run left it (StartGuest).
		if warnings, err = v.StopGuest(ctx, r.Repo, r.Name); err != nil {
			return none, fmt.Errorf("the guest an earlier dispatch left: %w", err)
		}
		name = ""
	case name == "" && r.Past == environment.PastNeeded:
		return none, fmt.Errorf("%w: dispatch it `fresh` to start over", errNoGuest)
	case name == "" && r.Past == environment.PastKept:
		warnings = append(warnings, "the run had no guest any more: its agent starts over in a new one, from the commit its checkout on the host is at")
	}
	if err := v.ReadyFor(ctx, r.Checkout, r.Harness); err != nil {
		return none, err
	}
	// Before a guest is made for nothing.
	secret, err := v.mint(ctx, h.AccountName(), r.Repo)
	if err != nil {
		return none, err
	}
	var g Guest
	undo := func(ctx context.Context) error {
		givenUp = true
		marked := v.markDisposable(guestRun(r.Repo, r.Name)) // for a sweep, when it cannot be deleted now
		_, err := v.StopGuest(context.WithoutCancel(ctx), r.Repo, r.Name)
		if err != nil {
			err = errors.Join(err, marked)
		}
		return err
	}
	made := name == ""
	if made {
		if g, err = v.StartGuest(ctx, r.Repo, r.Name); err != nil {
			return none, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, undo(ctx))
			}
		}()
	} else if g, err = v.reach(ctx, r.Checkout, v.at.Bounds.Boot); err != nil {
		return none, err
	}
	if err := v.give(ctx, g, r, made); err != nil {
		return none, fmt.Errorf("the files of the run's guest: %w", err)
	}
	if made {
		if err := v.populate(ctx, g, r); err != nil {
			return none, fmt.Errorf("the checkout in the run's guest: %w", err)
		}
	}
	line := environment.Launch{Dir: r.Path, Fresh: made, Warnings: warnings, UnseenHint: unseenHint, Started: sync.OnceValue(func() (warnings []string) {
		defer release()
		if givenUp {
			return nil
		}
		// The run is claimed, and its agent is given work next. With a mark that stays, only a record keeps
		// the guest from a sweep.
		if err := removeFile(v.disposableMark(guestRun(r.Repo, r.Name))); err != nil {
			return []string{fmt.Sprintf("the run's guest %s is still marked disposable: %v; remove that file by hand, or a refresh deletes the guest, with the work in it, once no record names the run's checkout", g.Name, err)}
		}
		return nil
	})}
	for i, dir := range r.ReadOnly {
		to := fmt.Sprintf("%s/%d-%s", readOnly, i, label(filepath.Base(dir)))
		if err := v.copyOf(ctx, g, dir, to); err != nil {
			return none, fmt.Errorf("the copy of %s in the run's guest: %w", dir, err)
		}
		line.ReadOnly = append(line.ReadOnly, "~/"+to)
	}
	// Before line.Renew so no credentials lie in the guest while the devshell and harness run.
	line.HarnessVersion = v.guestHarnessVersion(ctx, g, r.Harness)
	// Last, so that it is there no longer than it must.
	line.Renew = func(ctx context.Context) error {
		_, err := v.in(ctx, g, v.at.Bounds.Ask, secret, 0, "umask 077 && rm -f "+tokens+" && cat >"+tokens)
		return err
	}
	if err := line.Renew(ctx); err != nil {
		return none, fmt.Errorf("the credentials of the run's guest: %w", err)
	}
	if made {
		line.Undo = undo
	}
	if !made {
		// What was there stays, but for the credentials of an agent that did not take them.
		line.Undo = func(ctx context.Context) error {
			_, err := v.in(context.WithoutCancel(ctx), g, v.at.Bounds.Ask, nil, 0, "rm -f "+tokens)
			return err
		}
	}
	line.SetAside = func(ctx context.Context) (func(context.Context) error, error) { return v.setAside(ctx, g) }
	last := len(g.SSH) - 1
	line.Argv = slices.Concat(g.SSH[:last], []string{"-t", g.SSH[last], wrapper})
	return line, nil
}

// guestHarnessVersion reads the version of harness inside the booted guest g's devshell.
// Returns "" when unknown or unreadable; never fails a launch.
func (v VM) guestHarnessVersion(ctx context.Context, g Guest, harness string) string {
	h := v.cfg.Harness[harness]
	args, ok := environment.VersionArgs(h.Kind)
	if !ok {
		return ""
	}
	var cmd strings.Builder
	cmd.WriteString(`cd "$HOME/` + project + `" && ` + inDevshell + remote.Quote(h.SandboxName()))
	for _, a := range args {
		cmd.WriteString(" " + remote.Quote(a))
	}
	out, err := v.in(ctx, g, v.at.Bounds.Ask, nil, 4096, cmd.String())
	if err != nil {
		return ""
	}
	ver, err := environment.ParseVersion(h.Kind, string(out))
	if err != nil {
		return ""
	}
	return ver.String()
}

// unseenHint is environment.Launch.UnseenHint: rex sees an agent behind an ssh by its status alone.
const unseenHint = "the guest's harness may report no status (OSC 7501), without which rex does not see it: if so, give the guest a newer one"

// setAside renames the report in g's checkout, if there is one, to a name nothing reads. restore, which is
// never nil, puts it back where none is, as after an ssh that broke once it had renamed it.
func (v VM) setAside(ctx context.Context, g Guest) (restore func(context.Context) error, err error) {
	report, aside := project+"/"+publish.ReportFile, project+"/"+publish.ReportFile+".sent-back"
	run := func(ctx context.Context, line string) error {
		_, err := v.in(ctx, g, v.at.Bounds.Ask, nil, 0, line)
		return err
	}
	return func(ctx context.Context) error {
		return run(ctx, "[ -e "+report+" ] || [ ! -e "+aside+" ] || mv "+aside+" "+report)
	}, run(ctx, "rm -rf "+aside+" && if [ -e "+report+" ]; then mv "+report+" "+aside+"; fi")
}

// wrap is the wrapper that starts program in a guest with args, then the arguments it is given itself:
// it takes the tokens out of their file, which it deletes, into the harness's environment, and enters
// the project's devshell. The devshell is the profile that Prepare entered at the run's fork point, so
// nothing a worker did to its flake keeps a later agent from starting. gitConfig says there is one.
func wrap(program string, args []string, gitConfig bool) []byte {
	var b strings.Builder
	b.WriteString(`#!/bin/sh
# Written by the worklog at each launch of an agent in this guest.
set -eu
tokens="$HOME/` + tokens + `"
if [ ! -f "$tokens" ]; then
	echo "the credentials of this launch were used already: dispatch the run again" >&2
	exit 1
fi
{ IFS= read -r ` + environment.ModelToken + `; IFS= read -r ` + environment.GitHubToken + `; } <"$tokens"
echo $$ >"$HOME/` + pid + `" # and the harness's, by the exec below
rm -f "$tokens"
export ` + environment.ModelToken + " " + environment.GitHubToken + `
export JJ_CONFIG="$HOME/` + jjFile + `" GIT_CONFIG_NOSYSTEM=1
export PAGER=cat GIT_PAGER=cat JJ_PAGER=cat GH_PAGER=cat GH_PROMPT_DISABLED=1
`)
	if gitConfig {
		b.WriteString("export GIT_CONFIG_GLOBAL=\"$HOME/" + gitFile + "\"\n")
	}
	b.WriteString("cd \"$HOME/" + project + "\"\nexec " + inDevshell + remote.Quote(program))
	for _, a := range args {
		b.WriteString(" " + remote.Quote(a))
	}
	b.WriteString(" \"$@\"\n")
	return []byte(b.String())
}

// evaluateLine is the line that evaluates the flake of repo in the clone it runs in, and enters its devshell
// once, saved as the profile that inDevshell enters. devenv can find its directory only
// under impure evaluation, which here sees nothing but the guest. options are more of nix's.
func (v VM) evaluateLine(repo string, options ...string) string {
	if v.cfg.Projects.Project(repo).IsDevenv() {
		options = append([]string{"--no-pure-eval"}, options...)
	}
	words := strings.Join(append(options, "--profile"), " ")
	return "nix develop " + words + ` "$HOME/` + devshell + `" -c true`
}

// inDevshell starts a line that runs a command in the devshell the guest entered last.
const inDevshell = `nix develop "$HOME/` + devshell + `" -c `

// give writes what each launch gives the guest anew: the wrapper, the run's identity, claude's settings,
// the developer's own rules and skills, and r's files, by a tar over ssh. made is a guest just made, in
// which claude never ran, so its .claude.json is seeded with onboarding done and its checkout trusted.
func (v VM) give(ctx context.Context, g Guest, r environment.Run, made bool) error {
	isJJ := checkout.IsJJ(v.cfg.Projects.Project(r.Repo).Path)
	name, email, err := checkout.Identity(ctx, v.at.Host.For(r.Repo), v.cfg.Projects.Project(r.Repo).Path, v.at.Dir, isJJ)
	if err != nil {
		return err
	}
	identity, err := checkout.JJConfig(name, email)
	if err != nil {
		return err
	}
	settings, err := checkout.ClaudeSettings(r.Args)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	t := tar.NewWriter(&b)
	file := func(name string, mode fs.FileMode, data []byte) error {
		if err := t.WriteHeader(&tar.Header{Name: name, Mode: int64(mode), Size: int64(len(data))}); err != nil {
			return err
		}
		_, err := t.Write(data)
		return err
	}
	errs := []error{file(wrapper, 0o700, wrap(v.program(r.Harness), r.Args, !isJJ)), file(jjFile, 0o600, identity),
		file(gitFile, 0o600, checkout.GitConfig(name, email)), file(".claude/settings.json", 0o644, settings)}
	if made {
		home, err := v.home(ctx, g)
		if err != nil {
			return err
		}
		state, err := claudeState(path.Join(home, project))
		if err != nil {
			return err
		}
		errs = append(errs, file(".claude.json", 0o600, state))
	}
	if v.at.Home != "" {
		for _, n := range []string{"CLAUDE.md", "skills"} {
			errs = append(errs, tree(file, filepath.Join(v.at.Home, ".claude", n), ".claude/"+n))
		}
	}
	clear := "rm -rf .claude/CLAUDE.md .claude/skills"
	for name, data := range r.Files {
		if path.Dir(name) != publish.ReportDir {
			return fmt.Errorf("%s is not directly under %s", name, publish.ReportDir)
		}
		clear += " " + remote.Quote(project+"/"+name)
		if data != nil {
			errs = append(errs, file(project+"/"+name, 0o644, data))
		}
	}
	if err := errors.Join(append(errs, t.Close())...); err != nil {
		return err
	}
	_, err = v.in(ctx, g, v.at.Bounds.Send, b.Bytes(), 0, "umask 077 && mkdir -p "+runDir+" && "+clear+" && umask 022 && tar -xf -")
	return err
}

// home is the absolute path of the guest user's home directory, read from the guest itself.
func (v VM) home(ctx context.Context, g Guest) (string, error) {
	out, err := v.in(ctx, g, v.at.Bounds.Ask, nil, maxNames, `printf '%s\n' "$HOME"`)
	if err != nil {
		return "", err
	}
	dir := strings.TrimRight(string(out), "\r\n")
	if !path.IsAbs(dir) {
		return "", fmt.Errorf("%s gave no home directory", g.Name)
	}
	return dir, nil
}

// claudeState is the .claude.json of a new guest: onboarding done and its checkout at dir trusted, so
// claude starts without stopping at either dialog.
func claudeState(dir string) ([]byte, error) {
	return json.MarshalIndent(map[string]any{
		checkout.ClaudeOnboarded: true,
		checkout.ClaudeProjects: map[string]any{
			dir: map[string]bool{checkout.ClaudeTrustAccepted: true},
		},
	}, "", "  ")
}

// tree gives file each file at or under src, through every symlink, by its path at or under name. Hidden
// entries, as a .trash, are left out, as playpen's copy of the same does, and a src that is not there is none.
func tree(file func(name string, mode fs.FileMode, data []byte) error, src, name string) error {
	fi, err := os.Stat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return file(name, fi.Mode().Perm()|0o200, b)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if err := tree(file, filepath.Join(src, e.Name()), name+"/"+e.Name()); err != nil {
			return err
		}
	}
	return nil
}

// populate brings the project's clone in g, a guest just made, from its template's trunk to where r's
// checkout on the host is, which dispatch made and no agent wrote: what the template lacks goes in as a
// bundle, then the refs, the remote and the checkout. The devshell is entered there once, as the wrapper
// uses the profile that leaves.
func (v VM) populate(ctx context.Context, g Guest, r environment.Run) error {
	git := func(args ...string) (string, error) {
		out, err := hosttools.Run(ctx, "git", v.at.Host.Git, "", append([]string{"-C", r.Path}, args...)...)
		return strings.TrimSpace(out), err
	}
	head, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	origin, err := git("config", "--get", "remote.origin.url") // as it is written: insteadOf is the host's
	if err != nil {
		return err
	}
	origin = noLogin(origin)
	refs, err := git("for-each-ref", "--format=%(if)%(symref)%(then)%(else)update %(refname) %(objectname)%(end)", "refs/heads/", "refs/remotes/origin/")
	if err != nil {
		return err
	}
	bundle, err := v.missing(ctx, g, git, head)
	if err != nil {
		return err
	}
	if _, err := v.in(ctx, g, v.at.Bounds.Send, bundle, 0,
		"cat >"+bundled+" && git -C "+project+" bundle unbundle \"$HOME/"+bundled+"\" >/dev/null && rm -f "+bundled); err != nil {
		return fmt.Errorf("sending what its template lacks: %w", err)
	}
	updates := "update " + forkRef + " " + head + "\n"
	for l := range strings.Lines(refs) {
		if l = strings.TrimSpace(l); l != "" {
			updates += l + "\n"
		}
	}
	// By its standard input, so that no branch's name is a word of a shell.
	if _, err := v.in(ctx, g, v.at.Bounds.Ask, []byte(updates), 0, "git -C "+project+" update-ref --stdin"); err != nil {
		return err
	}
	steps := []string{"cd " + project, "git remote add origin " + remote.Quote(origin),
		"mkdir -p .git/info", "echo " + publish.ReportDir + "/ >>.git/info/exclude"}
	if main, err := git("symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		steps = append(steps, "git symbolic-ref refs/remotes/origin/HEAD "+remote.Quote(main))
	}
	if branch, err := git("symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		steps = append(steps, "git switch --quiet "+remote.Quote(branch))
	} else {
		steps = append(steps, "git checkout --quiet --detach "+head)
	}
	steps = append(steps, v.evaluateLine(r.Repo))
	if checkout.IsJJ(r.Path) {
		steps = append(steps, `JJ_CONFIG="$HOME/`+jjFile+`" `+inDevshell+"jj git init --quiet --colocate .")
	}
	_, err = v.in(ctx, g, v.at.Bounds.Send, nil, 0, strings.Join(steps, " && "))
	return err
}

// noLogin is the remote's url with no user or password of a web one, which may push: the guest gets the minted
// tokens alone, and what is typed holds none.
func noLogin(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.User == nil || u.Scheme != "https" && u.Scheme != "http" {
		return remote
	}
	u.User = nil
	return u.String()
}

// missing is a bundle of head and every branch of the checkout that git runs in, without the history that
// the project's clone in g has, when head sits on it.
func (v VM) missing(ctx context.Context, g Guest, git func(...string) (string, error), head string) ([]byte, error) {
	out, err := v.in(ctx, g, v.at.Bounds.Ask, nil, maxNames, "git -C "+project+" rev-parse --verify "+trunkRef)
	if err != nil {
		return nil, err
	}
	have := strings.TrimSpace(string(out))
	if _, err := hex.DecodeString(have); err != nil || have == "" {
		return nil, errors.New("its clone names no trunk")
	}
	file, err := os.CreateTemp(v.at.Dir, "to-guest-*.bundle")
	if err != nil {
		return nil, err
	}
	_ = file.Close()
	defer func() { _ = os.Remove(file.Name()) }()
	args := []string{"bundle", "create", "--quiet", file.Name(), "--branches", "--remotes=origin", "HEAD"}
	// Its parents, and not itself, are left out: a bundle of nothing is an error.
	if _, err := git("merge-base", "--is-ancestor", have, head); err == nil {
		args = append(args, "--not", have+"^@")
	}
	if _, err := git(args...); err != nil {
		return nil, err
	}
	return os.ReadFile(file.Name())
}

// copyOf puts the files of the commit that the checkout dir on the host is at in the guest at to, with no
// repository, not to be written.
func (v VM) copyOf(ctx context.Context, g Guest, dir, to string) error {
	files, err := hosttools.Run(ctx, "git", v.at.Host.Git, "", "-C", dir, "archive", "--format=tar", "HEAD")
	if err != nil {
		return err
	}
	_, err = v.in(ctx, g, v.at.Bounds.Send, []byte(files), 0, "mkdir -p "+to+" && tar -xf - -C "+to+" && chmod -R a-w "+to)
	return err
}

// program is the harness's program as a guest is to have it: by its name alone, since a path is the
// host's.
func (v VM) program(harness string) string {
	return v.cfg.Harness[harness].SandboxName()
}

// What a minter is asked: playpen's protocol, version 1 (its docs/spec.md §7.2), as the guest gets the
// tokens of the same minters that a playpen would.
type (
	mintRequest struct {
		Version int       `json:"version"`
		Route   mintRoute `json:"route"`
		Scope   *struct{} `json:"scope"`
	}
	mintRoute struct {
		Host       string `json:"host"`
		PathPrefix string `json:"path_prefix"`
	}
)

// maxMinted bounds what a minter writes.
const maxMinted = 64 << 10

// mint is the token file of a launch of repo's on account: the model's token, then GitHub's, a line each. A
// minter's answer is in no error, only what it wrote to standard error. Nothing renews a token in a guest: a playpen's broker mints again as one
// expires, and a run here has what it started with.
func (v VM) mint(ctx context.Context, account, repo string) ([]byte, error) {
	a, host := v.cfg.Account[account], v.at.Host.For(repo)
	github := "github_minter"
	if who := host.Identity; !who.Default() {
		github += " (" + who.MinterName(a.GitHubMinter) + ")"
	}
	var out []byte
	for _, m := range []struct {
		what, host string
		argv       []string
	}{{"model_minter", environment.ModelHost, a.ModelMinter}, {github, environment.GitHubHost, host.Minter(a.GitHubMinter)}} {
		token, err := v.mintOne(ctx, m.host, m.argv)
		if err != nil {
			return nil, fmt.Errorf("the %s of account %s: %w", m.what, account, err)
		}
		out = append(append(out, token...), '\n')
	}
	return out, nil
}

func (v VM) mintOne(ctx context.Context, host string, argv []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("it is not set")
	}
	exe, err := command.LookPath(argv[0], v.at.Host.Env)
	if err != nil {
		return "", err
	}
	ask, err := json.Marshal(mintRequest{Version: 1, Route: mintRoute{host, environment.CredentialPath}})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, v.at.Bounds.Mint)
	defer cancel()
	out, err := v.at.Run(ctx, command.Call{Path: exe, Dir: v.at.Dir, Env: v.at.Host.Env, Args: argv[1:], Stdin: append(ask, '\n'),
		MaxOutput: maxMinted, Group: true, WaitDelay: waitDelay})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return "", fmt.Errorf("it exited with status %d: %s", exit.Code, publish.Printable(tail(strings.TrimSpace(string(exit.Stderr)))))
	}
	if err != nil {
		return "", err
	}
	var minted struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(out, &minted) != nil || minted.Token == "" {
		return "", errors.New("it gave no token")
	}
	if strings.ContainsFunc(minted.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", errors.New("its token holds a character none has")
	}
	return minted.Token, nil
}

// errNoGuest is a run whose guest is not there.
var errNoGuest = errors.New("the run's guest is gone")

// guestOf is the name of the guest of the run in c, "" when it has none.
func (v VM) guestOf(ctx context.Context, c environment.Checkout) (string, error) {
	if err := v.able("tart", "ssh"); err != nil {
		return "", err
	}
	all, err := v.list(ctx)
	if err != nil {
		return "", err
	}
	return guestIn(all, c.Repo, c.Name).Name, nil
}

// guestIn is the guest of the run called run of repo among all, the zero machine when it has none.
func guestIn(all []machine, repo, run string) machine {
	for _, m := range all {
		if strings.HasPrefix(m.Name, guestRun(repo, run)) {
			return m
		}
	}
	return machine{}
}

// reach is the guest of the run in c once it answers over ssh, an errNoGuest when it has none. One found
// stopped, as when the host restarted, is started again from its own disk, with the checkout as the worker
// left it. One that does not answer within bound is left: it holds the run's work, and may only be starting.
func (v VM) reach(ctx context.Context, c environment.Checkout, bound time.Duration) (Guest, error) {
	if err := v.able("tart", "ssh"); err != nil {
		return Guest{}, err
	}
	release, err := v.lock(ctx, guestRun(c.Repo, c.Name))
	if err != nil {
		return Guest{}, err
	}
	defer release()
	return v.wake(ctx, c, bound)
}

// wake is reach, for a caller that holds the guest's lock.
func (v VM) wake(ctx context.Context, c environment.Checkout, bound time.Duration) (Guest, error) {
	all, err := v.list(ctx)
	if err != nil {
		return Guest{}, err
	}
	m := guestIn(all, c.Repo, c.Name)
	var address string
	switch m.State {
	case "":
		return Guest{}, errNoGuest
	case running:
		// Perhaps started by hand since it was put to rest.
		if err = removeFile(v.restedMark(m.Name)); err == nil {
			address, err = v.answer(ctx, m.Name, nil, bound)
		}
	default:
		address, _, err = v.boot(ctx, m.Name, bound)
	}
	if err != nil {
		// What is quoted may be the guest's words, for a terminal.
		return Guest{}, fmt.Errorf("the run's guest %s, which holds its work and is kept (once nothing in it is needed, stop it and `tart delete` it): %s",
			m.Name, publish.Printable(err.Error()))
	}
	return v.guest(m.Name, address), nil
}

// in runs line, a shell command, in g, given stdin, for bound at most, and returns its output, of max
// bytes at most, 0 being the few that a command with nothing to say may. An agent may have worked there: what the guest says of a failure is
// not repeated, only its status, and ssh's own is 255.
func (v VM) in(ctx context.Context, g Guest, bound time.Duration, stdin []byte, max int, line string) ([]byte, error) {
	if max == 0 {
		max = maxNames
	}
	bounded, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	out, err := v.at.Run(bounded, command.Call{Path: g.SSH[0], Dir: v.at.Dir, Env: v.at.Host.Env, Args: append(slices.Clone(g.SSH[1:]), line),
		Stdin: stdin, MaxOutput: max, WaitDelay: waitDelay})
	exit := (*command.ExitError)(nil)
	switch {
	case ctx.Err() == nil && bounded.Err() != nil:
		return nil, fmt.Errorf("%s did not finish within %s", g.Name, bound)
	case errors.As(err, &exit) && exit.Code == sshFailed:
		return nil, fmt.Errorf("ssh did not reach %s", g.Name)
	case errors.As(err, &exit):
		return nil, &inside{guest: g.Name, code: exit.Code}
	}
	return out, err
}

// sshFailed is the status of an ssh that failed itself.
const sshFailed = 255

// inside is a command that failed in a guest.
type inside struct {
	guest string
	code  int
}

func (i *inside) Error() string {
	return fmt.Sprintf("a command in %s failed with status %d", i.guest, i.code)
}

// Collect implements environment.Environment.
func (v VM) Collect(c environment.Checkout) environment.Collected { return collected{v, c} }

// inUse is the status of resting when an agent is in the guest, or about to be: its tokens wait for it, or
// the last wrapper's process, which became the harness, is alive.
const inUse = 3

// resting readies a guest to be stopped: Tart may do that with no shutdown. With no pid file it asks nothing of
// kill, as some shells, bash 5.3 run as sh among them, have kill -0 "" succeed.
var resting = fmt.Sprintf(`pid=$(cat %s 2>/dev/null); if [ -e %s ] || { [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; }; then exit %d; fi; sync`,
	pid, tokens, inUse)

// foundAgent reports whether err is resting's, for an agent that is there.
func foundAgent(err error) bool {
	said := (*inside)(nil)
	return errors.As(err, &said) && said.code == inUse
}

// occupied reports whether an agent is in m, a guest that is up, or about to be. When none is, what was
// written there is on its disk.
func (v VM) occupied(ctx context.Context, m machine, bound time.Duration) (bool, error) {
	address, err := v.answer(ctx, m.Name, nil, bound)
	if err != nil {
		return false, errors.New(publish.Printable(err.Error())) // what is quoted may be the guest's words
	}
	_, err = v.in(ctx, v.guest(m.Name, address), v.at.Bounds.Ask, nil, 0, resting)
	if foundAgent(err) {
		return true, nil
	}
	return false, err
}

// vacant is an error when an agent is in the guest of the run in c, for a launch that waited for another:
// its caller closed the tabs of the agents before, and read the record, before that one started. A launch
// that did not wait does not ask, as tokens that nobody took, a killed worklog's, would refuse it for ever.
func (v VM) vacant(ctx context.Context, c environment.Checkout) error {
	if err := v.able("tart", "ssh"); err != nil {
		return err
	}
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	m := guestIn(all, c.Repo, c.Name)
	if m.State != running {
		return nil
	}
	busy, err := v.occupied(ctx, m, v.at.Bounds.Boot)
	if err != nil {
		return fmt.Errorf("whether another dispatch started an agent in the run's guest meanwhile: %w", err)
	}
	if busy {
		return errors.New("another dispatch started an agent in the run's guest meanwhile")
	}
	return nil
}

// startLock names the lock held while an agent is started in the guest of the run in c, and until the run is
// claimed. The guest's own lock is free most of that time, for a collection. It is taken before the guest's.
func startLock(c environment.Checkout) string { return startOf(guestRun(c.Repo, c.Name)) }

// startOf is startLock, by what guestRun gave for the run.
func startOf(run string) string { return run + "starting" }

// tryBoth takes the two locks of the guest of run, as guestRun names it, and waits for neither: a filelock.ErrHeld
// when another holds one.
func (v VM) tryBoth(ctx context.Context, run string) (release func(), err error) {
	start, err := v.tryLock(startOf(run))
	if err != nil {
		return nil, err
	}
	own, err := v.tryLock(run)
	if err != nil {
		start()
		return nil, err
	}
	return func() { own(); start() }, nil
}

// Rest implements environment.Environment: the guest is stopped, which gives its memory back, and reach
// starts it again. One that does not answer is left running, as what it has may not be on its disk. So is
// one whose lock, or whose start's, another holds, for which it does not wait: the next refresh asks again.
// With AllRead, it is marked before it is stopped (restedMark).
func (v VM) Rest(ctx context.Context, c environment.Checkout, read environment.Reading) error {
	if err := v.able("tart", "ssh"); err != nil {
		return err
	}
	release, err := v.tryBoth(ctx, guestRun(c.Repo, c.Name))
	if errors.Is(err, filelock.ErrHeld) {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	defer release()
	all, err := v.list(ctx)
	if err != nil {
		return err
	}
	m := guestIn(all, c.Repo, c.Name)
	if m.State != running {
		return nil
	}
	if busy, err := v.occupied(ctx, m, v.at.Bounds.Look); err != nil || busy {
		return err
	}
	// One that is up may have a stale mark, when it was started by hand.
	if err := removeFile(v.restedMark(m.Name)); err != nil {
		return err
	}
	if read == environment.AllRead {
		if err := v.markRested(m.Name); err != nil {
			return err
		}
	}
	if exited, ok := v.started.Load(m.Name); ok {
		return v.powerOff(ctx, m.Name, exited.(<-chan error))
	}
	return v.stop(ctx, m.Name)
}

// restedMark is the file that tells the guest called name, stopped by Rest once its report was read, from one
// that anything else stopped, as a restart of the host, whose report may be unread. The worklog removes it
// before it starts the guest (boot). A start by hand leaves it, so it says nothing of a guest that is up, and
// is removed once one is found so (wake, Rest).
func (v VM) restedMark(name string) string { return filepath.Join(v.at.Dir, "rested", name) }

func (v VM) markRested(name string) error { return mark(v.restedMark(name)) }

// disposableMark is the file that says that nothing in the guest of run, as guestRun names it, is wanted: it
// was made for a run that is not claimed yet, was given up on, or is one that Remove was told to delete. It is
// gone once an agent is about to be given work there. Sweep deletes no guest without it. It is known by its run,
// so that one can be made when Tart does not say what the guest is called.
func (v VM) disposableMark(run string) string { return filepath.Join(v.at.Dir, "disposable", run) }

func (v VM) markDisposable(run string) error { return mark(v.disposableMark(run)) }

// mark makes the empty file at mark.
func mark(mark string) error {
	if err := os.MkdirAll(filepath.Dir(mark), 0o755); err != nil {
		return err
	}
	return os.WriteFile(mark, nil, 0o644)
}

// Remove implements environment.Environment: the guest is stopped and deleted. One that cannot be is told
// of, and is a sweep's to delete once no record accounts for it.
func (v VM) Remove(c environment.Checkout) (left []string) {
	next := "a later refresh tries again, or stop and delete it by hand"
	if err := v.markDisposable(guestRun(c.Repo, c.Name)); err != nil {
		next = fmt.Sprintf("stop and delete it by hand, as no refresh will: %v", err)
	}
	warnings, err := v.StopGuest(context.Background(), c.Repo, c.Name)
	if err != nil {
		return []string{fmt.Sprintf("not its guest in environment %q: %v; `tart list` names it, %s…: %s", v.name, err, guestRun(c.Repo, c.Name), next)}
	}
	for _, w := range warnings {
		left = append(left, "not all the templates kept for it: "+w)
	}
	return left
}

var _ environment.Sweeper = VM{}

// Sweep implements environment.Sweeper: the guests of the runs that no record accounts for are stopped and
// deleted, whichever vm environment made them. Which run a guest is of is told by the names that runs' guests
// would have, as its own holds only a hash.
//
// That no record accounts for a guest does not make it one to delete: its record may have been reopened, or be
// another vault's, and it holds the run's only copy of the work. So only one marked is (disposableMark).
//
// One that is being started, or read, is left to the next sweep. The templates that only a swept guest kept
// go with the next preparation of their project, or its next guest's end.
func (v VM) Sweep(ctx context.Context, runs func() ([]environment.Checkout, error)) (deleted []string, err error) {
	if v.able("tart") != nil {
		return nil, nil // which Preflight says
	}
	unclaimed, err := v.disposable()
	if err != nil {
		return nil, err
	}
	dropClaimed := func() error { // leaves in unclaimed those that no record accounts for
		if len(unclaimed) == 0 {
			return nil
		}
		claimed, err := runs()
		if err != nil {
			return err
		}
		for _, c := range claimed {
			delete(unclaimed, guestRun(c.Repo, c.Name))
		}
		return nil
	}
	// Asked first with no lock: a dispatch that finds one held takes it for another's.
	if err := dropClaimed(); err != nil || len(unclaimed) == 0 {
		return nil, err
	}
	// A Tart that does not answer is waited for once, not once for each guest.
	if _, err := v.list(ctx); err != nil {
		return nil, err
	}
	var errs []error
	for _, run := range slices.Sorted(maps.Keys(unclaimed)) {
		if !unclaimed[run] {
			continue // claimed since, as the last look found
		}
		gone, err := v.sweepRun(ctx, run, func() (bool, error) {
			err := dropClaimed()
			_, serr := os.Stat(v.disposableMark(run)) // gone once claimed, in whatever vault
			return unclaimed[run] && serr == nil, err
		})
		for _, name := range gone {
			deleted = append(deleted, name+": deleted, the guest of a run that no record accounts for")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s…: %w", run, err))
		}
	}
	return deleted, errors.Join(errs...)
}

// Sweeps implements environment.Sweeper: the vm environments share their state, and so their marks.
func (v VM) Sweeps() string { return v.at.Dir }

// disposable is the runs, as guestRun names them, whose guests are marked so.
func (v VM) disposable() (map[string]bool, error) {
	marks, err := os.ReadDir(v.disposableMark(""))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range marks {
		if isGuestRun(m.Name()) {
			out[m.Name()] = true
		}
	}
	return out, nil
}

// sweepRun deletes the guest of run, and its mark, if unclaimed still says so under its locks: a dispatch
// lets go of them only once it has claimed the run, or given it up.
func (v VM) sweepRun(ctx context.Context, run string, unclaimed func() (bool, error)) (gone []string, err error) {
	release, err := v.tryBoth(ctx, run)
	if errors.Is(err, filelock.ErrHeld) {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	defer release()
	if still, err := unclaimed(); err != nil || !still {
		return nil, err
	}
	all, err := v.list(ctx)
	if err != nil {
		return nil, err
	}
	return v.discardRun(ctx, all, run)
}

// collected is the work of the run in c, as an environment.Collected.
//
// Everything in the guest is the worker's: git, the shell and what they print. So the commands here run
// in the guest alone, whose agent could do no less, and only their bytes come out, capped: a list of
// names, a file's content, and a bundle, which the host's git reads as it would one from anybody, by a
// fetch that takes objects and refs and nothing of a repository's configuration.
type collected struct {
	v VM
	c environment.Checkout
}

const (
	maxNames = 1 << 20
	// maxBundle bounds a run's commits, held in memory.
	maxBundle = 512 << 20
)

// Store implements environment.Collected.
func (w collected) Store(ctx context.Context) (environment.Store, error) {
	name, err := w.v.guestOf(ctx, w.c)
	if err != nil || name == "" {
		return environment.Gone, err
	}
	return environment.Own, nil
}

// Awake implements environment.Collected. A run with no guest has nothing to start.
func (w collected) Awake(ctx context.Context) (bool, error) {
	if err := w.v.able("tart"); err != nil {
		return false, err
	}
	all, err := w.v.list(ctx)
	m := guestIn(all, w.c.Repo, w.c.Name)
	return err == nil && (m.Name == "" || m.State == running), err
}

// Idle implements environment.Collected. No agent is in a guest that is not up.
func (w collected) Idle(ctx context.Context) (bool, error) {
	if err := w.v.able("tart"); err != nil {
		return false, err
	}
	all, err := w.v.list(ctx)
	if err != nil {
		return false, err
	}
	if m := guestIn(all, w.c.Repo, w.c.Name); m.State != running {
		return true, nil
	}
	_, err = w.ask(ctx, w.v.at.Bounds.Ask, 0, resting)
	if foundAgent(err) {
		return false, nil
	}
	return err == nil, err
}

// Rested implements environment.Collected.
func (w collected) Rested(ctx context.Context) (bool, error) {
	if err := w.v.able("tart"); err != nil {
		return false, err
	}
	all, err := w.v.list(ctx)
	if err != nil {
		return false, err
	}
	m := guestIn(all, w.c.Repo, w.c.Name)
	if m.Name == "" || m.State == running {
		return false, nil
	}
	_, err = os.Stat(w.v.restedMark(m.Name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ask runs line in the run's guest. It gives the guest less time to answer than an agent's start does, as
// a refresh asks every run in turn: one still starting then is asked again by the next. It holds the guest's
// lock until line has ended, so that Rest does not stop the guest meanwhile.
func (w collected) ask(ctx context.Context, bound time.Duration, max int, line string) ([]byte, error) {
	if err := w.v.able("tart", "ssh"); err != nil {
		return nil, err
	}
	release, err := w.v.lock(ctx, guestRun(w.c.Repo, w.c.Name))
	if err != nil {
		return nil, err
	}
	defer release()
	g, err := w.v.wake(ctx, w.c, w.v.at.Bounds.Look)
	if err != nil {
		return nil, err
	}
	return w.v.in(ctx, g, bound, nil, max, line)
}

// Branches implements environment.Collected. A jj checkout is colocated, so its bookmarks are the
// branches under refs/heads.
func (w collected) Branches(ctx context.Context) ([]string, error) {
	const under = "refs/heads/"
	out, err := w.ask(ctx, w.v.at.Bounds.Ask, maxNames, "git -C "+project+" for-each-ref '--format=%(refname)' "+under)
	if err != nil {
		return nil, fmt.Errorf("the guest's bookmarks could not be listed: %w", err)
	}
	var names []string
	for l := range strings.Lines(string(out)) {
		if name, ok := strings.CutPrefix(strings.TrimSuffix(l, "\n"), under); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// bundleBranches prints a bundle of every branch, and nothing when there is none. The history before the
// run's fork point is left out, as the project has it, but not the fork point itself: a branch still there
// is one of the run's too. With a branch older than that, which would be left out too, or a fork point the
// worker deleted, it is the whole history instead. That is settled before git writes anything: it writes a
// bundle's header before it finds the bundle empty.
const bundleBranches = "cd " + project + " || exit 1; [ -n \"$(git for-each-ref --count=1 refs/heads/)\" ] || exit 0; " +
	"base=$(git rev-parse '" + forkRef + "^@' 2>/dev/null) || base=; " +
	"for b in $base; do [ -z \"$(git for-each-ref --count=1 --merged=\"$b\" refs/heads/)\" ] || base=; done; " +
	"git bundle create --quiet - --branches --not $base"

// Fetch implements environment.Collected.
func (w collected) Fetch(ctx context.Context, gitDir string, refspecs ...string) (err error) {
	if w.v.at.Host.Git == nil {
		return command.NotFound("git")
	}
	bundle, err := w.ask(ctx, w.v.at.Bounds.Send, maxBundle, bundleBranches)
	if err != nil {
		return fmt.Errorf("bundling the run's commits: %w", err)
	}
	if len(bundle) == 0 {
		return nil
	}
	file, err := os.CreateTemp(w.v.at.Dir, "from-guest-*.bundle")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(file.Name())) }()
	_, err = file.Write(bundle)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	_, err = w.v.at.Host.Git(ctx, "", append([]string{"--git-dir", gitDir, "fetch", "--no-tags", file.Name()}, refspecs...)...)
	return command.Failure("git", []string{"fetch"}, err)
}

// The statuses that readReport exits with, for what is there in the report's place: NoReport for nothing.
const (
	NoReport = iota + 3
	aSymlink
	notRegular
)

// readReport prints the report.
var readReport = fmt.Sprintf(`d=%s/%s f=%s/%s; [ ! -L "$d" ] && [ ! -L "$f" ] || exit %d; [ -e "$f" ] || exit %d; [ -f "$f" ] || exit %d; exec cat "$f"`,
	project, publish.ReportDir, project, publish.ReportFile, aSymlink, NoReport, notRegular)

// File implements environment.Collected: the report from the checkout's working directory, never from a
// commit. No reviewer works in a guest.
func (w collected) File(ctx context.Context, f environment.File, limit int) ([]byte, error) {
	if f != environment.Report {
		return nil, environment.ErrNoReviewer
	}
	out, err := w.ask(ctx, w.v.at.Bounds.Ask, limit, readReport)
	if errors.Is(err, command.ErrOutput) {
		return nil, environment.TooLarge
	}
	if errors.Is(err, errNoGuest) {
		return nil, fmt.Errorf("%w: %w", err, fs.ErrNotExist)
	}
	if said := (*inside)(nil); errors.As(err, &said) {
		switch said.code {
		case NoReport:
			return nil, fs.ErrNotExist
		case aSymlink:
			return nil, environment.Symlink
		case notRegular:
			return nil, environment.NotRegular
		}
	}
	return out, err
}

// listPrograms prints the name of every program on the PATH of the devshell it runs in.
const listPrograms = `sh -c 'IFS=:; for d in $PATH; do for f in "$d"/*; do [ -f "$f" ] && [ -x "$f" ] && printf "%s\n" "${f##*/}"; done; done; true'`

// programs is the file that keeps, one name a line, what a guest cloned from the template called name can
// run in its project's devshell.
func (v VM) programs(name string) string { return filepath.Join(v.at.Dir, "programs", name) }

// equipped is an environment.NotReadyError when the template called name, of repo, lacks harness's program.
// What it has was listed as it was warmed: no guest is booted to ask.
func (v VM) equipped(name, repo, harness string) error {
	program := v.program(harness)
	has, err := v.runs(name, program)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &environment.NotReadyError{Environment: v.name, Repo: repo,
			Lacks: fmt.Sprintf("a template of %s made before its programs were listed, which must be made again", repo)}
	case err != nil:
		return err
	case !has:
		return &environment.NotReadyError{Environment: v.name, Repo: repo,
			Lacks: fmt.Sprintf("guests of %s with no %q, the program of harness %s, and the worklog installs none", repo, program, harness),
			First: fmt.Sprintf("add it to the guest's configuration, whose `base` must then name the new one, or to the project's devshell, run `tart delete %s`", name)}
	}
	return nil
}

// guestHas is why an agent on harness cannot start in the guest called name, of a run of repo: it lacks its
// program, by the list of the template it was cloned from, which is kept for it. No preparation changes
// that, so it is no environment.NotReadyError. With no list, as when the template was deleted by hand,
// nothing is known against it.
func (v VM) guestHas(name, repo, harness string) error {
	t, ok := templateOf(name, repo)
	if !ok {
		return nil
	}
	program := v.program(harness)
	has, err := v.runs(t.name(), program)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !has:
		return fmt.Errorf("the run's guest %s has no %q, the program of harness %s, and stays as it was made: "+
			"the run goes on once a channel of a harness it has is free, or, when nothing in it is needed, stop it, `tart delete` it and dispatch the run `fresh`", name, program, harness)
	}
	return nil
}

// runs reports whether a guest cloned from the template called name can run program, by the list made as it
// was warmed; an fs.ErrNotExist when there is none.
func (v VM) runs(name, program string) (bool, error) {
	has, err := os.ReadFile(v.programs(name))
	return slices.Contains(strings.Split(string(has), "\n"), program), err
}
