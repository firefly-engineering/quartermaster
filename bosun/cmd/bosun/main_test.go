package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
)

func testHost(home string) host {
	return host{getenv: func(string) string { return "" }, home: home}
}

func TestVersion(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if code := run([]string{"version"}, &out, &out, testHost("")); code != 0 || out.String() != "dev\n" {
		t.Fatalf("version = %d %q", code, out.String())
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"nope"}, {"version", "x"}, {"tick", "x"}} {
		var out bytes.Buffer
		if code := run(args, &out, &out, testHost("")); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}
}

// lockGrace bounds how long a test waits for a pass lock that was released. The lock is the open
// file's flock, which fork shares: while a parallel test forks a child (to run a fake gh), that
// child holds a copy of every descriptor open at the fork, a released lock's included, until it
// execs, a few milliseconds. A pass that finds the lock busy then does nothing, as it should, so a
// test that needs the lock back or a second tick to run waits that out rather than race it.
const lockGrace = 5 * time.Second

// lockWithin is pass.Lock, retried for as long as it answers busy, up to grace.
func lockWithin(path string, grace time.Duration) (func(), error) {
	deadline := time.Now().Add(grace)
	for {
		release, err := pass.Lock(path)
		if !errors.Is(err, pass.ErrBusy) || time.Now().After(deadline) {
			return release, err
		}
		time.Sleep(time.Millisecond)
	}
}

// tickWithin runs the tick, again while it reports another pass running, up to grace (see lockGrace).
func tickWithin(args []string, h host, grace time.Duration) (code int, out, errb string) {
	deadline := time.Now().Add(grace)
	for {
		var o, e bytes.Buffer
		code = run(args, &o, &e, h)
		if !strings.Contains(o.String(), "another pass is running") || time.Now().After(deadline) {
			return code, o.String(), e.String()
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTickTakesAndReleasesLock(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, testHost(home)); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	lockPath := filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock")
	release, err := lockWithin(lockPath, lockGrace)
	if err != nil {
		t.Fatalf("lock not released after tick: %v", err)
	}
	release()
}

func TestTickWhileAnotherPassRuns(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	release, err := pass.Lock(filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, testHost(home)); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "another pass is running") {
		t.Fatalf("stdout = %q, want it to say another pass is running", out.String())
	}
}

func TestTickMarksStartAndEnd(t *testing.T) {
	t.Parallel()
	cest := time.FixedZone("CEST", 2*3600)
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, cest) // 2026-12-23T08:00:00Z
	pid := os.Getpid()
	wantStart := fmt.Sprintf("tick-start 2026-12-23T08:00:00Z pid=%d", pid)

	clock := func(step time.Duration) func() time.Time {
		calls := 0
		return func() time.Time {
			calls++
			if calls == 1 {
				return t0
			}
			return t0.Add(step)
		}
	}

	t.Run("clean tick", func(t *testing.T) {
		t.Parallel()
		h := testHost(t.TempDir())
		h.now = clock(4 * time.Second)
		var out, errb bytes.Buffer
		code := run([]string{"tick"}, &out, &errb, h)
		if code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		want := []string{
			wantStart,
			"tick-end 2026-12-23T08:00:04Z duration=4s exit=0",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("stdout lines =\n%q\nwant:\n%q", lines, want)
		}
		if errb.Len() != 0 {
			t.Errorf("stderr = %q, want empty", errb.String())
		}
	})

	t.Run("failed pass", func(t *testing.T) {
		t.Parallel()
		bin, home := t.TempDir(), t.TempDir()
		badGH := script(t, bin, "gh", "echo boom >&2; exit 1\n")
		wl := script(t, bin, "worklog", `echo '{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}'
`)
		cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
		toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n" +
			"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
		if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		h := testHost(home)
		h.now = clock(2500 * time.Millisecond)
		h.lookPath = func(name string) (string, error) {
			if name == "gh" {
				return badGH, nil
			}
			return "", errors.New("not found: " + name)
		}
		// Combined writer mirrors tick.log, where stdout and stderr land in one file.
		var combined bytes.Buffer
		code := run([]string{"tick", "--config", cfgFile}, &combined, &combined, h)
		if code != 1 {
			t.Fatalf("tick = %d, want 1:\n%s", code, combined.String())
		}
		lines := strings.Split(strings.TrimSuffix(combined.String(), "\n"), "\n")
		if len(lines) < 3 {
			t.Fatalf("expected start, error and end lines, got:\n%q", lines)
		}
		if lines[0] != wantStart {
			t.Errorf("first line = %q, want %q", lines[0], wantStart)
		}
		wantEnd := "tick-end 2026-12-23T08:00:02Z duration=2.5s exit=1"
		if lines[len(lines)-1] != wantEnd {
			t.Errorf("last line = %q, want %q", lines[len(lines)-1], wantEnd)
		}
		middle := strings.Join(lines[1:len(lines)-1], "\n")
		if !strings.Contains(middle, "bosun tick:") || !strings.Contains(middle, "auto-merge o/r") {
			t.Errorf("middle lines = %q, want pass failure", middle)
		}
	})

	t.Run("lock held", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		release, err := pass.Lock(filepath.Join(home, ".local/share/quartermaster/bosun/pass.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		h := testHost(home)
		h.now = clock(50 * time.Millisecond)
		var out, errb bytes.Buffer
		code := run([]string{"tick"}, &out, &errb, h)
		if code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		want := []string{
			wantStart,
			"bosun: another pass is running; nothing to do",
			"tick-end 2026-12-23T08:00:00Z duration=50ms exit=0",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("stdout lines =\n%q\nwant:\n%q", lines, want)
		}
	})
}

func TestTickConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	bad := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(bad, []byte("bogus = 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", bad}, &out, &errb, testHost(home)); code != 1 || !strings.Contains(errb.String(), "unknown key bogus") {
		t.Fatalf("tick = %d %q, want 1 and an unknown key", code, errb.String())
	}
	if code := run([]string{"tick"}, &out, &errb, host{getenv: func(string) string { return "" }}); code != 1 {
		t.Fatalf("tick without home = %d, want 1", code)
	}
}

// TestTickRefusesLinearInBosunToml: the Linear team is declared in worklog.toml, so the old key
// fails the load and names the new home.
func TestTickRefusesLinearInBosunToml(t *testing.T) {
	t.Parallel()
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(cfgFile, []byte("[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, testHost(t.TempDir())); code != 1 ||
		!strings.Contains(errb.String(), "linear: moved to worklog.toml") {
		t.Fatalf("tick = %d %q, want 1 naming worklog.toml", code, errb.String())
	}
}

// TestTickLinearFromWorklogFails: a worklog that cannot give the projects' Linear mapping fails
// every pass, which reports each project, rather than running them with a wrong mapping.
func TestTickLinearFromWorklogFails(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	wl := script(t, bin, "worklog", `case "$*" in
  "note --no-wake projects {}") echo 'unknown verb' >&2; exit 1 ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(t.TempDir())
	h.lookPath = func(name string) (string, error) {
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "worklog note projects") {
		t.Fatalf("tick = %d %q, want 1 naming the worklog's verb", code, errb.String())
	}
}

func TestDefaultConfigPath(t *testing.T) {
	t.Parallel()
	env := func(v string) func(string) string { return func(string) string { return v } }
	for _, tt := range []struct{ xdg, home, want string }{
		{"/x", "/h", "/x/quartermaster/bosun.toml"},
		{"", "/h", "/h/.config/quartermaster/bosun.toml"},
		{"rel", "/h", "/h/.config/quartermaster/bosun.toml"},
		{"", "", ""},
	} {
		if got := defaultConfigPath(env(tt.xdg), tt.home); got != tt.want {
			t.Errorf("defaultConfigPath(%q, %q) = %q, want %q", tt.xdg, tt.home, got, tt.want)
		}
	}
}

// withoutActiveCall drops the lines of calls that are the tick's `worklog note active`, which
// names every declared project, opted in or not, so Projects.md lists them all.
func withoutActiveCall(calls string) string {
	var keep []string
	for _, l := range strings.Split(calls, "\n") {
		if !strings.Contains(l, " note --no-wake --config /w/worklog.toml active ") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

// ghPreamble makes a fake gh answer the conditional reads the ETag cache sends: `api -i ...`
// runs as `api ...`, behind the status line and blank line `-i` prints, with no ETag. The
// script's own case patterns and its log therefore see the plain call.
const ghPreamble = `if [ "$1 $2" = "api -i" ]; then shift 2; set -- api "$@"; printf 'HTTP/2.0 200 OK\r\n\r\n'; fi
`

// script writes an executable shell script into dir and returns its path. A gh gets ghPreamble.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	if name == "gh" {
		body = ghPreamble + body
	}
	p := filepath.Join(dir, name)
	if err := exectest.WriteScript(p, body); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestTickRunsMergePass runs the merge pass for a project with a policy, through a fake gh and
// a fake worklog on disk: no real GitHub, no merge, no vault.
func TestTickRunsMergePass(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
echo '{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}'
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n[projects.\"o/skipped\"]\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"worklog note --no-wake --config /w/worklog.toml read {}", "gh api repos/o/r\n"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if strings.Contains(withoutActiveCall(string(calls)), "skipped") {
		t.Errorf("a project with no policy was touched:\n%s", calls)
	}

	// A failing project is reported and makes the tick fail.
	bad := script(t, bin, "gh", "echo boom >&2; exit 1\n")
	h.lookPath = func(string) (string, error) { return bad, nil }
	// A second tick gets its own state directory: a child another parallel test forks between its
	// fork and exec holds a copy of every descriptor, so the first tick's released lock can still
	// look held for a moment.
	h.home = t.TempDir()
	errb.Reset()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "auto-merge o/r") {
		t.Fatalf("tick = %d %q, want 1 naming the project", code, errb.String())
	}
	// The failure is also an item of Decisions for you, upserted through the worklog.
	calls, err = os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"id":"bosun-error-o-r"`, `"repo":"o/r"`, `"kind":"event"`, "bosun's auto-merge pass failed for o/r"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}

	// A worklog that cannot write the note: the event goes to the output, and the tick still ends
	// with the pass's failure alone.
	refuse := script(t, bin, "worklog", `case "$*" in
  *" item "*) echo "vault locked" >&2; exit 1 ;;
  *) echo '{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}' ;;
esac
`)
	cfg2 := filepath.Join(t.TempDir(), "bosun.toml")
	toml2 := strings.Replace(toml, wl, refuse, 1)
	if err := os.WriteFile(cfg2, []byte(toml2), 0o644); err != nil {
		t.Fatal(err)
	}
	h.home = t.TempDir()
	out.Reset()
	errb.Reset()
	if code := run([]string{"tick", "--config", cfg2}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "auto-merge o/r") ||
		!strings.Contains(errb.String(), "vault locked") || !strings.Contains(out.String(), "bosun: event ^bosun-error-o-r: bosun's auto-merge pass failed for o/r") {
		t.Fatalf("tick = %d, out %q, err %q", code, out.String(), errb.String())
	}
}

// TestTickKeepsETags runs two ticks through a fake gh that gives the repo read an ETag and answers
// 304 to it: the first tick stores the ETag in the state directory, the second sends it and is
// served the kept body, so the pass still reads the default branch.
func TestTickKeepsETags(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh-etag", `echo "gh $*" >> `+log+`
case "$*" in
  "api -i repos/o/r") printf 'HTTP/2.0 200 OK\r\nEtag: W/"1"\r\n\r\n{"default_branch":"main"}\n' ;;
  "api -i -H If-None-Match: W/\"1\" repos/o/r") printf 'HTTP/2.0 304 Not Modified\r\n\r\n'; echo 'gh: HTTP 304' >&2; exit 1 ;;
  "api -i --paginate repos/o/r/pulls?state=open&per_page=100") printf 'HTTP/2.0 200 OK\r\n\r\n[]\n' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo '{"note":{"projects":[{"repo":"o/r","parts":[],"remains":null}]}}'
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("not found: " + name)
	}
	for i := range 2 {
		if code, _, errb := tickWithin([]string{"tick", "--config", cfgFile}, h, lockGrace); code != 0 {
			t.Fatalf("tick %d = %d: %s", i, code, errb)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), `gh api -i -H If-None-Match: W/"1" repos/o/r`) {
		t.Errorf("the second tick sent no If-None-Match:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(stateDir(home), ghcache.File)); err != nil {
		t.Errorf("no cache in the state directory: %v", err)
	}
}

// TestTickWithoutPolicyLooksNothingUp needs neither gh nor the worklog.
func TestTickWithoutPolicyLooksNothingUp(t *testing.T) {
	t.Parallel()
	h := testHost(t.TempDir())
	h.lookPath = func(name string) (string, error) { return "", errors.New("looked up " + name) }
	var out, errb bytes.Buffer
	if code := run([]string{"tick"}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
}

// TestTickRunsDispatchPass runs the dispatch pass for a GitHub project and a Linear one, through
// a fake gh, a fake worklog and a fake Linear on disk and in process: nothing real is read or
// started. The merge pass, with no policy, looks up nothing.
func TestTickRunsDispatchPass(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "issue list -R o/web --label ready-for-agent --state open --limit 200 --json number,title,body,url,labels,assignees,blockedBy,parent")
    echo '[{"number":5,"title":"Fix it","body":"","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}],"assignees":[]}]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  "note --no-wake --config /w/worklog.toml projects {}") echo '{"projects":[{"repo":"o/web"},{"repo":"o/lin","linear":{"team":"acme/ENG"}},{"repo":"o/off"}]}' ;;
  "note --no-wake --config /w/worklog.toml record "*) echo '{"record":null}' ;;
  "note --no-wake --config /w/worklog.toml item "*'"ref":"o/web#5"'*) echo '{"record":{"id":"web-5","state":"TODO","kind":"issue"}}' ;;
  "note --no-wake --config /w/worklog.toml item "*'"ref":"acme/ENG-3"'*) echo '{"record":{"id":"acme-eng-3","state":"TODO","kind":"issue"}}' ;;
  *) echo '{}' ;;
esac
`)
	key := script(t, bin, "key", "echo lin_key_for_test\n")
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = w.Write([]byte(`{"data":{"issues":{"nodes":[{"number":3,"title":"Lin","description":"","url":"https://linear.app/acme/issue/ENG-3",` +
			`"priority":1,"project":{"name":"P"},"labels":{"nodes":[{"name":"ready-for-agent"}]},"assignee":null}]}}}`))
	}))
	t.Cleanup(srv.Close)

	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
		"[linear.acme]\napi_key_command = [\"" + key + "\"]\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n" +
		"[projects.\"o/lin\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n" +
		"[projects.\"o/off\"]\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.linear = srv.URL
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) { // what exec.LookPath does with a path
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"worklog note --no-wake --config /w/worklog.toml item ", `"ref":"o/web#5"`,
		"worklog note --no-wake --config /w/worklog.toml dispatch {\"item\":\"web-5\",\"mode\":\"fresh\",\"unattended\":true}",
		`"ref":"acme/ENG-3"`, "dispatch {\"item\":\"acme-eng-3\",\"mode\":\"fresh\",\"unattended\":true}",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if !slices.Equal(auth, []string{"lin_key_for_test"}) {
		t.Errorf("Linear saw Authorization %q, want the key the command printed, once", auth)
	}
	if _, err := os.Stat(filepath.Join(stateDir(home), stale.File)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale state with no stale_after: %v", err)
	}
	if strings.Contains(withoutActiveCall(string(calls)), "off") || strings.Contains(out.String()+errb.String(), "lin_key_for_test") {
		t.Errorf("an unopted project was touched, or the key was printed:\n%s\n%s%s", calls, &out, &errb)
	}
	if !strings.Contains(out.String(), "o/web#5: dispatched ^web-5 in o/web") {
		t.Errorf("stdout = %q", out.String())
	}

	// A project whose issues cannot be listed is reported, makes the tick fail, and does not
	// stop the other.
	h.lookPath = func(name string) (string, error) {
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name) // no gh
	}
	errb.Reset()
	// A second tick gets its own state directory: a child another parallel test forks between its
	// fork and exec holds a copy of every descriptor, so the first tick's released lock can still
	// look held for a moment.
	h.home = t.TempDir()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 1 || !strings.Contains(errb.String(), "o/web: gh is not available") {
		t.Fatalf("tick = %d %q, want 1 naming the project", code, errb.String())
	}
}

// TestTickUnblocks runs the unblock step through a fake gh and a fake worklog: an IN_REVIEW item
// whose PR has a red check is dispatched fresh with an instruction naming it, and the evidence is
// written into a Part. No rex is on PATH, so the worklog's own guard stands alone.
func TestTickUnblocks(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "issue list -R o/web --label ready-for-agent --state open --limit 200 --json number,title,body,url,labels,assignees,blockedBy,parent") echo '[]' ;;
  "api --paginate repos/o/web/pulls?state=open&per_page=100")
    echo '[{"number":9,"html_url":"https://github.com/o/web/pull/9","draft":false,"labels":[],"head":{"ref":"issue-5","sha":"s1","repo":{"full_name":"o/web"}},"base":{"ref":"main"}}]' ;;
  "api --paginate repos/o/web/commits/s1/check-runs?per_page=100") echo '{"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}' ;;
  "api repos/o/web/commits/s1/status") echo '{"statuses":[]}' ;;
  "api --paginate repos/o/web/pulls/9/comments?per_page=100") echo '[]' ;;
  "api --paginate repos/o/web/pulls/9/reviews?per_page=100") echo '[]' ;;
  "api --paginate repos/o/web/issues/9/comments?per_page=100") echo '[]' ;;
  "api repos/o/web/pulls/9") echo '{"mergeable":true}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[{"repo":"o/web","parts":[{"n":1,"kind":"Human session","title":"x","icon":"✅","body":""}]}]},"records":[{"id":"web-5","kind":"issue","repo":"o/web","state":"IN_REVIEW","ref":"o/web#5","dispatch":{"pane":"s/b","ws":"/w/o/web/issue-5"}}]}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"item":"web-5"`, `"mode":"fresh"`, "lint", `"title":"Unblocked"`, "- web-5 check `lint` @ s1"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if !strings.Contains(out.String(), "unblocked ^web-5") {
		t.Errorf("stdout = %q", out.String())
	}
}

// TestTickRituals: the rituals are checked first, a due one holds back what it covers, a failing
// check holds back everything and fails the tick, and the merge pass runs in every case.
func TestTickRituals(t *testing.T) {
	t.Parallel()
	const issue = `echo '[{"number":5,"title":"Fix it","body":"","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}],"assignees":[]}]'`
	tests := []struct {
		name     string
		rituals  string // the script's reply to `rituals`
		wantCode int
		dispatch bool
		stdout   string
		stderr   string
	}{
		{"a ritual that is fine", `echo '{"rituals":[{"name":"vpn","scope":"global","due":false}],"models":[{"name":"m","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"m"}}'`, 0, true, "dispatched ^web-5", ""},
		{"a global ritual is due", `echo '{"rituals":[{"name":"vpn","scope":"global","due":true,"why":"check failed: down"}],"models":[{"name":"m","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"m"}}'`,
			0, false, "ritual vpn (global) is due: check failed: down", ""},
		{"a project ritual is due", `echo '{"rituals":[{"name":"gcloud","scope":"project:o/web","due":true}],"models":[{"name":"m","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"m"}}'`,
			0, false, "o/web: held back: ritual gcloud (project:o/web) is due", ""},
		{"a harness ritual is due", `echo '{"rituals":[{"name":"login","scope":"harness:claude","due":true}],"models":[{"name":"m","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"m"}}'`,
			0, false, "ritual login (harness:claude) is due", ""},
		{"the check fails", `echo "no such ritual check" >&2; exit 1`, 1, false, "", "nothing is dispatched this tick"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bin, home := t.TempDir(), t.TempDir()
			log := filepath.Join(bin, "calls")
			gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "issue list -R o/web --label ready-for-agent --state open --limit 200 --json number,title,body,url,labels,assignees,blockedBy,parent") `+issue+` ;;
  "api repos/o/m") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/m/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
			wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml rituals {}") `+tt.rituals+` ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[{"repo":"o/m","parts":[],"remains":null}]}}' ;;
  "note --no-wake --config /w/worklog.toml record "*) echo '{"record":null}' ;;
  "note --no-wake --config /w/worklog.toml item "*) echo '{"record":{"id":"web-5","state":"TODO","kind":"issue"}}' ;;
  *) echo '{}' ;;
esac
`)
			cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
			toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
				"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n" +
				"[projects.\"o/m\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
			if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
				t.Fatal(err)
			}
			h := testHost(home)
			h.lookPath = func(name string) (string, error) {
				if name == "gh" {
					return gh, nil
				}
				if filepath.IsAbs(name) {
					return name, nil
				}
				return "", errors.New("not found: " + name)
			}
			var out, errb bytes.Buffer
			if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != tt.wantCode {
				t.Fatalf("tick = %d: %s", code, errb.String())
			}
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(calls), "gh api repos/o/m\n") {
				t.Errorf("the merge pass did not run:\n%s", calls)
			}
			if got := strings.Contains(string(calls), `"mode":"fresh"`); got != tt.dispatch {
				t.Errorf("dispatched = %v, want %v:\n%s", got, tt.dispatch, calls)
			}
			if !strings.Contains(out.String(), tt.stdout) || !strings.Contains(errb.String(), tt.stderr) {
				t.Errorf("stdout %q, stderr %q", out.String(), errb.String())
			}
		})
	}
}

// firstTier is a tier of the worklog skill.
func firstTier(t *testing.T) string {
	t.Helper()
	tiers, err := skills.Tiers()
	if err != nil || len(tiers) == 0 {
		t.Fatalf("tiers %v, %v", tiers, err)
	}
	return tiers[0]
}

// TestTickMergePassReadsLinearIssue holds a Linear-dispatched PR whose Linear issue has
// no-automerge, through a fake gh, a fake worklog and a fake Linear: the merge pass reads the
// issue with the workspace's key and the PR's branch mapped by the project's linear.team.
func TestTickMergePassReadsLinearIssue(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	gh := script(t, bin, "gh", `case "$*" in
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100")
    echo '[{"number":1,"html_url":"https://github.com/o/r/pull/1","draft":false,"labels":[],"head":{"ref":"eng-5","sha":"sha1","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]' ;;
  "api repos/o/r/pulls/1") echo '{"mergeable":true,"draft":false,"additions":1,"deletions":1,"changed_files":1}' ;;
  "api --paginate repos/o/r/pulls/1/files?per_page=100") echo '[{"filename":"a.go"}]' ;;
  "api --paginate repos/o/r/commits/sha1/check-runs?per_page=100") echo '{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}' ;;
  "api repos/o/r/commits/sha1/status") echo '{"statuses":[]}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `case "$*" in
  "note --no-wake projects {}") echo '{"projects":[{"repo":"o/r","linear":{"team":"acme/ENG"}}]}' ;;
  *) echo '{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"eng-5","repo":"o/r","dispatch":{"ws":"/w/eng-5"}}]}' ;;
esac
`)
	key := script(t, bin, "key", "echo lin_key_for_test\n")
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":{"issue":{"title":"t","description":"","url":"u","priority":0,"project":null,"state":{"type":"started"},"labels":{"nodes":[{"name":"no-automerge"}]}}}}`))
	}))
	t.Cleanup(srv.Close)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[linear.acme]\napi_key_command = [\"" + key + "\"]\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.linear = srv.URL
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "#1 no-automerge: its issue has the label") {
		t.Errorf("stdout = %q, want the stack held for its Linear issue's label", out.String())
	}
	if !slices.Equal(auth, []string{"lin_key_for_test"}) {
		t.Errorf("Linear saw Authorization %q, want the key once", auth)
	}
}

// privateConfig writes a bosun.toml for o/r with a private tracker on remote priv, checked out at
// the returned path, and a fake git giving origin and priv the URLs given.
func privateConfig(t *testing.T, originURL, privURL string) (cfgFile, checkout string, h host) {
	t.Helper()
	return privateConfigRemotes(t, originURL, privURL, "origin priv")
}

// privateConfigRemotes is privateConfig with a checkout whose remotes are the names in remotes.
// The checkout is where bosun derives it: <projects.root>/o/r.
func privateConfigRemotes(t *testing.T, originURL, privURL, remotes string) (cfgFile, checkout string, h host) {
	t.Helper()
	bin, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	checkout = filepath.Join(root, "o", "r")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	git := script(t, bin, "git", `case "$*" in
  "-C `+checkout+` remote") for r in `+remotes+`; do echo $r; done ;;
  "-C `+checkout+` remote get-url origin") echo '`+originURL+`' ;;
  "-C `+checkout+` remote get-url priv") echo '`+privURL+`' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	bw := script(t, bin, "bw", `echo "$(pwd) $*" >> `+filepath.Join(bin, "calls")+"\n")
	cfgFile = filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[projects]\nroot = \"" + root + "\"\n[projects.\"o/r\"]\nprivate = { remote = \"priv\" }\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h = testHost(home)
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "git":
			return git, nil
		case "bw":
			return bw, nil
		}
		return "", errors.New("not found: " + name)
	}
	return cfgFile, checkout, h
}

// TestTickPrivateRemoteURL refuses, once the config is loaded, a private remote with origin's URL.
func TestTickPrivateRemoteURL(t *testing.T) {
	t.Parallel()
	cfgFile, _, h := privateConfig(t, "git@h:o/r.git", "git@h:o/r.git")
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 1 ||
		!strings.Contains(errb.String(), `projects."o/r".private`) || !strings.Contains(errb.String(), "origin's URL") {
		t.Fatalf("tick = %d %q", code, errb.String())
	}
	cfgFile, _, h = privateConfig(t, "git@h:o/r.git", "git@h:o/r-private.git")
	out.Reset()
	errb.Reset()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("distinct URLs: tick = %d %q", code, errb.String())
	}
}

// TestBeadworkWiring builds the private tracker over bw run in the project's checkout, syncing
// around a read; with no private project there is none.
func TestBeadworkWiring(t *testing.T) {
	t.Parallel()
	cfgFile, checkout, h := privateConfig(t, "a", "b")
	cfg, err := config.Load(config.Options{Home: h.home, Config: cfgFile})
	if err != nil {
		t.Fatal(err)
	}
	bw := beadwork(cfg, h)
	if bw == nil {
		t.Fatal("no beadwork tracker for a project with a private remote")
	}
	if _, err := bw.Ready(t.Context(), "o/r", tracker.Filter{}); err == nil {
		t.Fatal("the fake bw prints no JSON: want the read to fail after its sync")
	}
	bwPath, _ := h.lookPath("bw")
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(bwPath), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.EvalSymlinks(checkout)
	if got, want := strings.Fields(string(calls)), []string{wd, "sync", wd, "ready", "--json"}; !slices.Equal(got, want) {
		t.Errorf("bw calls %q, want %q", got, want)
	}
	if beadwork(config.Config{}, h) != nil {
		t.Error("a beadwork tracker with no private project")
	}
}

// TestTickPrivateRemoteMissing turns a project's private tracker off, with a warning on the
// pass's output, when its remote is not one of the checkout's: the tick still succeeds.
func TestTickPrivateRemoteMissing(t *testing.T) {
	t.Parallel()
	cfgFile, checkout, h := privateConfigRemotes(t, "git@h:o/r.git", "git@h:o/r-private.git", "origin")
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d %q", code, errb.String())
	}
	want := `o/r: private remote "priv" does not exist in ` + checkout + `, so its private tracker is off`
	if !strings.Contains(out.String(), want) {
		t.Errorf("output %q, want %q", out.String(), want)
	}
	cfg, err := config.Load(config.Options{Home: h.home, Config: cfgFile})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivate(t.Context(), &cfg, h, &out); err != nil {
		t.Fatal(err)
	}
	if cfg.Projects["o/r"].Private != nil || cfg.PrivateOff["o/r"] == "" {
		t.Errorf("config = %+v", cfg)
	}
	if beadwork(cfg, h) != nil {
		t.Error("a beadwork tracker for a project whose private tracker is off")
	}
}

// TestTickMergePassReadsPrivateTask wires the merge pass to the private tracker: a PR whose
// branch is a task id is held for the task's no-automerge label, read with bw in the project's checkout.
func TestTickMergePassReadsPrivateTask(t *testing.T) {
	t.Parallel()
	cfgFile, checkout, h := privateConfig(t, "git@h:o/r.git", "git@h:o/r-private.git")
	bin := t.TempDir()
	gh := script(t, bin, "gh", `case "$*" in
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100")
    echo '[{"number":1,"html_url":"https://github.com/o/r/pull/1","draft":false,"labels":[],"head":{"ref":"bw-a1b2","sha":"sha1","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]' ;;
  "api repos/o/r/pulls/1") echo '{"mergeable":true,"draft":false,"additions":1,"deletions":1,"changed_files":1}' ;;
  "api --paginate repos/o/r/pulls/1/files?per_page=100") echo '[{"filename":"a.go"}]' ;;
  "api --paginate repos/o/r/commits/sha1/check-runs?per_page=100") echo '{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}' ;;
  "api repos/o/r/commits/sha1/status") echo '{"statuses":[]}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo '{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"bw-a1b2","repo":"o/r","dispatch":{"ws":"/w/bw-a1b2"}}]}'
`)
	bw := script(t, bin, "bw", `case "$1" in
  sync) ;;
  show) echo '{"id":"bw-a1b2","title":"t","status":"open","labels":["no-automerge"]}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	git, _ := h.lookPath("git")
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "git":
			return git, nil
		case "gh":
			return gh, nil
		case "bw":
			return bw, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[projects]\nroot = \"" + filepath.Dir(filepath.Dir(checkout)) + "\"\n[projects.\"o/r\"]\nprivate = { remote = \"priv\" }\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "#1 no-automerge: its issue has the label") {
		t.Errorf("stdout = %q, want the stack held for its private task's label", out.String())
	}
}

// wildcardHost is a tick over projects."o/*" and projects."bad/*" with an explicit "p/web", through
// a fake gh and a fake worklog: gh lists o's repos (web, api, a checkout-less one) and fails for
// bad. Only /r/o/web and /r/o/api and /r/p/web have a checkout.
func wildcardHost(t *testing.T) (cfgFile string, h host, calls string) {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	calls = filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+calls+`
case "$*" in
  "repo list o --no-archived --limit 1000 --json nameWithOwner")
    echo '[{"nameWithOwner":"o/web"},{"nameWithOwner":"o/api"},{"nameWithOwner":"o/nocheckout"},{"nameWithOwner":"o/off"}]' ;;
  "repo list bad "*) echo "HTTP 404" >&2; exit 1 ;;
  "api --paginate search/issues?advanced_search=true&per_page=100&q=user%3Ao+"*)
    echo '{"total_count":2,"items":[{"number":5,"title":"Fix it","body":"","html_url":"https://github.com/o/web/issues/5","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository_url":"https://api.github.com/repos/o/web"},{"number":9,"title":"No checkout","body":"","html_url":"https://github.com/o/nocheckout/issues/9","state":"open","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository_url":"https://api.github.com/repos/o/nocheckout"}]}' ;;
  "issue list -R "*) echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+calls+`
case "$*" in
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile = filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n[projects]\nroot = \"/r\"\n" +
		"[projects.\"o/*\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 1\n" +
		"[projects.\"bad/*\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 1\n" +
		"[projects.\"p/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 1\n" +
		"[projects.\"o/off\"]\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h = testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	h.isDir = func(p string) bool {
		return slices.Contains([]string{"/r/o/web", "/r/o/api", "/r/o/off", "/r/p/web"}, p)
	}
	return cfgFile, h, calls
}

func TestTickWildcardProjects(t *testing.T) {
	t.Parallel()
	cfgFile, h, calls := wildcardHost(t)
	var out, errb bytes.Buffer
	code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h)
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	// bad/* fails its listing: the tick fails naming it, and the other projects still ran.
	if code != 1 || !strings.Contains(errb.String(), `projects."bad/*"`) {
		t.Errorf("tick = %d %q, want 1 naming bad/*", code, errb.String())
	}
	for _, want := range []string{"gh repo list o --no-archived", "api --paginate search/issues?advanced_search=true&per_page=100&q=user%3Ao+", "issue list -R p/web", `"ref":"o/web#5"`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("calls lack %q:\n%s", want, log)
		}
	}
	if strings.Count(string(log), "search/issues?") != 1 || strings.Contains(string(log), "issue list -R o/") {
		t.Errorf("want one search of o and no per-repo list of its repos:\n%s", log)
	}
	if strings.Contains(string(log), "nocheckout#9") || strings.Contains(string(log), "nocheckout-9") {
		t.Errorf("a repo with no checkout was dispatched in:\n%s", log)
	}
	if !strings.Contains(out.String(), "bosun: o/nocheckout: no checkout at /r/o/nocheckout") {
		t.Errorf("stdout lacks the checkout warning: %q", out.String())
	}
	if !strings.Contains(string(log), `"repo":"bad/*"`) || !strings.Contains(string(log), "repo listing") {
		t.Errorf("the listing failure was not raised as an event:\n%s", log)
	}
}

func TestTickWithoutWildcardsListsNoRepos(t *testing.T) {
	t.Parallel()
	cfgFile, h, calls := wildcardHost(t)
	b, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.NewReplacer("[projects.\"o/*\".dispatch]", "[projects.\"o/x\".dispatch]", "[projects.\"bad/*\".dispatch]", "[projects.\"bad/x\".dispatch]")
	if err := os.WriteFile(cfgFile, []byte(plain.Replace(string(b))), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	run([]string{"tick", "--config", cfgFile}, &out, &errb, h)
	if log, _ := os.ReadFile(calls); strings.Contains(string(log), "repo list") {
		t.Errorf("repos were listed with no wildcard:\n%s", log)
	}
}

// TestDispatchPassKeepsReadyState runs the dispatch pass twice with a fixed clock: the first lists
// in full and leaves ready.json in the state directory, the second asks GitHub for the changes
// since the first's start, five minutes before it.
func TestDispatchPassKeepsReadyState(t *testing.T) {
	t.Parallel()
	bin, home, state := t.TempDir(), t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "issue list -R o/web --label ready-for-agent --state open"*|"issue list -R o/web --state all"*)
    echo '[{"number":5,"title":"Fix it","body":"","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}],"assignees":[],"state":"OPEN"}]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `case "$*" in
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Home: home, Config: cfgFile})
	if err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("not found: " + name)
	}
	t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{t0, t0.Add(time.Hour)} {
		h.now = func() time.Time { return now }
		var out bytes.Buffer
		if err := dispatchPass(t.Context(), cfg, &out, h, events.Discard, state, nil, nil, nil, func() {}, quotaMeter(cfg, h)); err != nil {
			t.Fatalf("%v\n%s", err, &out)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "ready.json")); err != nil {
		t.Error(err)
	}
	calls, _ := os.ReadFile(log)
	var lists []string
	for _, l := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(l, "gh issue list") {
			lists = append(lists, l)
		}
	}
	if len(lists) != 2 || !strings.Contains(lists[0], "--state open") || strings.Contains(lists[0], "updated:") ||
		!strings.Contains(lists[1], "--state all") || !strings.Contains(lists[1], "--search updated:>=2026-12-19T07:55:00Z") {
		t.Errorf("lists:\n%s", strings.Join(lists, "\n"))
	}
}

// TestTickHoldsPassesBelowBudgetFloor reads the rate-limit budget through a fake gh: below the
// floor no pass calls GitHub, one line is printed and one event is raised into the note; once the
// budget has recovered the passes run again and the event closes.
func TestTickHoldsPassesBelowBudgetFloor(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	budget := filepath.Join(bin, "budget.json")
	const low = `{"resources":{"core":{"limit":5000,"remaining":100,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000},"search":{"limit":30,"remaining":30,"reset":1800000000}}}`
	const ok = `{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000},"search":{"limit":30,"remaining":30,"reset":1800000000}}}`
	gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "api rate_limit") cat `+budget+` ;;
  "api repos/o/r") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/r/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
echo '{"note":{"projects":[{"repo":"o/r","parts":[]}]},"records":[{"id":"bosun-budget","kind":"event","title":"bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes","state":"TODO"}]}'
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n" +
		"[projects.\"o/r\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(t.TempDir())
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		return "", errors.New("looked up " + name)
	}

	if err := os.WriteFile(budget, []byte(low), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "GitHub rate-limit budget is low (core 100/5000 left") || !strings.Contains(out.String(), "skipping the auto-merge, refresh pass(es)") {
		t.Errorf("stdout = %q, want the one line saying the pass is skipped", out.String())
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "gh api repos/") || strings.Contains(string(calls), "gh api --paginate") {
		t.Errorf("a pass called GitHub below the floor:\n%s", calls)
	}
	if strings.Contains(string(calls), " refresh {}") {
		t.Errorf("the refresh ran below the floor:\n%s", calls)
	}
	if n := strings.Count(string(calls), `item {"id":"bosun-budget","title":"`); n != 1 {
		t.Errorf("the event was upserted %d times, want once, naming no project:\n%s", n, calls)
	}
	if strings.Contains(string(calls), `"id":"bosun-budget","repo":"o/r"`) {
		t.Errorf("the event named a project:\n%s", calls)
	}

	// The budget has recovered: the passes run, and the open event closes.
	if err := os.WriteFile(budget, []byte(ok), 0o644); err != nil {
		t.Fatal(err)
	}
	h.home = t.TempDir()
	out.Reset()
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, _ = os.ReadFile(log)
	for _, want := range []string{"gh api repos/o/r\n", `"id":"bosun-budget"`, `"to":"DONE"`, "cleared: GitHub's rate-limit budget recovered"} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}

	// A floor of 0 reads no budget.
	if err := os.WriteFile(budget, []byte(low), 0o644); err != nil {
		t.Fatal(err)
	}
	off := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(off, []byte(toml+"[github]\nbudget_floor = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.home = t.TempDir()
	if err := os.WriteFile(log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"tick", "--config", off}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "rate_limit") || !strings.Contains(string(calls), "gh api repos/o/r") {
		t.Errorf("budget_floor = 0 still checked the budget, or held the pass:\n%s", calls)
	}
}

// TestTickRefreshes runs the worklog's refresh once, first, before the merge pass: a refresh that
// fails is an event and fails the tick, and the passes still run. It needs no journal, so a day with no note is not a case.
func TestTickRefreshes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		refresh  string // the fake worklog's reply to `refresh`
		wantCode int
		stdout   string
		stderr   string
		event    bool // the failure is written into the note
	}{
		{"a refresh that changes things", `echo '{"applied":[{"id":"a"},{"id":"b"}],"skipped_items":[],"warnings":["a tab waits on its guard"]}'`,
			0, "refreshed the note: 2 change(s)", "", false},
		{"a refresh that holds a publish", `echo '{"applied":[],"skipped_items":[{"item":"quartermaster-486","reason":"publish held: signing failed: Couldn'\''t sign message (signer): agent refused operation; retried next refresh"}],"held":[{"item":"quartermaster-486","ref":"o/m#486","reason":"signing failed: Couldn'\''t sign message (signer): agent refused operation"}]}'`,
			0, "bosun: refresh: quartermaster-486: publish held: signing failed: Couldn't sign message (signer): agent refused operation\n", "", false},
		{"a refresh that changes nothing", `echo '{"applied":[],"skipped_items":[{"id":"a"}]}'`, 0, "", "", false},
		{"a failing refresh", `echo "gh exploded" >&2; exit 1`, 1, "", "refresh: worklog note refresh", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bin, home := t.TempDir(), t.TempDir()
			log := filepath.Join(bin, "calls")
			gh := script(t, bin, "gh", `echo "gh $*" >> `+log+`
case "$*" in
  "api repos/o/m") echo '{"default_branch":"main"}' ;;
  "api --paginate repos/o/m/pulls?state=open&per_page=100") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
			wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml refresh {}") `+tt.refresh+` ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[{"repo":"o/m","parts":[],"remains":null}]}}' ;;
  *) echo '{}' ;;
esac
`)
			cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
			toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[projects.\"o/m\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
			if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
				t.Fatal(err)
			}
			h := testHost(home)
			h.lookPath = func(name string) (string, error) {
				if name == "gh" {
					return gh, nil
				}
				return "", errors.New("not found: " + name)
			}
			code, out, errb := tickWithin([]string{"tick", "--config", cfgFile}, h, lockGrace)
			if code != tt.wantCode || !strings.Contains(out, tt.stdout) || !strings.Contains(errb, tt.stderr) {
				t.Fatalf("tick = %d, stdout %q, stderr %q", code, out, errb)
			}
			b, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(strings.TrimSpace(string(b)), "\n")
			refreshAt, mergeAt, refreshes := -1, -1, 0
			for i, c := range calls {
				if strings.HasSuffix(c, " refresh {}") {
					refreshAt, refreshes = i, refreshes+1
				}
				if c == "gh api repos/o/m" && mergeAt < 0 {
					mergeAt = i
				}
			}
			if refreshes != 1 || mergeAt < 0 || refreshAt > mergeAt {
				t.Errorf("refresh ran %d time(s) at %d, the merge pass at %d:\n%s", refreshes, refreshAt, mergeAt, b)
			}
			wrote := strings.Contains(string(b), "bosun could not refresh the note")
			if wrote != tt.event {
				t.Errorf("event written = %v, want %v:\n%s", wrote, tt.event, b)
			}
		})
	}
}

// TestTickPacesQuota holds the picks of a tier whose one channel draws on an antigravity pool ahead
// of pace, read through a fake agy, and writes its event; a pool on pace dispatches (ADR 0024).
func TestTickPacesQuota(t *testing.T) {
	t.Parallel()
	const issue = `echo '[{"number":5,"title":"Fix it","body":"","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}],"assignees":[]}]'`
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	// A 5h window that resets in 2.5h: half of it has elapsed.
	usage := func(remaining string) string {
		return `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":` + remaining +
			`,"reset_time":"` + now.Add(150*time.Minute).Format(time.RFC3339) + `"}]}]}}}`
	}
	for _, tt := range []struct {
		name      string
		remaining string
		dispatch  bool
	}{{"ahead of pace", "0.2", false}, {"on pace", "0.8", true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bin, home := t.TempDir(), t.TempDir()
			log := filepath.Join(bin, "calls")
			gh := script(t, bin, "gh", `case "$*" in
  "issue list -R o/web --label ready-for-agent --state open --limit 200 --json number,title,body,url,labels,assignees,blockedBy,parent") `+issue+` ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`)
			agy := script(t, bin, "agy", `[ "$*" = "usage --json" ] || exit 1
echo '`+usage(tt.remaining)+`'
`)
			wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml rituals {}") echo '{"rituals":[],"models":[{"name":"m","channels":[{"harness":"agy","quota":{"account":"antigravity","pool":"Gemini Models"}}]}],"tier_minimum":{"default":"m"},"harnesses":{"agy":{"kind":"antigravity","account":"antigravity"}}}' ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  "note --no-wake --config /w/worklog.toml record "*) echo '{"record":null}' ;;
  "note --no-wake --config /w/worklog.toml item "*) echo '{"record":{"id":"web-5","state":"TODO","kind":"issue"}}' ;;
  *) echo '{}' ;;
esac
`)
			cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
			toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
				"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n"
			if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
				t.Fatal(err)
			}
			h := testHost(home)
			h.now = func() time.Time { return now }
			h.lookPath = func(name string) (string, error) {
				switch name {
				case "gh":
					return gh, nil
				case "agy":
					return agy, nil
				}
				if filepath.IsAbs(name) {
					return name, nil
				}
				return "", errors.New("not found: " + name)
			}
			var out, errb bytes.Buffer
			if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
				t.Fatalf("tick = %d: %s", code, errb.String())
			}
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(calls), `"mode":"fresh"`); got != tt.dispatch {
				t.Errorf("dispatched = %v, want %v:\n%s", got, tt.dispatch, calls)
			}
			// The project's tier accepts the one model, whose one channel is on agy; the event is written only
			// when the account is ahead of pace.
			if got := strings.Contains(string(calls), "bosun-quota-antigravity"); got == tt.dispatch {
				t.Errorf("event written = %v, dispatched %v:\n%s", got, tt.dispatch, calls)
			}
		})
	}
}

// The last step of a tick tells the worklog the cap and each configured account's budget, once,
// after the passes; a config with no pass does not look the worklog up.
func TestTickWritesThePulse(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `echo '[]'
`)
	agy := script(t, bin, "agy", `echo '{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":0.75,"reset_time":"`+
		now.Add(150*time.Minute).Format(time.RFC3339)+`"}]}]}}}'
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake --config /w/worklog.toml rituals {}") echo '{"rituals":[],"models":[{"name":"m","channels":[{"harness":"agy","quota":{"account":"gem","pool":"Gemini Models"}},{"harness":"claude","quota":{"account":"work"}}]}],"tier_minimum":{"default":"m"},"harnesses":{"agy":{"kind":"antigravity","account":"gem"},"claude":{"kind":"claude","account":"work"}}}' ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"note":{"objectives":[],"projects":[]}}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\nconfig = \"/w/worklog.toml\"\n[dispatch]\nmax = 4\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.now = func() time.Time { return now }
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "gh":
			return gh, nil
		case "agy":
			return agy, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	last := lines[len(lines)-1]
	const want = `worklog note --no-wake --config /w/worklog.toml pulse {"cap":4,"budgets":[` +
		`{"account":"gem","pool":"Gemini Models","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]},` +
		`{"account":"work","unknown":"no reading kept: pipe the status line into ` + "`worklog quota record --account work`" + `"}]}`
	if last != want {
		t.Errorf("the tick's last worklog call:\n%s\nwant:\n%s", last, want)
	}
	if n := strings.Count(string(calls), " pulse "); n != 1 {
		t.Errorf("%d pulse calls, want 1:\n%s", n, calls)
	}
}

// TestTickPerimeterFromWorklog verifies end-to-end that `bosun tick` takes each project's
// perimeter (including `<owner>/*` wildcards and `default_accounts`) from `worklog note projects`
// and holds a fenced project when its own account is over pace even though an outside account is
// on pace.
func TestTickPerimeterFromWorklog(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	bin, home := t.TempDir(), t.TempDir()
	cacheDir := quota.CacheDir("", home)
	record := func(acct string, used float64) {
		in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%g,"resets_at":%d}}}`, used*100, now.Add(150*time.Minute).Unix())
		if err := quota.Record(cacheDir, acct, []byte(in), now); err != nil {
			t.Fatal(err)
		}
	}
	// claude is on pace (10% used); reserved work is ahead of pace (90% used).
	record("claude", 0.1)
	record("work", 0.9)

	log := filepath.Join(bin, "calls")
	gh := script(t, bin, "gh", `case "$*" in
  *"work/app"*) echo '[{"number":1,"title":"Work task","url":"https://github.com/work/app/issues/1","state":"OPEN","labels":[{"name":"ready-for-agent"}]}]' ;;
  *"me/app"*) echo '[{"number":2,"title":"Personal task","url":"https://github.com/me/app/issues/2","state":"OPEN","labels":[{"name":"ready-for-agent"}]}]' ;;
  *) echo '[]' ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  *" projects "*) echo '{"default_accounts":["claude"],"projects":[{"repo":"work/*","accounts":["work"]}]}' ;;
  *" rituals "*) echo '{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}},{"harness":"claude-work","quota":{"account":"work"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"},"claude-work":{"kind":"claude","account":"work"}}}' ;;
  *" read "*) echo '{"note":{"objectives":[],"projects":[]},"records":[]}' ;;
  *" item "*) echo '{"record":{"id":"app-2","state":"TODO","kind":"issue","repo":"me/app","ref":"me/app#2"}}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n[dispatch]\nmax = 4\n" +
		"[projects.\"work/app\".dispatch]\nmax = 2\n" +
		"[projects.\"me/app\".dispatch]\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.now = func() time.Time { return now }
	h.lookPath = func(name string) (string, error) {
		if name == "gh" {
			return gh, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "work/app#1: held back:") || !strings.Contains(out.String(), "dispatched ^app-2 in me/app") {
		t.Fatalf("stdout:\n%s", out.String())
	}
}

// TestTickUsageCommand verifies end-to-end that bosun runs [account.<name>] usage_command for a
// claude account with no kept reading, uses its output to judge pace and write the pulse, and
// skips re-running it within one minute (e.g. between dispatch and pulse in the same tick).
func TestTickUsageCommand(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	runs := filepath.Join(bin, "usage-runs")
	usage := script(t, bin, "claude-usage", `echo "run $*" >> `+runs+`
printf '{"rate_limits":{"five_hour":{"used_percentage":25,"resets_at":`+fmt.Sprintf("%d", now.Add(150*time.Minute).Unix())+`}}}'
`)
	gh := script(t, bin, "gh", `echo '[]'
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  *" projects "*) echo '{"default_accounts":["claude"],"account_kinds":{"claude":"claude"},"projects":[]}' ;;
  *" rituals "*) echo '{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"}}}' ;;
  *" read "*) echo '{"note":{"objectives":[],"projects":[]},"records":[]}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n[dispatch]\nmax = 4\n" +
		"[account.claude]\nusage_command = [\"claude-usage\", \"--acct\", \"claude\"]\n" +
		"[projects.\"me/app\".dispatch]\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.now = func() time.Time { return now }
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "gh":
			return gh, nil
		case "claude-usage":
			return usage, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	runLog, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(runLog)), "\n"); len(lines) != 1 || lines[0] != "run --acct claude" {
		t.Errorf("usage_command runs = %q, want 1 run with args", runLog)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), `{"account":"claude","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]}`) {
		t.Errorf("pulse did not carry usage_command reading:\n%s", calls)
	}
}

// TestTickTokenCommand: a tick reads a token_command's account from the host's usage endpoint,
// once, and the pulse carries it.
func TestTickTokenCommand(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	bin, home := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "calls")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":25,"resets_at":"2026-12-19T14:30:00Z"}}`))
	}))
	t.Cleanup(srv.Close)
	token := script(t, bin, "claude-token", `echo tok
`)
	gh := script(t, bin, "gh", `echo '[]'
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  *" projects "*) echo '{"default_accounts":["claude"],"account_kinds":{"claude":"claude"},"projects":[]}' ;;
  *" rituals "*) echo '{"rituals":[],"models":[{"name":"opus","channels":[{"harness":"claude","quota":{"account":"claude"}}]}],"tier_minimum":{"default":"opus"},"harnesses":{"claude":{"kind":"claude","account":"claude"}}}' ;;
  *" read "*) echo '{"note":{"objectives":[],"projects":[]},"records":[]}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n[dispatch]\nmax = 4\n" +
		"[account.claude]\ntoken_command = [\"claude-token\"]\n" +
		"[projects.\"me/app\".dispatch]\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.now = func() time.Time { return now }
	h.usage = srv.URL
	h.lookPath = func(name string) (string, error) {
		switch name {
		case "gh":
			return gh, nil
		case "claude-token":
			return token, nil
		}
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s", code, errb.String())
	}
	if requests.Load() != 1 {
		t.Errorf("usage requests = %d, want 1", requests.Load())
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), `{"account":"claude","windows":[{"name":"5h","used":0.25,"elapsed":0.5,"reset":"2026-12-19T14:30:00Z"}]}`) {
		t.Errorf("pulse did not carry the reading:\n%s", calls)
	}
}

func TestTickUsageCommandNonClaudeRefused(t *testing.T) {
	t.Parallel()
	bin, home := t.TempDir(), t.TempDir()
	wl := script(t, bin, "worklog", `case "$*" in
  *" projects "*) echo '{"default_accounts":["gem"],"account_kinds":{"gem":"antigravity"},"projects":[]}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[github]\nbudget_floor = 0\n[dispatch]\nmax = 4\n" +
		"[account.gem]\nusage_command = [\"fetch\"]\n" +
		"[projects.\"me/app\".dispatch]\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code == 0 {
		t.Fatalf("tick succeeded for non-claude usage_command; stdout:\n%s", out.String())
	}
	if !strings.Contains(errb.String(), "usage_command") || !strings.Contains(errb.String(), "antigravity") {
		t.Errorf("stderr = %q, want usage_command and antigravity", errb.String())
	}
}

func TestConfigCheck(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	h := testHost(home)
	h.lookPath = func(name string) (string, error) {
		t.Fatalf("config check looked up %q on PATH", name)
		return "", errors.New("unexpected")
	}
	h.isDir = func(p string) bool {
		t.Fatalf("config check stated %q", p)
		return false
	}

	// Missing default config is valid, prints nothing, and creates no state directory.
	var out, errb bytes.Buffer
	if code := run([]string{"config", "check"}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("missing default: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(stateDir(home)); !os.IsNotExist(err) {
		t.Fatalf("config check touched state dir: %v", err)
	}

	// Valid file via --config (with ~, wildcard, private tracker, dispatch and auto_merge).
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.toml")
	body := "[projects]\nroot = \"~/src\"\n[dispatch]\nmax = 2\n" +
		"[projects.\"o/*\".dispatch]\nmax = 1\n" +
		"[projects.\"o/r\"]\nprivate = { remote = \"priv\" }\n"
	if err := os.WriteFile(valid, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check", "--config", valid}, &out, &errb, h); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("valid --config: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(stateDir(home)); !os.IsNotExist(err) {
		t.Fatalf("config check touched state dir: %v", err)
	}

	// No home directory still works when the config has no ~ (no state directory needed).
	noTilde := filepath.Join(dir, "notilde.toml")
	if err := os.WriteFile(noTilde, []byte("[projects]\nroot = \"/src\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check", "--config", noTilde}, &out, &errb, testHost("")); code != 0 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("no home without ~: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}

	// Invalid files print the loader's error on stderr, nothing on stdout, and exit 1.
	for _, tt := range []struct {
		name, body, want string
	}{
		{"unknown key", "bogus = 1\n", "unknown key bogus"},
		{"moved linear", "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n", "linear: moved to worklog.toml"},
	} {
		f := filepath.Join(dir, tt.name+".toml")
		if err := os.WriteFile(f, []byte(tt.body), 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errb.Reset()
		if code := run([]string{"config", "check", "--config", f}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), tt.want) {
			t.Fatalf("%s: code %d, stdout %q, stderr %q, want %q", tt.name, code, out.String(), errb.String(), tt.want)
		}
	}

	// Relative and missing --config are errors.
	for _, arg := range []string{"rel.toml", filepath.Join(dir, "missing.toml")} {
		out.Reset()
		errb.Reset()
		if code := run([]string{"config", "check", "--config", arg}, &out, &errb, h); code != 1 || out.Len() != 0 || errb.Len() == 0 {
			t.Fatalf("--config %q: code %d, stdout %q, stderr %q", arg, code, out.String(), errb.String())
		}
	}

	// Invalid default config file is caught when --config is omitted.
	def := filepath.Join(home, ".config", "quartermaster", "bosun.toml")
	if err := os.MkdirAll(filepath.Dir(def), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(def, []byte("bogus = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"config", "check"}, &out, &errb, h); code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), "unknown key bogus") {
		t.Fatalf("bad default: code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}

func TestConfigCheckUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"config"}, {"config", "nope"}, {"config", "check", "extra"}, {"config", "check", "--bogus"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb, testHost("")); code != 2 || errb.Len() == 0 {
			t.Errorf("%q: code %d, stderr %q", args, code, errb.String())
		}
	}
}

// TestTickPreflight: a harness whose preflight fails raises one event and takes no work, work on
// another harness is dispatched, and the next passing tick closes the event.
func TestTickPreflight(t *testing.T) {
	t.Parallel()
	bin, state := t.TempDir(), t.TempDir()
	log, passing := filepath.Join(state, "calls"), filepath.Join(state, "passing")
	tiers, err := skills.Tiers()
	if err != nil {
		t.Fatal(err)
	}
	gh := script(t, bin, "gh", `case "$*" in
  "issue list -R o/web "*) echo '[{"number":5,"title":"Web","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}]}]' ;;
  "issue list -R o/api "*) echo '[{"number":7,"title":"Api","url":"https://github.com/o/api/issues/7","labels":[{"name":"ready-for-agent"}]}]' ;;
  *) exit 1 ;;
esac
`)
	wl := script(t, bin, "worklog", `echo "worklog $*" >> `+log+`
case "$*" in
  "note --no-wake preflight {}")
    if [ -f `+passing+` ]; then echo '{"harnesses":[{"harness":"boxed","warnings":["harness boxed: a script"]},{"harness":"plain"}]}'
    else echo '{"harnesses":[{"harness":"boxed","failures":["harness boxed: tool nix not found on PATH (1 entries)"]},{"harness":"plain"}]}'; fi ;;
  "note --no-wake rituals {}") echo '{"models":[{"name":"weak","channels":[{"harness":"boxed","quota":{"account":"a"}}]},{"name":"strong","channels":[{"harness":"plain","quota":{"account":"b"}}]}],"tier_minimum":{"default":"weak","`+tiers[1]+`":"strong"},"harnesses":{"boxed":{"kind":"claude","account":"a"},"plain":{"kind":"claude","account":"b"}}}' ;;
  "note --no-wake read {}")
    if [ -f `+passing+` ]; then echo '{"records":[{"id":"bosun-preflight-boxed","kind":"event","state":"TODO","title":"x"}]}'; else echo '{}'; fi ;;
  "note --no-wake record "*) echo '{"record":null}' ;;
  "note --no-wake item "*'"ref":"o/api#7"'*) echo '{"record":{"id":"api-7","state":"TODO","kind":"issue"}}' ;;
  *) echo '{}' ;;
esac
`)
	cfgFile := filepath.Join(state, "bosun.toml")
	toml := "[worklog]\ncommand = \"" + wl + "\"\n[dispatch]\nmax = 4\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + tiers[0] + "\"\nmax = 2\n" +
		"[projects.\"o/api\".dispatch]\ntier = \"" + tiers[1] + "\"\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	home, now := t.TempDir(), time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	tickOnce := func() (string, string) {
		t.Helper()
		h := testHost(home)
		h.now = func() time.Time { return now }
		h.lookPath = func(name string) (string, error) {
			switch {
			case name == "gh":
				return gh, nil
			case filepath.IsAbs(name):
				return name, nil
			}
			return "", errors.New("not found: " + name)
		}
		if err := os.WriteFile(log, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
			t.Fatalf("tick = %d: %s", code, errb.String())
		}
		calls, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return out.String(), string(calls)
	}

	out, calls := tickOnce()
	if n := strings.Count(calls, `note --no-wake item {"id":"bosun-preflight-boxed"`); n != 1 || strings.Contains(calls, "bosun-preflight-plain") {
		t.Errorf("want one event, for boxed:\n%s", calls)
	}
	if !strings.Contains(calls, `dispatch {"item":"api-7","mode":"fresh","unattended":true}`) || strings.Contains(calls, "o/web#5\",") {
		t.Errorf("want api-7 dispatched and nothing for o/web:\n%s", calls)
	}
	if n := strings.Count(out, "held back work for harness boxed"); n != 1 {
		t.Errorf("want the hold said once:\n%s", out)
	}
	if strings.Index(calls, "note --no-wake preflight") > strings.Index(calls, "note --no-wake refresh") {
		t.Errorf("want the preflight before any pass:\n%s", calls)
	}

	if err := os.WriteFile(passing, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, calls = tickOnce()
	if !strings.Contains(calls, `transition {"item":"bosun-preflight-boxed","summary":"cleared: the preflight passes","to":"DONE"}`) {
		t.Errorf("want the event closed:\n%s", calls)
	}
	// boxed now only warns: its work goes, and nothing is raised.
	if strings.Contains(out, "held back work") || strings.Contains(calls, `item {"id":"bosun-preflight-boxed"`) || !strings.Contains(calls, `"ref":"o/web#5"`) {
		t.Errorf("want a warning to hold and raise nothing:\n%s\n%s", out, calls)
	}
	const warning = "bosun: preflight warning: harness boxed: a script\n"
	if !strings.Contains(out, warning) {
		t.Errorf("want the warning:\n%s", out)
	}
	if out, _ = tickOnce(); strings.Contains(out, warning) {
		t.Errorf("want the warning once a day:\n%s", out)
	}
	now = now.AddDate(0, 0, 1)
	if out, _ = tickOnce(); !strings.Contains(out, warning) {
		t.Errorf("want the warning again the next day:\n%s", out)
	}
}
