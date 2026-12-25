package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
)

func quotaLines(stdout string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		if strings.HasPrefix(line, "bosun: quota ") {
			out = append(out, line)
		}
	}
	return out
}

func TestTickQuotaOutput(t *testing.T) {
	t.Parallel()
	const secret = "sk-ant-oat-SECRET"
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	reset := now.Add(150 * time.Minute)
	keptJSON := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":20,"resets_at":%d}}}`, reset.Unix())

	const (
		claudeOnly   = `{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"}}}`
		claudeAndAgy = `{"rituals":[],"models":[{"name":"gem","channels":[{"harness":"agy","quota":{"account":"antigravity","pool":"Gemini Models"}},{"harness":"agy","quota":{"account":"antigravity","pool":"Claude and GPT models"}}]},{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"},"agy":{"kind":"antigravity","account":"antigravity"}}}`
		dispatchTOML = "[dispatch]\nmax = 4\n[projects.\"me/app\".dispatch]\nmax = 2\n"
		defaultGH    = `case "$*" in
  "api repos/me/app") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/me/app/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo '[]' ;;
esac
`
	)

	setup := func(t *testing.T, extraTOML, modelsJSON string, lookup map[string]string, usageURL string, keptAge *time.Duration) (string, host) {
		t.Helper()
		bin, home := t.TempDir(), t.TempDir()
		if keptAge != nil {
			dir := quota.CacheDir("", home)
			if err := quota.Record(dir, "claude", []byte(keptJSON), now.Add(-*keptAge)); err != nil {
				t.Fatal(err)
			}
		}
		gh := script(t, bin, "gh", defaultGH)
		wl := script(t, bin, "worklog", fmt.Sprintf(`case "$*" in
  *" projects "*) echo '{"default_accounts":["antigravity","claude"],"account_kinds":{"antigravity":"antigravity","claude":"claude"},"projects":[]}' ;;
  *" rituals "*) echo '%s' ;;
  *" read "*) echo '{"note":{"objectives":[],"projects":[{"repo":"me/app","parts":[]}]},"records":[]}' ;;
  *) echo '{}' ;;
esac
`, modelsJSON))
		cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
		toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n" + extraTOML
		if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		h := testHost(home)
		h.now = func() time.Time { return now }
		h.usage = usageURL
		h.lookPath = func(name string) (string, error) {
			if name == "gh" {
				return gh, nil
			}
			if p, ok := lookup[name]; ok {
				return p, nil
			}
			if filepath.IsAbs(name) {
				return name, nil
			}
			return "", errors.New("not found: " + name)
		}
		return cfgFile, h
	}

	t.Run("token_command succeeds and never prints the token or body", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":25,"resets_at":"2026-12-24T14:30:00Z"},"sentinel":"RESPONSE_BODY_MARKER"}`))
		}))
		t.Cleanup(srv.Close)
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"\n")
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, srv.URL, nil)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 || got[0] != "bosun: quota claude: token_command" {
			t.Errorf("quota lines = %q, want one token_command line;\nfull stdout:\n%s", got, out.String())
		}
		combined := out.String() + errb.String()
		for _, leak := range []string{secret, "SECRET", "RESPONSE_BODY_MARKER"} {
			if strings.Contains(combined, leak) {
				t.Errorf("output leaked %q:\n%s", leak, combined)
			}
		}
	})

	t.Run("token_command fails with HTTP 401 and kept reading stands in", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"` + secret + ` RESPONSE_BODY_MARKER"}`))
		}))
		t.Cleanup(srv.Close)
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"\n")
		age := 5 * time.Minute
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, srv.URL, &age)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 {
			t.Fatalf("quota lines = %q, want 1", got)
		}
		line := got[0]
		for _, want := range []string{"bosun: quota claude: kept reading (5m0s old)", "HTTP 401", "claude-token"} {
			if !strings.Contains(line, want) {
				t.Errorf("line = %q, want %q", line, want)
			}
		}
		combined := out.String() + errb.String()
		for _, leak := range []string{secret, "SECRET", "RESPONSE_BODY_MARKER"} {
			if strings.Contains(combined, leak) {
				t.Errorf("output leaked %q:\n%s", leak, combined)
			}
		}
	})

	t.Run("token_command exits non-zero printing token and kept reading stands in", func(t *testing.T) {
		t.Parallel()
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"; echo "+secret+" >&2; exit 1\n")
		age := 12 * time.Minute
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, "http://127.0.0.1:1", &age)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 {
			t.Fatalf("quota lines = %q, want 1", got)
		}
		line := got[0]
		for _, want := range []string{"bosun: quota claude: kept reading (12m0s old)", "exited non-zero", "claude-token"} {
			if !strings.Contains(line, want) {
				t.Errorf("line = %q, want %q", line, want)
			}
		}
		if strings.Contains(out.String()+errb.String(), "SECRET") {
			t.Errorf("output leaked token:\n%s\n%s", out.String(), errb.String())
		}
	})

	t.Run("token_command fails with stale kept reading reports age and both reasons", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"` + secret + `"}`))
		}))
		t.Cleanup(srv.Close)
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"\n")
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, srv.URL, nil)
		staleJSON := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":20,"resets_at":%d}}}`, now.Add(-time.Minute).Unix())
		if err := quota.Record(quota.CacheDir("", h.home), "claude", []byte(staleJSON), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 {
			t.Fatalf("quota lines = %q, want 1", got)
		}
		for _, want := range []string{"bosun: quota claude: kept reading (1h0m0s old)", "reset at", "HTTP 401"} {
			if !strings.Contains(got[0], want) {
				t.Errorf("line = %q, want %q", got[0], want)
			}
		}
		if strings.Contains(out.String()+errb.String(), "SECRET") {
			t.Errorf("output leaked token:\n%s\n%s", out.String(), errb.String())
		}
	})

	t.Run("token_command fails with no kept reading reports unknown and no token", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"` + secret + `"}`))
		}))
		t.Cleanup(srv.Close)
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"\n")
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, srv.URL, nil)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 {
			t.Fatalf("quota lines = %q, want 1", got)
		}
		for _, want := range []string{"bosun: quota claude: unknown;", "HTTP 403", "no reading kept"} {
			if !strings.Contains(got[0], want) {
				t.Errorf("line = %q, want %q", got[0], want)
			}
		}
		if strings.Contains(out.String()+errb.String(), "SECRET") {
			t.Errorf("output leaked token:\n%s\n%s", out.String(), errb.String())
		}
	})

	t.Run("failing usage_command and agy usage never print command output on quota line", func(t *testing.T) {
		t.Parallel()
		usage := script(t, t.TempDir(), "claude-usage", "echo CMD_STDOUT_SECRET; echo CMD_STDERR_SECRET >&2; exit 1\n")
		agy := script(t, t.TempDir(), "agy", "echo AGY_STDERR_SECRET >&2; exit 1\n")
		age := 7 * time.Minute
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\nusage_command = [\"claude-usage\"]\n",
			claudeAndAgy, map[string]string{"claude-usage": usage, "agy": agy}, "", &age)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		want := []string{
			"bosun: quota antigravity: unknown; agy usage failed: exited non-zero",
			"bosun: quota claude: kept reading (7m0s old); reading usage failed: claude-usage exited non-zero",
		}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("quota lines =\n%q\nwant:\n%q", got, want)
		}
		for _, line := range got {
			for _, leak := range []string{"CMD_STDOUT_SECRET", "CMD_STDERR_SECRET", "AGY_STDERR_SECRET"} {
				if strings.Contains(line, leak) {
					t.Errorf("quota line leaked %q: %q", leak, line)
				}
			}
		}
	})

	t.Run("malformed agy usage JSON never prints response values on quota line", func(t *testing.T) {
		t.Parallel()
		agy := script(t, t.TempDir(), "agy",
			`printf '{"command":{"name":"usage","data":{"groups":[{"name":"Claude and GPT models","buckets":[{"window":"5h","remaining_fraction":0.8,"reset_time":"AGY_JSON_SECRET"}]},{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":0.8,"reset_time":"AGY_JSON_SECRET"}]}]}}}'`+"\n")
		cfgFile, h := setup(t, dispatchTOML, claudeAndAgy, map[string]string{"agy": agy}, "", nil)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 2 || got[0] != "bosun: quota antigravity: unknown; agy usage: output could not be parsed" {
			t.Errorf("quota lines = %q", got)
		}
		for _, line := range got {
			if strings.Contains(line, "AGY_JSON_SECRET") {
				t.Errorf("quota line leaked JSON value: %q", line)
			}
		}
	})

	t.Run("fresh kept reading under 1m reports kept reading with age", func(t *testing.T) {
		t.Parallel()
		tok := script(t, t.TempDir(), "claude-token", "echo "+secret+"\n")
		age := 20 * time.Second
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\ntoken_command = [\"claude-token\"]\n",
			claudeOnly, map[string]string{"claude-token": tok}, "http://127.0.0.1:1", &age)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 || got[0] != "bosun: quota claude: kept reading (20s old)" {
			t.Errorf("quota lines = %q, want kept reading (20s old)", got)
		}
	})

	t.Run("usage_command and multi-pool agy usage report once per account", func(t *testing.T) {
		t.Parallel()
		usage := script(t, t.TempDir(), "claude-usage",
			fmt.Sprintf(`printf '{"rate_limits":{"five_hour":{"used_percentage":25,"resets_at":%d}},"extra":"CMD_OUT_MARKER"}'`, reset.Unix())+"\n")
		agy := script(t, t.TempDir(), "agy",
			fmt.Sprintf(`printf '{"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":0.8,"reset_time":%q}]},{"name":"Claude and GPT models","buckets":[{"window":"5h","remaining_fraction":0.9,"reset_time":%q}]}]}},"extra":"AGY_OUT_MARKER"}'`,
				reset.Format(time.RFC3339), reset.Format(time.RFC3339))+"\n")
		cfgFile, h := setup(t, dispatchTOML+"[account.claude]\nusage_command = [\"claude-usage\"]\n",
			claudeAndAgy, map[string]string{"claude-usage": usage, "agy": agy}, "", nil)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		want := []string{
			"bosun: quota antigravity: agy usage",
			"bosun: quota claude: usage_command",
		}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("quota lines =\n%q\nwant:\n%q", got, want)
		}
		combined := out.String() + errb.String()
		for _, leak := range []string{"CMD_OUT_MARKER", "AGY_OUT_MARKER"} {
			if strings.Contains(combined, leak) {
				t.Errorf("output leaked %q:\n%s", leak, combined)
			}
		}
	})

	t.Run("auto-merge-only tick reports accounts judged by pulse", func(t *testing.T) {
		t.Parallel()
		age := 3 * time.Minute
		autoMergeTOML := "[projects.\"me/app\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
		cfgFile, h := setup(t, autoMergeTOML, claudeOnly, nil, "", &age)
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		got := quotaLines(out.String())
		if len(got) != 1 || got[0] != "bosun: quota claude: kept reading (3m0s old)" {
			t.Errorf("quota lines = %q, want kept reading (3m0s old)", got)
		}
	})

	t.Run("probe firing writes nothing", func(t *testing.T) {
		t.Parallel()
		age := 3 * time.Minute
		paceTOML := "[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n" + dispatchTOML
		cfgFile, h := setup(t, paceTOML, claudeOnly, nil, "", &age)
		// First firing is a full tick.
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("first tick = %d: %s", code, errb.String())
		}
		if len(quotaLines(out.String())) != 1 {
			t.Fatalf("first tick quota lines = %q, want 1", quotaLines(out.String()))
		}
		// 30s later: probe does not run a full tick and writes nothing.
		h.now = func() time.Time { return now.Add(30 * time.Second) }
		out.Reset()
		errb.Reset()
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("probe = %d: %s", code, errb.String())
		}
		if out.Len() != 0 || errb.Len() != 0 {
			t.Errorf("probe wrote stdout=%q stderr=%q, want empty", out.String(), errb.String())
		}
	})
}
