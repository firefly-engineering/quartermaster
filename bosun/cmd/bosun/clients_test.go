package main

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

// script writes an executable of body in a directory of its own, and returns its path.
func script(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := exectest.WriteScript(p, body); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestWorklogClient: [worklog] command is run as it is when absolute, and looked up on PATH when a
// name, the default's when there is none.
func TestWorklogClient(t *testing.T) {
	t.Parallel()
	const body = `echo "{\"warnings\":[\"$0\"]}"` // says which executable ran
	onPath, named, absolute := script(t, "worklog", body), script(t, "wl", body), script(t, "worklog", body)
	for _, tt := range []struct {
		name, command string
		ran           string
		looked        []string
		err           string
	}{
		{name: "unset", ran: onPath, looked: []string{"worklog"}},
		{name: "a name", command: "wl", ran: named, looked: []string{"wl"}},
		{name: "an absolute path", command: absolute, ran: absolute},
		{name: "missing", command: "gone", looked: []string{"gone"}, err: "worklog: not found: gone"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var looked []string
			h := testHost("")
			h.lookPath = func(name string) (string, error) {
				looked = append(looked, name)
				if p, ok := map[string]string{"worklog": onPath, "wl": named}[name]; ok {
					return p, nil
				}
				return "", errors.New("not found: " + name)
			}
			var cfg config.Config
			cfg.Worklog.Command = tt.command
			wl, err := worklogClient(cfg, h)
			if !slices.Equal(looked, tt.looked) {
				t.Errorf("looked up %q, want %q", looked, tt.looked)
			}
			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("error = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			done, err := wl.Refresh(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(done.Warnings, []string{tt.ran}) {
				t.Errorf("ran %q, want %q", done.Warnings, tt.ran)
			}
		})
	}
}

// TestRunnerSaysStandardError: what a failing gh or worklog wrote on standard error is the error.
func TestRunnerSaysStandardError(t *testing.T) {
	t.Parallel()
	out, err := runner(script(t, "gh", "echo partial; echo \"boom $1\" >&2; exit 1"), nil)(t.Context(), "api")
	if err == nil || err.Error() != "boom api" || out != nil {
		t.Errorf("runner = %q, %v, want the error %q alone", out, err, "boom api")
	}
}

// TestLinearKeyErrorKeepsStandardOutputOut: a failing api_key_command's standard output may hold
// the key, so its error has the standard error only, also when that is empty.
func TestLinearKeyErrorKeepsStandardOutputOut(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"vault is locked", ""} {
		h := testHost("")
		path := script(t, "key", "echo lin_SECRET; printf '%s' '"+reason+"' >&2; exit 1")
		h.lookPath = func(string) (string, error) { return path, nil }
		cfg := config.Config{Linear: map[string]config.LinearWorkspace{"acme": {APIKeyCommand: []string{"key"}}}}
		_, err := linearKeys(cfg, h)["acme"](t.Context())
		if err == nil || !strings.HasSuffix(err.Error(), "exited non-zero: "+reason) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("error = %v, want the reason %q and no standard output", err, reason)
		}
	}
}

// TestQuotaMeter: the meter reads the cache under XDG_CACHE_HOME and judges by [quota].
func TestQuotaMeter(t *testing.T) {
	t.Parallel()
	h := testHost("/home/u")
	h.getenv = func(name string) string { return map[string]string{"XDG_CACHE_HOME": "/xdg"}[name] }
	m := quotaMeter(config.Config{Quota: config.Quota{PaceMargin: 0.25, Grace: 0.5}}, h)
	if want := quota.CacheDir("/xdg", ""); m.Dir != want {
		t.Errorf("Dir = %q, want %q", m.Dir, want)
	}
	if m.Margin != 0.25 || m.Grace != 0.5 {
		t.Errorf("Margin, Grace = %v, %v, want 0.25, 0.5", m.Margin, m.Grace)
	}
}

// TestJiraSitesKeepTheTokenOut: a failing api_token_command names its site, and nothing it printed on
// either stream, which may hold the token.
func TestJiraSitesKeepTheTokenOut(t *testing.T) {
	t.Parallel()
	h := testHost("")
	fails := script(t, "token", "echo ATATT_SECRET; echo ATATT_SECRET >&2; exit 3")
	works := script(t, "works", "echo ATATT_OK")
	h.lookPath = func(name string) (string, error) {
		return map[string]string{"fails": fails, "works": works}[name], nil
	}
	sites := jiraSites(config.Config{Jira: map[string]config.JiraSite{
		"acme":  {Email: "ann@example.com", APITokenCommand: []string{"fails"}},
		"other": {Email: "ann@example.com", APITokenCommand: []string{"works"}},
	}}, h)
	if _, err := sites["acme"].Token(t.Context()); err == nil || !strings.Contains(err.Error(), "jira.acme") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want the site named and none of the output", err)
	}
	if token, err := sites["other"].Token(t.Context()); err != nil || token != "ATATT_OK" || sites["other"].URL != "https://other.atlassian.net" {
		t.Errorf("token %q, %v, at %s", token, err, sites["other"].URL)
	}
}
