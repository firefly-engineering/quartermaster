package tick

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/ghcache/ghcachetest"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/skills"
)

// calls is every call a tick made of the fakes, in order and one a line: `gh api repos/o/r`,
// `worklog item {"id":...}`, `git -C <dir> remote`, `bw <dir> sync`.
type calls struct {
	mu    sync.Mutex
	lines []string
	// on, when set, is told of each call before it is answered.
	on func(line string)
}

func (c *calls) add(line string) {
	c.mu.Lock()
	c.lines = append(c.lines, line)
	on := c.on
	c.mu.Unlock()
	if on != nil {
		on(line)
	}
}

func (c *calls) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = nil
}

func (c *calls) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.lines)
}

func (c *calls) String() string { return strings.Join(c.all(), "\n") }

// starting is the calls that start with prefix.
func (c *calls) starting(prefix string) []string {
	return slices.DeleteFunc(c.all(), func(l string) bool { return !strings.HasPrefix(l, prefix) })
}

// index is the place of the first call that starts with prefix, -1 for none.
func (c *calls) index(prefix string) int {
	return slices.IndexFunc(c.all(), func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// want fails the test for each of parts no call has.
func (c *calls) want(t *testing.T, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(c.String(), p) {
			t.Errorf("calls lack %q:\n%s", p, c)
		}
	}
}

// lack fails the test for each of parts a call has.
func (c *calls) lack(t *testing.T, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(c.String(), p) {
			t.Errorf("calls have %q:\n%s", p, c)
		}
	}
}

// answer is what a program answers to the calls that start with prefix.
type answer struct {
	prefix, out string
	err         error
}

// program is a fake of one of the host's programs: canned answers to its calls, by prefix.
type program struct {
	name    string
	log     *calls
	mu      sync.Mutex
	answers []answer
	other   func(ctx context.Context, args ...string) ([]byte, error) // answers the calls no answer is for
}

// on makes the calls that start with prefix answer out, over what was said before.
func (p *program) on(prefix, out string) { p.set(answer{prefix: prefix, out: out}) }

// fail makes the calls that start with prefix fail with msg, as a program's standard error.
func (p *program) fail(prefix, msg string) { p.set(answer{prefix: prefix, err: errors.New(msg)}) }

func (p *program) set(a answer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answers = slices.Insert(p.answers, 0, a)
}

// call logs line and answers it, args being what the program was run with.
func (p *program) call(ctx context.Context, line string, args []string) ([]byte, error) {
	p.log.add(p.name + " " + line)
	p.mu.Lock()
	i := slices.IndexFunc(p.answers, func(a answer) bool { return strings.HasPrefix(line, a.prefix) })
	var a answer
	if i >= 0 {
		a = p.answers[i]
	}
	p.mu.Unlock()
	if i < 0 {
		return p.other(ctx, args...)
	}
	return []byte(a.out), a.err
}

// unexpected fails the calls a fake has no answer for.
func unexpected(_ context.Context, args ...string) ([]byte, error) {
	return nil, errors.New("unexpected: " + strings.Join(args, " "))
}

// fixture is a tick's clients, in process: nothing is run, and nothing real is read or written
// but the state directory.
type fixture struct {
	t       *testing.T
	calls   *calls
	gh      *program        // gh; the REST reads it has no answer for are rest's
	rest    *ghcachetest.GH // GitHub's REST reads, with ETags
	wl      *program        // the worklog's CLI, called by verb; it answers {} to what it has no answer for
	git, bw *program
	cfg     config.Config
	clients Clients
	home    string
	dir     string // the state directory
	now     time.Time
}

const (
	plenty = `{"resources":{"core":{"limit":5000,"remaining":4000,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000},"search":{"limit":30,"remaining":30,"reset":1800000000}}}`
	low    = `{"resources":{"core":{"limit":5000,"remaining":100,"reset":1800000000},"graphql":{"limit":5000,"remaining":5000,"reset":1800000000},"search":{"limit":30,"remaining":30,"reset":1800000000}}}`
)

// setup is a fixture whose config is the bosun.toml given.
func setup(t *testing.T, toml string) *fixture {
	t.Helper()
	log := &calls{}
	f := &fixture{t: t, calls: log, home: t.TempDir(), dir: t.TempDir(), rest: ghcachetest.New(),
		now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
		git: &program{name: "git", log: log, other: unexpected},
		bw:  &program{name: "bw", log: log, other: unexpected},
		wl: &program{name: "worklog", log: log, other: func(context.Context, ...string) ([]byte, error) {
			return []byte("{}"), nil
		}},
	}
	f.gh = &program{name: "gh", log: log, other: func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "api" {
			return f.rest.Run(ctx, args...)
		}
		return unexpected(ctx, args...)
	}}
	f.rest.Set("rate_limit", "", plenty)
	f.load(toml)
	f.clients = Clients{
		GitHub: f.runGH,
		Worklog: worklog.New(func(ctx context.Context, args ...string) ([]byte, error) {
			line := strings.TrimPrefix(strings.Join(args, " "), "note --no-wake ")
			return f.wl.call(ctx, line, args)
		}, ""),
		Git: func(ctx context.Context, args ...string) ([]byte, error) {
			return f.git.call(ctx, strings.Join(args, " "), args)
		},
		Beadwork: func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			return f.bw.call(ctx, dir+" "+strings.Join(args, " "), args)
		},
		Meter: quota.Meter{Dir: quota.CacheDir("", f.home), Margin: f.cfg.Quota.PaceMargin, Grace: f.cfg.Quota.Grace,
			Now: func() time.Time { return f.now }},
		IsDir: func(string) bool { return false },
		Now:   func() time.Time { return f.now },
	}
	return f
}

// runGH is gh. The ETag cache makes a plain read `api -i ...`: it is logged and matched as the
// read it stands for, and a canned answer to it gets the status line -i prints.
func (f *fixture) runGH(ctx context.Context, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	plain, include := strings.CutPrefix(line, "api -i ")
	if !include {
		return f.gh.call(ctx, line, args)
	}
	out, err := f.gh.call(ctx, "api "+plain, args)
	if err == nil && !bytes.HasPrefix(out, []byte("HTTP/")) {
		out = append([]byte("HTTP/2.0 200 OK\r\n\r\n"), out...)
	}
	return out, err
}

// load makes toml the config, as main loads it.
func (f *fixture) load(toml string) {
	f.t.Helper()
	file := filepath.Join(f.t.TempDir(), "bosun.toml")
	if err := os.WriteFile(file, []byte(toml), 0o644); err != nil {
		f.t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Home: f.home, Config: file})
	if err != nil {
		f.t.Fatal(err)
	}
	f.cfg = cfg
}

// run runs one tick and returns what it printed.
func (f *fixture) run() (string, error) {
	f.t.Helper()
	var out bytes.Buffer
	err := New(f.cfg, f.clients, f.dir).Run(f.t.Context(), &out)
	return out.String(), err
}

// mustRun is run for a tick that succeeds.
func (f *fixture) mustRun() string {
	f.t.Helper()
	out, err := f.run()
	if err != nil {
		f.t.Fatalf("tick: %v\n%s", err, out)
	}
	return out
}

// repo makes GitHub have repo, with the open PRs given as a JSON list.
func (f *fixture) repo(repo, prs string) {
	f.rest.Set("repos/"+repo, "", `{"default_branch":"main"}`)
	f.rest.Set("repos/"+repo+"/pulls?state=open&per_page=100", "", prs)
}

// greenPR makes o/r have one mergeable PR, number 1, on branch, which its policy lets merge.
func (f *fixture) greenPR(branch string) {
	f.repo("o/r", `[{"number":1,"html_url":"https://github.com/o/r/pull/1","draft":false,"labels":[],"head":{"ref":"`+branch+`","sha":"sha1","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]`)
	f.rest.Set("repos/o/r/pulls/1", "", `{"mergeable":true,"draft":false,"additions":1,"deletions":1,"changed_files":1}`)
	f.rest.Set("repos/o/r/pulls/1/files?per_page=100", "", `[{"filename":"a.go"}]`)
	f.rest.Set("repos/o/r/commits/sha1/check-runs?per_page=100", "", `{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}`)
	f.rest.Set("repos/o/r/commits/sha1/status", "", `{"statuses":[]}`)
}

// issues makes gh list the JSON issues given for repo.
func (f *fixture) issues(repo, list string) { f.gh.on("issue list -R "+repo+" ", list) }

// webIssue is o/web's one ready issue, as gh lists it, and webTOML the config that dispatches it.
const webIssue = `[{"number":5,"title":"Fix it","body":"","url":"https://github.com/o/web/issues/5","labels":[{"name":"ready-for-agent"}],"assignees":[],"state":"OPEN"}]`

func webTOML(t *testing.T) string {
	return "[dispatch]\nmax = 4\n" + dispatchTOML("o/web", tiers(t)[0], 2)
}

// web makes gh list webIssue, and the worklog make its record.
func (f *fixture) web() {
	f.issues("o/web", webIssue)
	f.wl.on("record ", `{"record":null}`)
	f.wl.on(`item {"repo":"o/web","ref":"o/web#5"`, `{"record":{"id":"web-5","state":"TODO","kind":"issue"}}`)
}

// dispatched is the call that dispatches the record id.
func dispatched(id string) string {
	return `worklog dispatch {"item":"` + id + `","mode":"fresh","unattended":true}`
}

func dispatchTOML(repo, tier string, limit int) string {
	return "[projects.\"" + repo + "\".dispatch]\ntier = \"" + tier + "\"\nmax = " + strconv.Itoa(limit) + "\n"
}

func mergeTOML(repo string) string {
	return "[projects.\"" + repo + "\".auto_merge]\nmax_files = 3\nmax_lines = 50\n"
}

// tiers are the tiers of the worklog skill.
func tiers(t *testing.T) []string {
	t.Helper()
	tiers, err := skills.Tiers()
	if err != nil || len(tiers) < 2 {
		t.Fatalf("tiers %v, %v", tiers, err)
	}
	return tiers
}

// wantError fails the test unless err says every one of parts.
func wantError(t *testing.T, err error, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("error = %v, want %q", err, p)
		}
	}
}

// wantOutput fails the test unless out has every one of parts.
func wantOutput(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("output lacks %q:\n%s", p, out)
		}
	}
}
