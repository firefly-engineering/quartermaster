package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dash"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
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
	cfg, flags, _, err := configFlags("dash", args, io.Discard, h)
	if err != nil {
		t.Fatal(err)
	}
	return dashOptions(cfg, flags, h)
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

// The dashboard passes --config when it was given one, and always passes --vault with the repo it
// loaded, as absolute paths, to every action it runs, answers included.
func TestDashPassesConfigAndVaultFlags(t *testing.T) {
	t.Parallel()
	h, repo := dashHost(t, "exit 0\n")
	other := dashVault(t)
	relRepo := filepath.Join(h.cwd, "rel-repo")
	if err := os.MkdirAll(filepath.Join(relRepo, "notes", "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	homeRepo := filepath.Join(h.home, "home-repo")
	if err := os.MkdirAll(filepath.Join(homeRepo, "worklog", "items"), 0o755); err != nil {
		t.Fatal(err)
	}
	relCfg := filepath.Join(h.cwd, "other.toml")
	if err := os.WriteFile(relCfg, []byte("[vault]\nrepo = "+strconv.Quote(other)+"\ndir = \"notes\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		args      []string
		wantFlags config.Flags
		wantVault string
	}{
		{"no flag", nil, config.Flags{Vault: repo}, filepath.Join(repo, "worklog")},
		{"relative --vault", []string{"--vault", "rel-repo"}, config.Flags{Vault: relRepo}, filepath.Join(relRepo, "worklog")},
		{"tilde --vault", []string{"--vault", "~/home-repo"}, config.Flags{Vault: homeRepo}, filepath.Join(homeRepo, "worklog")},
		{"relative --config", []string{"--config", "other.toml"}, config.Flags{Config: relCfg, Vault: other}, filepath.Join(other, "notes")},
		{"relative --config and --vault", []string{"--config", "other.toml", "--vault", "rel-repo"}, config.Flags{Config: relCfg, Vault: relRepo}, filepath.Join(relRepo, "notes")},
	} {
		o := dashOf(t, h, tc.args...)
		if o.Flags != tc.wantFlags || o.Vault != tc.wantVault {
			t.Errorf("%s: flags %+v vault %q, want %+v %q", tc.name, o.Flags, o.Vault, tc.wantFlags, tc.wantVault)
		}
	}

	// Every action of a dashboard started with --config and --vault carries them, answers included.
	o := dashOf(t, h, "--config", "other.toml", "--vault", "rel-repo")
	vault := filepath.Join(relRepo, "notes")
	for _, tc := range []struct {
		verb viewmodel.Verb
		text string
		want []string
	}{
		{viewmodel.VerbSend, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7"}},
		{viewmodel.VerbDiscuss, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7"}},
		{viewmodel.VerbReview, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7"}},
		{viewmodel.VerbJump, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7"}},
		{viewmodel.VerbRitual, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7"}},
		{viewmodel.VerbSendBack, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7--send-back"}},
		{viewmodel.VerbPublishAnyway, "", []string{"send", "--config", relCfg, "--vault", relRepo, vault, "2026-10-19", "web-7--publish-anyway"}},
		{viewmodel.VerbAnswer, "use b", []string{"note", "--config", relCfg, "--vault", relRepo, "transition", `{"date":"2026-10-19","item":"web-7","summary":"answer: use b","to":"WAITING"}`}},
	} {
		got, err := viewmodel.Action{Verb: tc.verb, ID: "web-7"}.Command(o.Vault, o.Flags, "2026-10-19", tc.text)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, %v; want %q", tc.verb, got, err, tc.want)
		}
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
