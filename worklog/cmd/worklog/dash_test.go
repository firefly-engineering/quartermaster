package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dash"
)

// With no terminal, `dash` prints the view once and exits; a vault that is not there fails it.
func TestDashPrintsWithNoTerminal(t *testing.T) {
	t.Parallel()
	h := testHost(t)
	items := filepath.Join(h.cwd, "repo", "worklog", "items")
	if err := os.MkdirAll(items, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(items, "a.md"), []byte("---\nstate: TODO\nkind: decision\ntitle: Pick one\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"dash", "--vault", "repo"}, &out, &errb, h)
	if code != 0 || errb.Len() != 0 || !strings.HasPrefix(out.String(), "Pulse: quick unblock\n") || !strings.Contains(out.String(), "Pick one  [discuss]\n") {
		t.Errorf("code %d, stderr %q, stdout:\n%s", code, errb.String(), out.String())
	}
	out.Reset()
	if code := run([]string{"dash", "--vault", "none"}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "worklog dash: ") {
		t.Errorf("no vault: code %d, stderr %q, stdout %q", code, errb.String(), out.String())
	}
	if code := run([]string{"dash", "extra"}, &out, &errb, h); code != 2 {
		t.Errorf("an argument: code %d", code)
	}
}

// dashHost is a host whose default config names the vault of the repo it returns, with one record,
// and whose worklog is a script.
func dashHost(t *testing.T, script string) (h host, repo string) {
	t.Helper()
	h = testHost(t)
	h.exe = filepath.Join(t.TempDir(), "worklog")
	h.environ = []string{"MARK=set"}
	if err := exectest.WriteScript(h.exe, script); err != nil {
		t.Fatal(err)
	}
	repo = dashVault(t)
	writeConfig(t, h, repo)
	return h, repo
}

func dashVault(t *testing.T) (repo string) {
	t.Helper()
	repo = t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "worklog", "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	return repo
}

// writeConfig makes h's default config name the vault of repo; more follows it in the file.
func writeConfig(t *testing.T, h host, repo string, more ...string) {
	t.Helper()
	path := defaultConfigPath(h.getenv, h.home)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte("[vault]\nrepo = "+strconv.Quote(repo)+"\n"+strings.Join(more, "")), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// dashOf is the options of `worklog dash` with args.
func dashOf(t *testing.T, h host, args ...string) dash.Options {
	t.Helper()
	cfg, _, err := configFlags("dash", args, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	return dashOptions(cfg, h)
}

// An action runs this worklog with its arguments and nothing on its standard input; a failure is
// what it wrote to standard error.
func TestDashRunsThisWorklog(t *testing.T) {
	t.Parallel()
	h, repo := dashHost(t, "if [ \"$1\" = fail ]; then echo out; echo why >&2; exit 1; fi\n[ \"$1\" != silent ] || exit 1\necho \"$# $1 $4 $MARK [$(/bin/cat)]\"; echo noise >&2\n")
	o := dashOf(t, h)
	if want := filepath.Join(repo, "worklog"); o.Vault != want {
		t.Errorf("vault %s, want %s", o.Vault, want)
	}
	if out, err := o.Command([]string{"send", "/v", "2026-10-19", "a b"}); err != nil || out != "4 send a b set []\n" {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := o.Command([]string{"fail"}); err == nil || err.Error() != "why" {
		t.Errorf("a failure: %v", err)
	}
	if _, err := o.Command([]string{"silent"}); err == nil || err.Error() == "" {
		t.Errorf("a silent failure: %v", err)
	}
	h.exe = ""
	if _, err := dashOf(t, h).Command([]string{"send"}); err == nil {
		t.Error("no executable: no error")
	}
}

// The commands write to the default config's vault, so no action is invoked on another: one named by
// --vault or --config, or left behind by a config changed while the dashboard is up.
func TestDashActsOnTheConfiguredVaultAlone(t *testing.T) {
	t.Parallel()
	h, repo := dashHost(t, "exit 0\n")
	other := dashVault(t)
	file := func(repo string) string {
		p := filepath.Join(t.TempDir(), "worklog.toml")
		if err := os.WriteFile(p, []byte("[vault]\nrepo = "+strconv.Quote(repo)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link, linked := filepath.Join(t.TempDir(), "link"), filepath.Join(t.TempDir(), "linked.toml")
	if err := errors.Join(os.Symlink(repo, link), os.Symlink(defaultConfigPath(h.getenv, h.home), linked)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		ok   bool
		note bool // that the actions run by another config than the one shown
	}{
		{"no flag", nil, true, false},
		{"--vault, the same", []string{"--vault", link}, true, false},
		{"--config, the default file", []string{"--config", linked}, true, false},
		{"--config, the same vault", []string{"--config", file(repo)}, true, true},
		{"--vault, another", []string{"--vault", other}, false, false},
		{"--config, another vault", []string{"--config", file(other)}, false, true},
	} {
		o := dashOf(t, h, tc.args...)
		if err := o.Invocable(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := strings.Contains(o.Note, defaultConfigPath(h.getenv, h.home)); got != tc.note {
			t.Errorf("%s: note %q", tc.name, o.Note)
		}
	}
	o := dashOf(t, h)
	writeConfig(t, h, other)
	if err := o.Invocable(); err == nil || !strings.Contains(err.Error(), other) {
		t.Errorf("the config changed: %v", err)
	}
	if err := os.Remove(defaultConfigPath(h.getenv, h.home)); err != nil {
		t.Fatal(err)
	}
	if err := o.Invocable(); err == nil {
		t.Error("no config: no error")
	}
}

func TestDashEditor(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "an editor")
	if err := exectest.WriteScript(bin, "printf '%s|' \"$MARK\" \"$@\"\n"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		visual, editor, want string
	}{
		{"", "", ""},
		{" ", "'" + bin + "' -w", "set|-w|/a file|"},
		{"'" + bin + "' --title 'two words'", "false", "set|--title|two words|/a file|"},
	} {
		h := testHost(t)
		h.environ = []string{"MARK=set"}
		h.getenv = func(k string) string { return map[string]string{"VISUAL": tc.visual, "EDITOR": tc.editor}[k] }
		run := editor(h)
		if run == nil {
			if tc.want != "" {
				t.Errorf("%q %q: no editor", tc.visual, tc.editor)
			}
			continue
		}
		if out, err := run("/a file").Output(); err != nil || string(out) != tc.want {
			t.Errorf("%q %q: %q, %v, want %q", tc.visual, tc.editor, out, err, tc.want)
		}
	}
}
