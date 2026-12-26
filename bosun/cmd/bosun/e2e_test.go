package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/skills"
)

// TestTickEndToEnd is the one tick that runs programs: each client main makes ready is a script on
// disk, or a server here, and the tick uses every one. What the tick does with them is tested in
// bosun/internal/tick, in process.
//
// o/web is a GitHub project with a private tracker (git, bw) and a record in review whose worker
// still runs (rex); o/lin is a Linear one, its key read by a command; wild/* is a wildcard over a
// repo with a checkout here and one without. Of the three accounts, one
// is read by agy, one by a usage_command and one by a token_command.
func TestTickEndToEnd(t *testing.T) {
	t.Parallel()
	bin, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	checkout := filepath.Join(root, "o", "web")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "wild", "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	checkout, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Dir(filepath.Dir(checkout))
	log := filepath.Join(bin, "calls")
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	end := now.Add(150 * time.Minute) // of each account's 5h window, half of it gone
	reset := end.Format(time.RFC3339)

	paths := map[string]string{}
	// script puts a program on the PATH: its calls are logged, with the environment's MARK.
	script := func(name, body string) {
		p := filepath.Join(bin, name)
		if err := exectest.WriteScript(p, `echo "$MARK `+name+` $*" >> `+log+"\n"+body+"\n"); err != nil {
			t.Fatal(err)
		}
		paths[name] = p
	}
	script("gh", `if [ "$1 $2" = "api -i" ]; then shift 2; set -- api "$@"; printf 'HTTP/2.0 200 OK\r\n\r\n'; fi
case "$*" in
  "api rate_limit") echo '{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000}}}' ;;
  "issue list -R o/web "*) echo '[{"number":5,"title":"Fix it","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}]}]' ;;
  "repo list wild "*) echo '[{"nameWithOwner":"wild/in"},{"nameWithOwner":"wild/out"}]' ;;
  "api --paginate search/issues?"*) echo '{"total_count":0,"items":[]}' ;;
  "issue list -R wild/in "*) echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac`)
	script("worklog", `case "$*" in
  "note --no-wake --config /w/worklog.toml projects {}") echo '{"projects":[{"repo":"o/lin","linear":{"team":"acme/ENG"}}]}' ;;
  "note --no-wake --config /w/worklog.toml rituals {}") echo '{"models":[{"name":"m","channels":[{"harness":"agy","quota":{"account":"gem"}},{"harness":"c1","quota":{"account":"use"}},{"harness":"c2","quota":{"account":"tok"}}]}],"tier_minimum":{"default":"m"},"harnesses":{"agy":{"kind":"antigravity","account":"gem"},"c1":{"kind":"claude","account":"use"},"c2":{"kind":"claude","account":"tok"}}}' ;;
  "note --no-wake --config /w/worklog.toml read {}") echo '{"records":[{"id":"web-4","kind":"issue","repo":"o/web","state":"IN_REVIEW","ref":"o/web#4","dispatch":{"pane":"s/b","ws":"/w/o/web/issue-4"}}]}' ;;
  "note --no-wake --config /w/worklog.toml record "*) echo '{"record":null}' ;;
  *'"ref":"o/web#5"'*) echo '{"record":{"id":"web-5","state":"TODO","kind":"issue"}}' ;;
  *'"ref":"acme/ENG-3"'*) echo '{"record":{"id":"acme-eng-3","state":"TODO","kind":"issue"}}' ;;
  *) echo '{}' ;;
esac`)
	script("git", `case "$*" in
  "-C `+checkout+` remote") echo origin; echo priv ;;
  "-C `+checkout+` remote get-url "*) echo "git@h:$5.git" ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac`)
	script("bw", `echo "bw in $(pwd)" >> `+log+`
if [ "$1" = ready ]; then echo '[]'; fi`)
	script("key", "echo lin_SECRET")
	script("agy", `echo '{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","remaining_fraction":0.75,"reset_time":"`+reset+`"}]}]}}}'`)
	script("claude-usage", `echo '{"rate_limits":{"five_hour":{"used_percentage":25,"resets_at":`+strconv.FormatInt(end.Unix(), 10)+`}}}'`)
	script("claude-token", "echo tok_SECRET")
	fakeRex := rextest.New(t)
	fakeRex.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "s", Tab: "s/w", Pane: "s/b", Status: rex.Working})
	})
	paths["rex"] = fakeRex.Bin

	// serve is a server that answers body to a request with the Authorization given.
	serve := func(auth, body string, requests *atomic.Int32) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Header.Get("Authorization") != auth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	var linear, usage atomic.Int32
	h := testHost(home)
	h.environ = []string{"MARK=env", "PATH=/usr/bin:/bin"}
	h.now = func() time.Time { return now }
	h.isDir = isDir
	h.linear = serve("lin_SECRET", `{"data":{"issues":{"nodes":[{"number":3,"title":"Lin","description":"","url":"https://linear.app/acme/issue/ENG-3",`+
		`"priority":1,"project":{"name":"P"},"labels":{"nodes":[{"name":"ready-for-agent"}]},"assignee":null}]}}}`, &linear)
	h.usage = serve("Bearer tok_SECRET", `{"five_hour":{"utilization":25,"resets_at":"`+reset+`"}}`, &usage)
	looked := map[string]int{}
	h.lookPath = func(name string) (string, error) {
		looked[name]++
		if p, ok := paths[name]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + name)
	}

	tiers, err := skills.Tiers()
	if err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(t.TempDir(), "bosun.toml")
	toml := "[worklog]\nconfig = \"/w/worklog.toml\"\n[pace]\nactive = \"60s\"\nidle = \"5m\"\nhold = \"15m\"\n[dispatch]\nmax = 4\n[projects]\nroot = \"" + root + "\"\n" +
		"[linear.acme]\napi_key_command = [\"key\", \"--of\", \"acme\"]\n" +
		"[account.use]\nusage_command = [\"claude-usage\", \"--acct\", \"use\"]\n[account.tok]\ntoken_command = [\"claude-token\"]\n" +
		"[projects.\"o/web\"]\nprivate = { remote = \"priv\" }\n" +
		"[projects.\"o/web\".dispatch]\ntier = \"" + tiers[0] + "\"\nmax = 2\n" +
		"[projects.\"o/lin\".dispatch]\ntier = \"" + tiers[0] + "\"\nmax = 2\n" +
		"[projects.\"wild/*\".dispatch]\ntier = \"" + tiers[0] + "\"\nmax = 2\n"
	if err := os.WriteFile(cfgFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"tick", "--config", cfgFile}, &out, &errb, h); code != 0 {
		t.Fatalf("tick = %d: %s\n%s", code, errb.String(), out.String())
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(b)
	const note = "env worklog note --no-wake --config /w/worklog.toml "
	for _, want := range []string{
		"env worklog reports --config /w/worklog.toml\n",
		"env gh issue list -R o/web ",
		note + `dispatch {"item":"web-5","mode":"fresh","unattended":true}`,
		note + `dispatch {"item":"acme-eng-3","mode":"fresh","unattended":true}`,
		"env bw ready --json\nbw in " + checkout + "\n",
		"env agy usage --json\n",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	for _, once := range []string{"env key --of acme\n", "env claude-usage --acct use\n", "env claude-token \n"} {
		if n := strings.Count(calls, once); n != 1 {
			t.Errorf("%q ran %d times, want 1:\n%s", once, n, calls)
		}
	}
	if s := out.String(); !strings.Contains(s, "bosun: wild/out: no checkout at "+root) || strings.Contains(s, "wild/in: no checkout") {
		t.Errorf("want wild/out alone without a checkout:\n%s", s)
	}
	if linear.Load() != 1 || usage.Load() != 1 {
		t.Errorf("%d Linear and %d usage requests, want 1 each", linear.Load(), usage.Load())
	}
	if len(fakeRex.Calls()) == 0 {
		t.Error("rex was not asked about the worker of web-4")
	}
	for _, name := range []string{"gh", "worklog", "git", "bw", "rex", "agy"} {
		if looked[name] != 1 {
			t.Errorf("%s was looked up %d times, want once", name, looked[name])
		}
	}
	_, last, _ := strings.Cut(calls, " pulse ")
	var pulse struct {
		Budgets []struct {
			Account string
			Windows []struct{ Used, Elapsed float64 }
		}
	}
	if err := json.Unmarshal([]byte(last), &pulse); err != nil {
		t.Fatalf("the last call is no pulse: %v\n%s", err, calls)
	}
	var read []string
	for _, p := range pulse.Budgets {
		if len(p.Windows) == 1 && p.Windows[0].Used == 0.25 && p.Windows[0].Elapsed == 0.5 {
			read = append(read, p.Account)
		}
	}
	if slices.Sort(read); !slices.Equal(read, []string{"gem", "tok", "use"}) {
		t.Errorf("accounts read %q, want all three:\n%s", read, last)
	}
	if strings.Contains(out.String()+errb.String(), "SECRET") {
		t.Errorf("a secret was printed:\n%s%s", &out, &errb)
	}
}
