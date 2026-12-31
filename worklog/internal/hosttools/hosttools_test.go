package hosttools

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
)

// echo is a program that prints its arguments, then its environment.
func echo(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "echo")
	if err := exectest.WriteScript(p, `case "$*" in *fail) exit 3 ;; esac
echo "args: $*"; /usr/bin/env`); err != nil {
		t.Fatal(err)
	}
	return p
}

// The default identity's programs run with the arguments and the environment they always had.
func TestUnderDefault(t *testing.T) {
	t.Parallel()
	p, env := echo(t), []string{"GH_TOKEN=t", "A=b"}
	got := Programs{JJ: p, Git: p, GH: p}.Under(identity.Identity{}, env, "o/r")
	plain := Program(p, env)
	want, err := plain(t.Context(), "", "x", "y")
	if err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]Exec{"jj": got.JJ, "git": got.Git, "gh": got.GH} {
		if out, err := run(t.Context(), "", "x", "y"); err != nil || string(out) != string(want) {
			t.Errorf("%s: %s, %v, want %s", name, out, err, want)
		}
	}
	if !slices.Equal(got.Env, env) || got.For("o/r").Identity.Name != "" {
		t.Errorf("env %q, identity %+v", got.Env, got.Identity)
	}
}

// The programs of one project give those of another in turn, never their own.
func TestForOfFor(t *testing.T) {
	t.Parallel()
	all := Tools{ForProject: func(repo string) Tools { return Tools{Identity: identity.Identity{Name: repo}} }}
	if got := all.For("a/r").For("b/r").Identity.Name; got != "b/r" {
		t.Errorf("the programs are %s's, want b/r's", got)
	}
}

// Under an identity, gh has its directory and no token, jj its name, email and key, and neither says more in an
// error than it did; with no login, gh does not run.
func TestUnderIdentity(t *testing.T) {
	t.Parallel()
	p, who := echo(t), identitytest.LoggedIn(t, "work")
	got := Programs{JJ: p, Git: p, GH: p}.Under(who, []string{"GH_TOKEN=t", "A=b"}, "o/r")
	for name, run := range map[string]Exec{"jj": got.JJ, "git": got.Git, "gh": got.GH} {
		out, err := run(t.Context(), "", "x")
		if err != nil {
			t.Fatal(err)
		}
		if s := string(out); !strings.Contains(s, "GH_CONFIG_DIR="+who.GHConfigDir+"\n") || strings.Contains(s, "GH_TOKEN") || !strings.Contains(s, "A=b") {
			t.Errorf("%s ran with %s", name, s)
		}
	}
	out, _ := got.JJ(t.Context(), "", "x")
	if first, _, _ := strings.Cut(string(out), "\n"); first != `args: --config user.name="Octo work" --config user.email="octo@work.example" --config signing.key="key-work" x` {
		t.Errorf("jj ran with %s", first)
	}
	if _, err := got.JJ(t.Context(), "", "fail"); err == nil || strings.Contains(err.Error(), "octo@") {
		t.Errorf("error %v, want jj's own command alone", err)
	}
	who.GHConfigDir = filepath.Join(t.TempDir(), "gone")
	if out, err := (Programs{GH: p}).Under(who, nil, "o/r").GH(t.Context(), "", "x"); err == nil || !strings.Contains(err.Error(), "identity work") || out != nil {
		t.Errorf("gh with no login: %s, %v", out, err)
	}
}

// A program that asks nobody anything has no terminal and is told so, over what its environment says; the
// others run as they always did. It ends with its context, whatever it started.
func TestUnasking(t *testing.T) {
	t.Parallel()
	p := echo(t)
	run := Program(p, []string{"GIT_ASKPASS=/ask", "A=b"})
	plain, err := run(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := run(Unasking(t.Context()), "")
	if err != nil {
		t.Fatal(err)
	}
	if s := string(plain); !strings.Contains(s, "GIT_ASKPASS=/ask\n") || strings.Contains(s, "GIT_TERMINAL_PROMPT") {
		t.Errorf("ran with %s", s)
	}
	for _, want := range []string{"GIT_ASKPASS=\n", "GIT_TERMINAL_PROMPT=0\n", "SSH_ASKPASS_REQUIRE=never\n", "A=b\n"} {
		if s := string(quiet); !strings.Contains(s, want) || strings.Contains(s, "/ask") {
			t.Errorf("ran with %s, want %q", s, want)
		}
	}

	sleeper := filepath.Join(t.TempDir(), "sleeper")
	if err := exectest.WriteScript(sleeper, "if (: </dev/tty) 2>/dev/null; then echo terminal >&2; exit 1; fi\n/bin/sleep 60 &\nwait"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := Program(sleeper, nil)(Unasking(ctx), ""); err == nil || strings.Contains(err.Error(), "terminal") {
		t.Errorf("err %v, want it killed", err)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("it took %s to end", took)
	}
}
