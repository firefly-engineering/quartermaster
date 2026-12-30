package identity_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
)

func TestDefaultChangesNothing(t *testing.T) {
	t.Parallel()
	var i identity.Identity
	env, argv := []string{"GH_TOKEN=x", "PATH=/bin"}, []string{"mint"}
	if err := i.LoggedIn(); err != nil {
		t.Error(err)
	}
	if got := i.Environ(env); !slices.Equal(got, env) {
		t.Errorf("Environ = %q", got)
	}
	if got := i.GitEnviron(env, "/bin/gh", "acme/app"); !slices.Equal(got, env) {
		t.Errorf("GitEnviron = %q", got)
	}
	if got := i.Minter(argv, ""); !slices.Equal(got, argv) {
		t.Errorf("Minter = %q", got)
	}
	if got := i.JJArgs(); got != nil {
		t.Errorf("JJArgs = %q", got)
	}
	if got := i.Called("gh"); got != "gh" {
		t.Errorf("Called = %q", got)
	}
}

func TestLoggedIn(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		hosts, want string // want is "" for a login
		missing     bool
	}{
		"a login":        {hosts: "github.com:\n    user: octo\n"},
		"no directory":   {missing: true, want: "does not exist"},
		"no hosts file":  {want: "no login in"},
		"another host":   {hosts: "ghe.example.com:\n    user: octo\n", want: "no login on github.com"},
		"no user":        {hosts: "github.com:\n    oauth_token: gho_secret\n", want: "no login on github.com"},
		"does not parse": {hosts: "github.com: [gho_secret\n", want: "does not parse"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tt.hosts != "" {
				if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte(tt.hosts), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.missing {
				dir = filepath.Join(dir, "none")
			}
			err := identity.Identity{Name: "work", GHConfigDir: dir}.LoggedIn()
			if tt.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "identity work") {
				t.Errorf("LoggedIn = %v, want one naming the identity and %q", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "gho_") {
				t.Errorf("the error quotes a token: %v", err)
			}
		})
	}
}

func TestEnvironLeavesNoOtherLogin(t *testing.T) {
	t.Parallel()
	env := []string{"GH_TOKEN=x", "GITHUB_TOKEN=y", "GH_CONFIG_DIR=/home", "PATH=/bin"}
	got := identity.Identity{Name: "work", GHConfigDir: "/work"}.Environ(env)
	if want := []string{"PATH=/bin", "GH_CONFIG_DIR=/work"}; !slices.Equal(got, want) {
		t.Errorf("Environ = %q, want %q", got, want)
	}
	if env[0] != "GH_TOKEN=x" {
		t.Error("Environ changed what it was given")
	}
}

// The minter itself runs, with the request it is given, only while gh has the login's own token.
func TestMinter(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "it's bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := exectest.WriteScript(p, body); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// It would swallow the request, and prints what must go nowhere.
	gh := script("gh", `cat; echo gho_secret; echo gho_secret >&2; [ "$*" = 'auth token --hostname github.com --user work' ]`)
	mint := `echo "$0 $* $GH_CONFIG_DIR $GH_TOKEN$GITHUB_TOKEN $(cat)"`
	account, own := script("mint", mint), script("mint-own", mint)
	run := func(argv []string) (stdout, stderr string, err error) {
		var out, errb strings.Builder
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = []string{"PATH=/usr/bin:/bin", "GH_TOKEN=x", "GITHUB_TOKEN=y"}, strings.NewReader("asked"), &out, &errb
		err = cmd.Run()
		return strings.TrimSpace(out.String()), errb.String(), err
	}
	work := identitytest.LoggedIn(t, "work")
	withOwn := work
	withOwn.GitHubMinter = []string{own}
	for want, argv := range map[string][]string{
		account + " -r a b " + work.GHConfigDir + "  asked": work.Minter([]string{account, "-r", "a b"}, gh),
		own + "  " + work.GHConfigDir + "  asked":           withOwn.Minter([]string{account, "-r"}, gh),
	} {
		if out, stderr, err := run(argv); err != nil || out != want || stderr != "" {
			t.Errorf("minted %q, %q, %v, want %q", out, stderr, err, want)
		}
	}
	stale := work
	stale.GHConfigDir = filepath.Join(dir, "stale")
	identitytest.Login(t, stale.GHConfigDir, "gone")
	for want, argv := range map[string][]string{
		"identity work: gh has no token of gone": stale.Minter([]string{account}, gh),
		"does not exist":                         identity.Identity{Name: "out", GHConfigDir: filepath.Join(dir, "none")}.Minter([]string{account}, gh),
		"identity work: gh was not found":        work.Minter([]string{account}, ""),
	} {
		if out, stderr, err := run(argv); err == nil || out != "" || !strings.Contains(stderr, want) || strings.Contains(stderr, "gho_") {
			t.Errorf("minted %q, %q, %v, want only %q", out, stderr, err, want)
		}
	}
}

// git itself resolves the URL and the credential, over rewrites and a helper of the developer's own.
func TestGitReachesGitHubAsTheIdentity(t *testing.T) {
	t.Parallel()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(home, []byte("[credential]\n\thelper = \"!echo username=default; echo password=default #\"\n"+
		"[url \"git@github.com:\"]\n\tpushInsteadOf = https://github.com/\n\tinsteadOf = https://github.com/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Its path has a space and a quote, which the helper's line must survive.
	gh := filepath.Join(dir, "it's bin", "gh")
	if err := os.MkdirAll(filepath.Dir(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nif [ \"$*\" = 'auth token --hostname github.com --user work' ]; then echo gho_out; exit; fi\n[ \"$1 $2 $3\" = 'auth git-credential get' ] || exit 1\necho username=octo\necho \"password=$GH_CONFIG_DIR\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := []string{"PATH=" + filepath.Dir(git) + ":/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_GLOBAL=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=qm.kept", "GIT_CONFIG_VALUE_0=yes"}
	run := func(env []string, stdin string, args ...string) (string, error) {
		cmd := exec.Command(git, append([]string{"-C", dir}, args...)...)
		cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	work := identitytest.LoggedIn(t, "work")
	env := work.GitEnviron(base, gh, "acme/app")
	if got, err := run(env, "", "config", "qm.kept"); err != nil || got != "yes" {
		t.Errorf("the configuration the environment had: %q, %v", got, err)
	}
	if _, err := run(base, "", "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"https://github.com/acme/app", "git@github.com:acme/app.git", "ssh://git@github.com/acme/app.git",
		"ssh://git@github.com:22/acme/app.git", "ssh://git@ssh.github.com:443/acme/app.git"} {
		if _, err := run(base, "", "config", "remote.origin.url", from); err != nil {
			t.Fatal(err)
		}
		for _, push := range [][]string{{"remote", "get-url", "origin"}, {"remote", "get-url", "--push", "origin"}} {
			if got, err := run(env, "", push...); err != nil || !strings.HasPrefix(got, "https://github.com/acme/app") {
				t.Errorf("%s: %q = %q, %v, want HTTPS", from, push, got, err)
			}
		}
	}
	const ask = "protocol=https\nhost=github.com\n\n"
	got, err := run(env, ask, "credential", "fill")
	if err != nil || !strings.Contains(got, "username=octo") || !strings.Contains(got, "password="+work.GHConfigDir) {
		t.Errorf("credential = %q, %v, want the identity's", got, err)
	}
	if strings.Contains(got, "gho_out") {
		t.Errorf("the credential has what the check printed: %q", got)
	}
	// Nor is there one when gh lacks the login's own token, and would give the keyring's active one.
	stale := work
	stale.GHConfigDir = filepath.Join(dir, "stale")
	identitytest.Login(t, stale.GHConfigDir, "gone")
	if got, err := run(stale.GitEnviron(base, gh, "acme/app"), ask, "credential", "fill"); err == nil || strings.Contains(got, "password") {
		t.Errorf("credential with a token that is gone = %q, %v, want none", got, err)
	}
	// With no login there is none, and never the developer's.
	out := identity.Identity{Name: "out", GHConfigDir: filepath.Join(dir, "none")}
	if got, err := run(out.GitEnviron(base, gh, "acme/app"), ask, "credential", "fill"); err == nil || strings.Contains(got, "password") {
		t.Errorf("credential with no login = %q, %v, want none", got, err)
	}
}

// jj itself reads the values back, over the user's own.
func TestJJArgs(t *testing.T) {
	t.Parallel()
	jj, err := exec.LookPath("jj")
	if err != nil {
		t.Skip("no jj")
	}
	i := identity.Identity{Name: "work", UserName: `O"cto = <Cat>`, Email: "octo@acme.example", SigningKey: `ssh-ed25519 AAAA octo\key`}
	dir := t.TempDir()
	for key, want := range map[string]string{"user.name": i.UserName, "user.email": i.Email, "signing.key": i.SigningKey} {
		cmd := exec.Command(jj, append(i.JJArgs(), "config", "get", key)...)
		cmd.Dir, cmd.Env = dir, []string{"HOME=" + dir, "JJ_USER=default", "JJ_EMAIL=default@example.com"}
		if out, err := cmd.Output(); err != nil || strings.TrimSuffix(string(out), "\n") != want {
			t.Errorf("%s = %q, %v, want %q", key, out, err, want)
		}
	}
}

// Verify asks gh for the token of the login it names, and neither returns nor quotes it.
func TestVerify(t *testing.T) {
	t.Parallel()
	work := identitytest.LoggedIn(t, "work")
	var asked []string
	gh := func(err error) func(context.Context, ...string) ([]byte, error) {
		return func(_ context.Context, args ...string) ([]byte, error) {
			asked = args
			return []byte("gho_secret"), err
		}
	}
	if err := work.Verify(t.Context(), gh(nil)); err != nil {
		t.Error(err)
	}
	if want := []string{"auth", "token", "--hostname", "github.com", "--user", "work"}; !slices.Equal(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}
	if err := work.Verify(t.Context(), gh(errors.New("gho_secret"))); err == nil || !strings.Contains(err.Error(), "identity work: gh has no token of work") || strings.Contains(err.Error(), "gho_") {
		t.Errorf("Verify with no token = %v", err)
	}
	asked = nil
	if err := (identity.Identity{}).Verify(t.Context(), gh(nil)); err != nil || asked != nil {
		t.Errorf("the default identity: %v, asked %q", err, asked)
	}
}

// A remote no rewrite covers is not reached over GitHub's SSH, and another host is, by the developer's own command.
func TestGitRefusesGitHubOverSSH(t *testing.T) {
	t.Parallel()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	ran, ssh := filepath.Join(dir, "ran"), filepath.Join(dir, "my ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\necho \"$*\" >> '"+ran+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(config, []byte("[core]\n\tsshCommand = \"'"+ssh+"' -v\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"PATH=" + filepath.Dir(git) + ":/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1"}
	for name, from := range map[string][]string{
		"core.sshCommand": append(slices.Clone(base), "GIT_CONFIG_GLOBAL="+config),
		"GIT_SSH_COMMAND": append(slices.Clone(base), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_SSH_COMMAND='"+ssh+"' -v"),
		"GIT_SSH":         append(slices.Clone(base), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_SSH="+ssh),
	} {
		_ = os.Remove(ran)
		env := identitytest.LoggedIn(t, "work").GitEnviron(from, "", "acme/app")
		ls := func(url string) string {
			cmd := exec.Command(git, "ls-remote", url)
			cmd.Dir, cmd.Env = dir, env
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Errorf("%s: %s was reached", name, url)
			}
			return string(out)
		}
		for _, url := range []string{"org-12@github.com:acme/app", "ssh://me@ssh.github.com:443/acme/app", "ssh://github.com:2222/acme/app"} {
			if out := ls(url); !strings.Contains(out, "identity work: this remote reaches GitHub over SSH") {
				t.Errorf("%s: %s: %s", name, url, out)
			}
		}
		if b, err := os.ReadFile(ran); err == nil {
			t.Errorf("%s: ssh ran for GitHub: %s", name, b)
		}
		ls("git@github-work:acme/app")
		if b, err := os.ReadFile(ran); err != nil || strings.HasPrefix(string(b), "-v ") != (name != "GIT_SSH") || !strings.Contains(string(b), "git@github-work git-upload-pack") {
			t.Errorf("%s: ssh ran with %q, %v, want the alias by the developer's command", name, b, err)
		}
	}
}
