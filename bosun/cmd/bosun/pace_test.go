package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTickPace fires the timer against a [pace] table with an injected clock, through a fake gh
// and a fake worklog: each step says which firing runs a full tick, and why.
func TestTickPace(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	file := func(name string) string { return filepath.Join(bin, name) }
	put := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const (
		quiet  = `{"applied":[]}`
		merged = `{"applied":[{}]}`
		plenty = `{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000}}}`
		low    = `{"resources":{"core":{"limit":5000,"remaining":100,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000}}}`
	)
	put(file("reports"), `{"reports":{}}`)
	put(file("refresh"), quiet)
	put(file("budget"), plenty)
	wake := filepath.Join(stateDir(home), "wake")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+file("calls")+`
case "$*" in
  "api rate_limit") cat `+file("budget")+` ;;
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	// A wake written while the tick runs: the refresh writes it when asked to.
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+file("calls")+`
case "$*" in
  "reports "*) cat `+file("reports")+` ;;
  *" refresh {}")
    if [ -f `+file("wake-during")+` ]; then rm `+file("wake-during")+`; echo x > `+wake+`; fi
    cat `+file("refresh")+` ;;
  *) echo '{"note":{"projects":[{"repo":"o/r","parts":[]}]}}' ;;
esac
`)
	cfgFile := file("bosun.toml")
	put(cfgFile, "[worklog]\ncommand = \""+wl+"\"\nconfig = \"/w/worklog.toml\"\n"+
		"[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n"+
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n")
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("not found: " + name)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }

	// fire moves the clock by after, fires the timer and checks the reason of the full tick, ""
	// for a firing that runs none.
	fire := func(step string, after time.Duration, reason string) {
		t.Helper()
		now = now.Add(after)
		_ = os.Remove(file("calls"))
		code, out, errb := tickWithin([]string{"tick", "--config", cfgFile}, h, lockGrace)
		if code != 0 {
			t.Fatalf("%s: tick = %d: %s", step, code, errb)
		}
		calls, err := os.ReadFile(file("calls"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if reason == "" {
			if out != "" || errb != "" {
				t.Errorf("%s: want nothing printed, got %q %q", step, out, errb)
			}
			if strings.Contains(string(calls), "gh ") || strings.Contains(string(calls), " note ") {
				t.Errorf("%s: want only the probe's calls, got:\n%s", step, calls)
			}
			return
		}
		first, _, _ := strings.Cut(out, "\n")
		if !strings.HasPrefix(first, "tick-start ") || !strings.HasSuffix(first, " reason="+reason) {
			t.Errorf("%s: first line = %q, want reason=%s", step, first, reason)
		}
	}

	fire("the first firing", 0, "idle")
	fire("idle, 30s on", 30*time.Second, "")
	fire("idle, 300s on", 270*time.Second, "idle")

	put(file("refresh"), merged)
	fire("the tick that sees a merge", 5*time.Minute, "idle")
	put(file("refresh"), quiet)
	fire("active, 30s on", 30*time.Second, "")
	fire("active, 60s on", 30*time.Second, "active")
	fire("still active", time.Minute, "active")
	fire("the hold is over", 14*time.Minute, "idle")
	fire("idle again", time.Minute, "")

	put(wake, "x")
	put(file("wake-during"), "x")
	fire("a wake", time.Second, "wake")
	fire("a wake written during that tick", time.Second, "wake")
	if _, err := os.Stat(wake); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the wake was not cleared: %v", err)
	}
	fire("the wake is served", time.Second, "")

	put(file("reports"), `{"reports":{"r-1":"h1"}}`)
	fire("a new report", time.Second, "report")
	fire("the same report", time.Second, "")

	put(file("budget"), low)
	put(wake, "x")
	fire("a wake under a low budget", time.Second, "wake")
	fire("low budget, an active interval on", time.Minute, "")
	fire("low budget, the idle interval on", 4*time.Minute, "idle")
}
