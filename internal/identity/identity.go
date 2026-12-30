// Package identity is the GitHub identity a project's work is done under: the gh configuration
// directory whose login its calls use, and the name, email and signing key its commits carry. The
// worklog's config declares it once, for an owner or a project, and bosun reads it from there. The
// zero [Identity] is the developer's default, under which every program runs as it would alone.
//
// It gives what a program is run with to work under one: gh's environment, git's, jj's arguments. No
// token passes through it. Like every package but main, it reads neither the environment nor the cwd.
package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Host is the GitHub host an identity is a login of.
const Host = "github.com"

// The names of the variables gh takes its configuration directory and a token from. A token in the
// environment wins over any login, so none is left to a program that works under an identity.
const configDirVar = "GH_CONFIG_DIR"

var tokenVars = []string{"GH_TOKEN", "GITHUB_TOKEN"}

// Identity is an [identity.<name>] table of the worklog's config.
type Identity struct {
	Name        string `toml:"-"`             // the table's; "" is the developer's default identity
	GHConfigDir string `toml:"gh_config_dir"` // gh's configuration directory, which holds its login
	UserName    string `toml:"name"`          // the commits' author and committer
	Email       string `toml:"email"`
	SigningKey  string `toml:"signing_key"` // jj's signing.key, for the backend of the developer's jj config
	// GitHubMinter replaces the account's github_minter for the runs of its projects; nil runs the
	// account's under the identity (Argv).
	GitHubMinter []string `toml:"github_minter"`
}

// Default reports whether i is the developer's default identity.
func (i Identity) Default() bool { return i.Name == "" }

// Called is program as an error names it: with the identity it ran under, when that is no default.
func (i Identity) Called(program string) string {
	if i.Default() {
		return program
	}
	return program + " as identity " + i.Name
}

// LoggedIn says why gh's configuration directory names no login of i's. It reads the file alone: whether
// gh still has the login's token is Verify's to ask.
func (i Identity) LoggedIn() error {
	_, err := i.user()
	return err
}

// Verify is LoggedIn, and says too when gh, run by run under i, has no token of that login's own. It must be asked
// before gh works for i: lacking either, gh falls back to the active token of the system's keyring, whoever's it is.
//
// shortcut: one more gh for each call, with no request to GitHub. Remember the answer for a while if that shows.
func (i Identity) Verify(ctx context.Context, run func(ctx context.Context, args ...string) ([]byte, error)) error {
	user, err := i.user()
	if err != nil || i.Default() {
		return err
	}
	if _, err := run(ctx, tokenArgs(user)...); err != nil { // its output is the token: it goes nowhere
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return i.out("gh has no token of " + user)
	}
	return nil
}

// tokenArgs has gh print the token it keeps for user, and fail with none: naming the user is what keeps it from
// the fallback of Verify's comment.
func tokenArgs(user string) []string {
	return []string{"auth", "token", "--hostname", Host, "--user", user}
}

// out is the error of an i that is not logged in, for the reason why.
func (i Identity) out(why string) error {
	return fmt.Errorf("identity %s: %s: log in with `%s=%s gh auth login`", i.Name, why, configDirVar, quote(i.GHConfigDir))
}

// user is the login that gh's configuration directory names, "" for the default identity.
func (i Identity) user() (string, error) {
	if i.Default() {
		return "", nil
	}
	fail := func(why string) (string, error) { return "", i.out(why) }
	data, err := os.ReadFile(filepath.Join(i.GHConfigDir, "hosts.yml"))
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(i.GHConfigDir); errors.Is(err, fs.ErrNotExist) {
			return fail("its gh_config_dir " + i.GHConfigDir + " does not exist")
		}
		return fail("no login in " + i.GHConfigDir)
	}
	if err != nil {
		return "", fmt.Errorf("identity %s: %w", i.Name, err)
	}
	var hosts map[string]struct {
		User string `yaml:"user"`
	}
	// The parser's error could quote the file, which may hold a token.
	if yaml.Unmarshal(data, &hosts) != nil {
		return fail("the hosts.yml in " + i.GHConfigDir + " does not parse")
	}
	if hosts[Host].User == "" {
		return fail("no login on " + Host + " in " + i.GHConfigDir)
	}
	return hosts[Host].User, nil
}

// Environ is env for gh, and for a program that runs gh, under i.
func (i Identity) Environ(env []string) []string {
	if i.Default() {
		return env
	}
	drop := append([]string{configDirVar}, tokenVars...)
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	})
	return append(out, configDirVar+"="+i.GHConfigDir)
}

// Argv is argv, a program that runs gh, under i, for a caller that cannot give it an environment.
func (i Identity) Argv(argv []string) []string {
	if i.Default() || len(argv) == 0 {
		return argv
	}
	out := []string{"/usr/bin/env"}
	for _, name := range tokenVars {
		out = append(out, "-u", name)
	}
	return append(append(out, configDirVar+"="+i.GHConfigDir), argv...)
}

// Minter is the argv that mints the read-only GitHub token of a run under i, account being the
// github_minter of the account it draws on, and gh the path of gh. Each time it runs, it first has gh find the
// login's own token, as Verify does, and fails with none: whoever runs it, however long after, it mints no
// other login's. With no login, or no gh, it only fails.
func (i Identity) Minter(account []string, gh string) []string {
	if len(i.GitHubMinter) > 0 {
		account = i.GitHubMinter
	}
	if i.Default() || len(account) == 0 {
		return account
	}
	user, err := i.user()
	if err == nil && gh == "" {
		err = fmt.Errorf("identity %s: gh was not found", i.Name)
	}
	if err != nil {
		return []string{"/bin/sh", "-c", `echo "$1" >&2; exit 1`, "sh", err.Error()}
	}
	// The minter's request is on the standard input, which gh is not to read.
	script := hasToken(gh, user) + " </dev/null || { echo " + quote(i.out("gh has no token of "+user).Error()) + ` >&2; exit 1; }; exec "$@"`
	return i.Argv(append([]string{"/bin/sh", "-c", script, "sh"}, account...))
}

// MinterName is the program that Minter's argv is about, as an error names it (Called), account being as Minter's:
// the argv's own first word is only what wraps it. "" when there is none.
func (i Identity) MinterName(account []string) string {
	if len(i.GitHubMinter) > 0 {
		account = i.GitHubMinter
	}
	if len(account) == 0 {
		return ""
	}
	return i.Called(account[0])
}

// hasToken is the shell command that succeeds when gh, the executable at that path, keeps a token for user. It prints nothing.
func hasToken(gh, user string) string {
	line := quote(gh)
	for _, arg := range tokenArgs(user) {
		line += " " + quote(arg)
	}
	return line + " >/dev/null 2>&1"
}

// GitEnviron is env for git, and for jj, which runs git, in the repository repo (owner/repo) under i: it reaches
// GitHub over HTTPS, whatever form the remote's URL has, with the login that gh, the executable at that
// path, has under i, and with no other. With no login it has no credential at all, and asks for none. A remote that
// would still reach GitHub over SSH is refused (sshGuard).
func (i Identity) GitEnviron(env []string, gh, repo string) []string {
	if i.Default() {
		return env
	}
	helper := "credential.https://" + Host + ".helper"
	config := [][2]string{{helper, ""}} // empties the list of those configured before
	if user, err := i.user(); gh != "" && err == nil {
		config = append(config, [2]string{helper, "!f() { " + hasToken(gh, user) + " && " + quote(gh) + ` auth git-credential "$@"; }; f`})
	}
	// The longest prefix that matches wins, so naming the repository wins over a rewrite of the
	// developer's own. A pushInsteadOf is looked for first.
	for _, path := range []string{"", repo} {
		to := "url.https://" + Host + "/" + path
		for _, from := range []string{"https://" + Host + "/", "git@" + Host + ":", "ssh://git@" + Host + "/",
			"ssh://git@" + Host + ":22/", "ssh://git@ssh." + Host + ":443/"} {
			config = append(config, [2]string{to + ".insteadOf", from + path}, [2]string{to + ".pushInsteadOf", from + path})
		}
	}
	const countVar = "GIT_CONFIG_COUNT"
	n := 0 // the entries env has already
	ssh, sshProgram := "", ""
	out := slices.DeleteFunc(i.Environ(env), func(kv string) bool {
		name, value, _ := strings.Cut(kv, "=")
		if name == countVar {
			n, _ = strconv.Atoi(value)
		}
		if name == sshVar {
			ssh = value
		}
		if name == "GIT_SSH" {
			sshProgram = value
		}
		return name == countVar || name == sshVar || name == "GIT_SSH_VARIANT" || name == "GIT_TERMINAL_PROMPT"
	})
	for _, kv := range config {
		at := strconv.Itoa(n)
		out = append(out, "GIT_CONFIG_KEY_"+at+"="+kv[0], "GIT_CONFIG_VALUE_"+at+"="+kv[1])
		n++
	}
	return append(out, countVar+"="+strconv.Itoa(n), "GIT_TERMINAL_PROMPT=0", sshVar+"="+i.sshGuard(ssh, sshProgram), "GIT_SSH_VARIANT=ssh")
}

const sshVar = "GIT_SSH_COMMAND"

// sshGuard is the GIT_SSH_COMMAND that refuses GitHub's own hosts, where the developer's default key would log in,
// and is for any other what git would run: the environment's command, else git's core.sshCommand, else program, the
// environment's GIT_SSH, else ssh. It is for the forms of URL that
// no prefix covers, as `org-1@github.com:o/r`. A host alias of the developer's ssh config is another host.
func (i Identity) sshGuard(ssh, program string) string {
	last := "ssh"
	if program != "" {
		last = quote(quote(program)) // a path, where the others are commands: eval takes one layer off
	}
	find := "c=$(git config --get core.sshCommand) || c=" + last
	if ssh != "" {
		find = "c=" + quote(ssh)
	}
	refusal := "identity " + i.Name + ": this remote reaches GitHub over SSH, with a key that may be another login's: give it its https://" + Host + "/ URL"
	return `f() { for a; do case "$a" in ` + Host + `|*@` + Host + `|ssh.` + Host + `|*@ssh.` + Host + `) echo ` + quote(refusal) + ` >&2; return 1;; esac; done; ` +
		find + `; eval "$c \"\$@\""; }; f`
}

// JJArgs are the arguments that come before a jj command's own under i: its commits are i's, and
// signed with i's key, whatever the configuration of the user or the repository says.
func (i Identity) JJArgs() []string {
	if i.Default() {
		return nil
	}
	var out []string
	for _, kv := range [][2]string{{"user.name", i.UserName}, {"user.email", i.Email}, {"signing.key", i.SigningKey}} {
		value, _ := json.Marshal(kv[1]) // a JSON string is a TOML basic string: no error for a string
		out = append(out, "--config", kv[0]+"="+string(value))
	}
	return out
}

// Runner is run, gh under i, refused when i has no login, its errors naming i.
func (i Identity) Runner(run func(ctx context.Context, args ...string) ([]byte, error)) func(ctx context.Context, args ...string) ([]byte, error) {
	if i.Default() {
		return run
	}
	return func(ctx context.Context, args ...string) ([]byte, error) {
		if err := i.Verify(ctx, run); err != nil {
			return nil, err
		}
		out, err := run(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("identity %s: %w", i.Name, err)
		}
		return out, nil
	}
}

// quote is s as one word of a POSIX shell.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
