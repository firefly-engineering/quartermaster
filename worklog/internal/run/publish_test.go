package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity/identitytest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// fakeGH is GitHub's API for o/r, as the publisher calls it through gh: the default branch, the
// open PRs by head, opening and updating one, and the native stacks: making one, which GitHub
// refuses with a 422 when a PR is already in one, listing them, and adding PRs to one. Stack n
// is stacks[n-1].
type fakeGH struct {
	t       *testing.T
	mu      sync.Mutex
	prs     []ghPR
	patches []ghPatch
	stacks  [][]int
	users   int // reads of the developer's login
}

type ghPatch struct {
	number int
	fields map[string]string
}

// stacked reports whether PR n is in a stack.
func (f *fakeGH) stacked(n int) bool {
	return slices.ContainsFunc(f.stacks, func(s []int) bool { return slices.Contains(s, n) })
}

type ghPR struct {
	number                  int
	head, base, title, body string
}

func (f *fakeGH) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case slices.Equal(args, []string{"api", "user", "--jq", ".login"}):
		f.users++
		return []byte("dev\n"), nil
	case slices.Equal(args, []string{"api", "repos/o/r"}):
		return []byte(`{"default_branch":"main"}`), nil
	case len(args) == 3 && args[1] == "--paginate" && strings.HasPrefix(args[2], "repos/o/r/pulls?"):
		u, _ := url.Parse(args[2])
		head := strings.TrimPrefix(u.Query().Get("head"), "o:")
		var out []map[string]any
		for _, p := range f.prs {
			if p.head == head {
				out = append(out, map[string]any{
					"number":   p.number,
					"html_url": prURL(p.number),
					"base":     map[string]any{"ref": p.base},
				})
			}
		}
		return json.Marshal(out)
	case slices.Equal(args, []string{"api", "--paginate", "repos/o/r/stacks?per_page=100"}):
		out := []map[string]any{}
		for i, s := range f.stacks {
			var prs []map[string]any
			for _, n := range s {
				prs = append(prs, map[string]any{"number": n})
			}
			out = append(out, map[string]any{"number": i + 1, "open": true, "pull_requests": prs})
		}
		return json.Marshal(out)
	case len(args) > 3 && args[1] == "--method":
		fields := map[string]string{}
		var nums []int
		for i := 4; i+1 < len(args); i += 2 {
			k, v, _ := strings.Cut(args[i+1], "=")
			if k == "pull_requests[]" {
				n, _ := strconv.Atoi(v)
				nums = append(nums, n)
			}
			fields[k] = v
		}
		switch method, ep := args[2], args[3]; {
		case method == "POST" && ep == "repos/o/r/stacks":
			if slices.ContainsFunc(nums, f.stacked) {
				return nil, fmt.Errorf("gh: Pull requests are already part of a stack (HTTP 422)")
			}
			f.stacks = append(f.stacks, nums)
			return []byte(`{}`), nil
		case method == "POST" && strings.HasPrefix(ep, "repos/o/r/stacks/") && strings.HasSuffix(ep, "/add"):
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(ep, "repos/o/r/stacks/"), "/add"))
			if err != nil || n < 1 || n > len(f.stacks) || slices.ContainsFunc(nums, f.stacked) {
				return nil, fmt.Errorf("gh: cannot add %v to stack %q (HTTP 422)", nums, ep)
			}
			f.stacks[n-1] = append(f.stacks[n-1], nums...)
			return []byte(`{}`), nil
		case method == "POST" && ep == "repos/o/r/pulls":
			p := ghPR{number: len(f.prs) + 1, head: fields["head"], base: fields["base"], title: fields["title"], body: fields["body"]}
			f.prs = append(f.prs, p)
			return json.Marshal(map[string]any{"number": p.number, "html_url": prURL(p.number)})
		case method == "PATCH" && strings.HasPrefix(ep, "repos/o/r/pulls/"):
			n, _ := strconv.Atoi(strings.TrimPrefix(ep, "repos/o/r/pulls/"))
			p := &f.prs[n-1]
			if v, ok := fields["base"]; ok {
				p.base = v
			}
			if v, ok := fields["title"]; ok {
				p.title = v
			}
			if v, ok := fields["body"]; ok {
				p.body = v
			}
			f.patches = append(f.patches, ghPatch{number: n, fields: fields})
			return json.Marshal(map[string]any{"number": n, "html_url": prURL(n)})
		}
	}
	if len(args) == 2 && args[0] == "api" && strings.HasPrefix(args[1], "repos/o/r/pulls/") {
		n, _ := strconv.Atoi(strings.TrimPrefix(args[1], "repos/o/r/pulls/"))
		return json.Marshal(map[string]any{"body": f.prs[n-1].body})
	}
	f.t.Errorf("gh %q: not faked", args)
	return nil, fmt.Errorf("not faked")
}

func prURL(n int) string { return "https://github.com/o/r/pull/" + strconv.Itoa(n) }

// pubEnv is a jj project with a bare origin, a sandboxed run's clone of it, a vault holding the
// run's record, and the deps to publish with real jj and git, an ssh signing key, and a
// fake gh.
type pubEnv struct {
	*cloneEnv
	gh  *fakeGH
	rec Deps
	v   *vault
	ws  string
	pol config.Publish
}

const pubRecord = "state: IN_PROGRESS\nkind: issue\ntitle: t\nref: o/r#7\nrepo: o/r\nharness: box\nws: "

func newPubEnv(t *testing.T) *pubEnv {
	t.Helper()
	return newPubEnvOf(t, true)
}

// newPubEnvOf is pubEnv for a jj project, or for a git one (jjProject false), whose run is a git
// clone, as dispatch makes it.
func newPubEnvOf(t *testing.T, jjProject bool) *pubEnv {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found")
	}
	e := &pubEnv{cloneEnv: newCloneEnv(t, jjProject), gh: &fakeGH{t: t}, v: newVault(t)}
	key := filepath.Join(t.TempDir(), "key")
	e.do("ssh-keygen", "", "-q", "-t", "ed25519", "-N", "", "-f", key)
	for _, kv := range e.env {
		if p, ok := strings.CutPrefix(kv, "JJ_CONFIG="); ok {
			cfg, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			// The developer signs; behavior keep leaves the worker's own commits unsigned.
			e.write(p, string(cfg)+"[signing]\nbackend = \"ssh\"\nkey = \""+key+"\"\n")
		}
	}
	// The origin's main carries a file the trunk checkout of a formatter can see, and the lock that a
	// guest's template is kept by.
	seed := filepath.Join(t.TempDir(), "seed")
	e.do(e.git, "", "clone", e.origin, seed)
	e.write(filepath.Join(seed, "TRUNK"), "trunk\n")
	e.write(filepath.Join(seed, "flake.lock"), "{}\n")
	e.do(e.git, seed, "add", "TRUNK", "flake.lock")
	e.do(e.git, seed, "commit", "-m", "trunk")
	e.do(e.git, seed, "push", "origin", "HEAD:main")

	e.ws = e.clone("issue-7", jjProject)
	e.rec = e.d
	e.rec.GH = e.gh.run
	e.rec.Published = boxedBy(map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}, "plain": {Kind: "claude"}})
	e.rec.Publish = func(string) config.Publish { return e.pol }
	e.rec.Store = e.v.store
	e.rec.Date = date
	e.rec.Format = func(ctx context.Context, dir string, argv []string) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir, cmd.Env = dir, e.env
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		return nil
	}
	e.pol = config.Publish{Deny: config.PublishDenyFloor}
	e.v.add("r-7", pubRecord+e.ws+"\n")
	return e
}

// commit has the worker commit files on top of rev in its clone and bookmark the commit name.
func (e *pubEnv) commit(rev, name string, files map[string]string) {
	e.t.Helper()
	e.do(e.jj, "", "-R", e.ws, "new", rev)
	for f, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(e.ws, f)), 0o755); err != nil {
			e.t.Fatal(err)
		}
		e.write(filepath.Join(e.ws, f), body)
	}
	e.do(e.jj, "", "-R", e.ws, "commit", "-m", name)
	e.do(e.jj, "", "-R", e.ws, "bookmark", "set", "--allow-backwards", name, "-r", "@-")
}

// report writes the worker's IN_REVIEW report of changes, each bookmark with title and body.
func (e *pubEnv) report(changes ...publish.Change) {
	e.t.Helper()
	b, err := json.Marshal(publish.Report{State: publish.ReportInReview, Summary: "done", Changes: changes})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.ws, ".quartermaster"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.write(filepath.Join(e.ws, publish.ReportFile), string(b))
}

// originHas returns the commit origin's branch b is at, "" when it has none.
func (e *pubEnv) originHas(b string) string {
	cmd := exec.Command(e.git, "--git-dir", e.origin, "rev-parse", "--verify", "-q", "refs/heads/"+b)
	cmd.Env = e.env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// signed reports whether origin's commit c carries a signature.
func (e *pubEnv) signed(c string) bool {
	return strings.Contains(e.do(e.git, "", "--git-dir", e.origin, "cat-file", "commit", c), "-----BEGIN SSH SIGNATURE-----")
}

// originParent returns the first parent of commit c in origin.
func (e *pubEnv) originParent(c string) string {
	e.t.Helper()
	return strings.TrimSpace(e.do(e.git, "", "--git-dir", e.origin, "rev-parse", c+"^"))
}

// recordPushes wraps e.rec.Git so every git push refspec is recorded and returned.
func (e *pubEnv) recordPushes() *[]string {
	var pushed []string
	origGit := e.rec.Git
	e.rec.Git = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "push") {
			pushed = append(pushed, args[len(args)-1])
		}
		return origGit(ctx, args...)
	}
	return &pushed
}

// Two callers over the same reported run, started together, publish it once: the second waits
// on the run lock and reads what the first wrote.
func TestPublishConcurrentSettles(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	recs := e.v.list()
	second := make(chan settled)
	go func() {
		s, err := e.v.settleRead(t.Context(), e.rec, recs)
		if err != nil {
			t.Error(err)
		}
		second <- s
	}()
	one, err := e.v.settleRead(t.Context(), e.rec, recs)
	if err != nil {
		t.Fatal(err)
	}
	two := <-second
	if applied := append(one.applied, two.applied...); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Errorf("applied %+v, want one publish", applied)
	}
	if len(e.gh.prs) != 1 {
		t.Errorf("PRs %+v", e.gh.prs)
	}
}

func TestPublishChange(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a for @bob", Body: "Adds a. Thanks @alice, fixes #9."})
	// Neither an unsandboxed run with a report, nor a sandboxed one with none, is published.
	plain := filepath.Join(e.root, "o", "r", "plain")
	if err := os.MkdirAll(filepath.Join(plain, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(plain, publish.ReportFile), `{"state":"IN_REVIEW","summary":"x","changes":[{"bookmark":"feat","title":"T","body":"B"}]}`)
	e.v.add("plain", strings.Replace(pubRecord, "harness: box", "harness: plain", 1)+plain+"\n")
	e.v.add("none", pubRecord+e.clone("issue-8", true)+"\n")
	before := map[string]string{"plain": string(must(e.v.get("plain").Bytes())), "none": string(must(e.v.get("none").Bytes()))}
	e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "git", "fetch") // the publisher's fetch of origin moves a tracked main
	mainBefore := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "bookmark", "list", "main")

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) || applied[0].Publish != "published" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	r := e.v.get("r-7")
	if r.State != note.InReview || r.PR != prURL(1) || r.Summary != "in review: r#1" || len(r.Links) != 0 || r.Phase != record.PhasePublished || !slices.Equal(r.Branches, []string{"feat"}) {
		t.Errorf("record %+v", r)
	}
	for id, was := range before {
		if got := string(must(e.v.get(id).Bytes())); got != was {
			t.Errorf("%s changed:\n%s", id, got)
		}
	}
	c := e.originHas("feat")
	if c == "" || !e.signed(c) {
		t.Fatalf("origin's feat %q is missing or unsigned", c)
	}
	p := e.gh.prs[0]
	if p.head != "feat" || p.base != "main" || p.title != "feat: a for `@bob`" {
		t.Errorf("PR %+v", p)
	}
	for _, want := range []string{"*A sandboxed agent wrote this change (worklog record r-7)", "`@alice`", "fixes `#9`.", "\n\nFixes o/r#7\n"} {
		if !strings.Contains(p.body, want) {
			t.Errorf("no %q in the body:\n%s", want, p.body)
		}
	}
	if got := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "bookmark", "list", "main"); got != mainBefore {
		t.Errorf("the project's main moved:\n%s", got)
	}
	if len(e.gh.stacks) != 0 {
		t.Errorf("a stack of one: %v", e.gh.stacks)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// A stack of three is three PRs, each on the one below, one native stack; a second report of the
// run, after review, updates the same branches and PRs and opens none.
func TestPublishStackThenUpdate(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.commit("s2", "s3", map[string]string{"3.txt": "3\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"}, publish.Change{Bookmark: "s3", Title: "three", Body: "3"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.prs) != 3 || e.gh.prs[0].base != "main" || e.gh.prs[1].base != "s1" || e.gh.prs[2].base != "s2" {
		t.Fatalf("PRs %+v", e.gh.prs)
	}
	if !slices.EqualFunc(e.gh.stacks, [][]int{{1, 2, 3}}, slices.Equal) {
		t.Errorf("stacks %v", e.gh.stacks)
	}
	r := e.v.get("r-7")
	if r.PR != prURL(1) || !slices.Equal(r.Branches, []string{"s1", "s2", "s3"}) {
		t.Errorf("record %+v", r)
	}
	oldS1, oldS2 := e.originHas("s1"), e.originHas("s2")

	// Unblock: the record runs again, and its worker reworks s2 and reports again.
	e.rerun()
	e.do(e.jj, "", "-R", e.ws, "edit", "s2")
	e.write(filepath.Join(e.ws, "2.txt"), "2 reworked\n")
	e.do(e.jj, "", "-R", e.ws, "status") // snapshot: s3 is rebased onto the new s2
	e.do(e.jj, "", "-R", e.ws, "new", "s3")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two, reworked", Body: "2"}, publish.Change{Bookmark: "s3", Title: "three", Body: "3"})

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.prs) != 3 || e.gh.prs[1].title != "two, reworked" {
		t.Errorf("PRs %+v", e.gh.prs)
	}
	if now := e.originHas("s1"); now != oldS1 {
		t.Errorf("origin's unchanged s1 moved from %s to %s", oldS1, now)
	}
	nowS2 := e.originHas("s2")
	if nowS2 == oldS2 || !e.signed(nowS2) {
		t.Errorf("origin's s2 %s, was %s", nowS2, oldS2)
	}
	if parent := e.originParent(nowS2); parent != oldS1 {
		t.Errorf("reworked s2's parent is %s, want unchanged s1 %s", parent, oldS1)
	}
	if !slices.EqualFunc(e.gh.stacks, [][]int{{1, 2, 3}}, slices.Equal) {
		t.Errorf("stacks after the update %v", e.gh.stacks)
	}
}

// After a re-dispatch, a worker whose report is byte-identical to its previous run's (same
// bookmark, title, body and summary) is applied and published rather than read as stalled.
func TestPublishIdenticalReportAfterRerun(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-7", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	e.rec.Rex = rx.Client()
	e.commit("main", "feat", map[string]string{"1.txt": "1\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
	}
	firstHash := e.v.get("r-7").Report
	oldHead := e.originHas("feat")
	if firstHash == "" || oldHead == "" {
		t.Fatalf("first publish: report=%q head=%q", firstHash, oldHead)
	}

	e.rerun()
	if _, err := e.v.store.Update(t.Context(), date, "t", "r-7", func(r *record.Record) error {
		r.Pane = "w1/p1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if r := e.v.get("r-7"); r.Report != "" {
		t.Fatalf("after rerun claim: report=%q, want empty", r.Report)
	}
	e.commit("feat", "feat", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("second publish: applied %+v\nskipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); r.State != note.InReview || r.Report != firstHash {
		t.Errorf("record after second publish: %+v", r)
	}
	if nowHead := e.originHas("feat"); nowHead == oldHead || !e.signed(nowHead) {
		t.Errorf("origin's feat %s, was %s", nowHead, oldHead)
	}
}

// rerun claims the published record again, as an unblock does, and removes its worker's report,
// so the worker can report again.
func (e *pubEnv) rerun() {
	e.t.Helper()
	if _, err := e.v.store.Mutate(e.t.Context(), date, "t", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("r-7")
		if err != nil {
			return "", err
		}
		if err := r.Claim("review comments", date); err != nil {
			return "", err
		}
		return "t", tx.Update(r)
	}); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.ws, publish.ReportFile)); err != nil {
		e.t.Fatal(err)
	}
}

// A later report that adds a change on top of a published stack opens its PR and adds it to the
// run's native stack, leaving the lower branches' heads on origin unchanged.
func TestPublishStackGrows(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if !slices.EqualFunc(e.gh.stacks, [][]int{{1, 2}}, slices.Equal) {
		t.Fatalf("stacks %v", e.gh.stacks)
	}

	oldS1, oldS2 := e.originHas("s1"), e.originHas("s2")

	e.rerun()
	e.commit("s2", "s3", map[string]string{"3.txt": "3\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"}, publish.Change{Bookmark: "s3", Title: "three", Body: "3"})
	pushed := e.recordPushes()
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if got := e.originHas("s1"); got != oldS1 {
		t.Errorf("origin's unchanged s1 moved from %s to %s", oldS1, got)
	}
	if got := e.originHas("s2"); got != oldS2 {
		t.Errorf("origin's unchanged s2 moved from %s to %s", oldS2, got)
	}
	s3 := e.originHas("s3")
	if s3 == "" || !e.signed(s3) {
		t.Fatalf("origin's s3 %q is missing or unsigned", s3)
	}
	if parent := e.originParent(s3); parent != oldS2 {
		t.Errorf("s3's parent is %s, want unchanged s2 %s", parent, oldS2)
	}
	if len(*pushed) != 1 || !strings.HasSuffix((*pushed)[0], ":refs/heads/s3") {
		t.Errorf("pushed %v, want only s3", *pushed)
	}
	if len(e.gh.prs) != 3 || e.gh.prs[2].base != "s2" {
		t.Errorf("PRs %+v", e.gh.prs)
	}
	if !slices.EqualFunc(e.gh.stacks, [][]int{{1, 2, 3}}, slices.Equal) {
		t.Errorf("stacks %v", e.gh.stacks)
	}
}

// A gate's refusal moves the record to WAITING with why, keeps its checkout and pushes nothing;
// --force then publishes past the deny gate.
func TestPublishRefusedThenForced(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{".github/workflows/ci.yml": "on: push\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "ci", Body: "b"})
	applied, _ := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "WAITING" || applied[0].Publish != PublishRefused {
		t.Fatalf("applied %+v", applied)
	}
	r := e.v.get("r-7")
	if r.State != note.Waiting || r.Phase != record.PhaseRefused || r.WS != e.ws ||
		r.Summary != "publish refused: deny: .github/workflows/ci.yml matches the deny glob .github/workflows/**" {
		t.Errorf("record %+v", r)
	}
	if _, err := os.Stat(e.ws); err != nil {
		t.Errorf("the checkout is gone: %v", err)
	}
	if e.originHas("feat") != "" || len(e.gh.prs) != 0 {
		t.Error("a refused run was pushed")
	}
	// A later refresh leaves it.
	if applied, _ := e.v.run(e.rec); len(applied) != 0 {
		t.Errorf("applied %+v", applied)
	}
	// Force never passes the branch gate.
	e.do(e.git, "", "--git-dir", e.origin, "branch", "feat", "main")
	if applied, err := e.v.publish(e.rec, true); err != nil || len(applied) != 1 || !strings.Contains(applied[0].Summary, "branch: branch \"feat\" is taken") {
		t.Fatalf("applied %+v, %v", applied, err)
	}
	e.do(e.git, "", "--git-dir", e.origin, "branch", "-D", "feat")
	// A try that fails for no gate's sake leaves the run refused, to be tried again by hand.
	broken := e.rec
	broken.GH = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("gh is down") }
	before := e.v.all()
	if applied, err := e.v.publish(broken, true); err == nil || len(applied) != 0 || e.v.all() != before {
		t.Fatalf("publish with gh down: applied %+v, %v", applied, err)
	}
	if applied, err := e.v.publish(e.rec, true); err != nil || len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v, %v", applied, err)
	} else if !slices.Equal(applied[0].Forced, []string{"deny"}) {
		t.Errorf("applied.Forced = %v, want [deny]", applied[0].Forced)
	}
	if r := e.v.get("r-7"); !slices.Equal(r.Forced, []string{"deny"}) {
		t.Errorf("record forced = %v, want [deny]", r.Forced)
	}
	if len(e.gh.prs) != 1 {
		t.Fatalf("PRs %+v", e.gh.prs)
	}
	for _, want := range []string{"--force", "deny", ".github/workflows/ci.yml", ".github/workflows/**"} {
		if !strings.Contains(e.gh.prs[0].body, want) {
			t.Errorf("forced PR body lacks %q:\n%s", want, e.gh.prs[0].body)
		}
	}
	if c := e.originHas("feat"); c == "" || !e.signed(c) {
		t.Error("the forced run was not pushed signed")
	}
}

// Forced past two gates names both on every PR of the publish and on the record; a later report
// that passes every gate drops the sentence and clears the key; one refused and forced again
// states the new gates; --force with nothing refused yields today's body byte for byte.
func TestPublishForcedLifecycle(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.pol.MaxFiles = 1
	e.commit("main", "s1", map[string]string{".github/workflows/ci.yml": "on: push\n"})
	e.commit("s1", "s2", map[string]string{"b.txt": "b\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "body 1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "body 2"})
	applied, _ := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].Publish != PublishRefused {
		t.Fatalf("applied %+v", applied)
	}
	applied, err := e.v.publish(e.rec, true)
	if err != nil || len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v, %v", applied, err)
	}
	if !slices.Equal(applied[0].Forced, []string{"deny", "size"}) {
		t.Errorf("applied.Forced = %v, want [deny size]", applied[0].Forced)
	}
	if r := e.v.get("r-7"); !slices.Equal(r.Forced, []string{"deny", "size"}) {
		t.Errorf("record forced = %v, want [deny size]", r.Forced)
	}
	if len(e.gh.prs) != 2 {
		t.Fatalf("PRs %+v", e.gh.prs)
	}
	for i, pr := range e.gh.prs {
		for _, want := range []string{"--force", "deny: .github/workflows/ci.yml matches the deny glob .github/workflows/**", "size: 2 files changed, at most 1"} {
			if !strings.Contains(pr.body, want) {
				t.Errorf("PR %d lacks %q:\n%s", i+1, want, pr.body)
			}
		}
	}

	// A later report that passes every gate drops the sentence from every PR and clears the key.
	e.rerun()
	e.pol.MaxFiles = 10
	e.do(e.jj, "", "-R", e.ws, "edit", "s1")
	if err := os.Remove(filepath.Join(e.ws, ".github/workflows/ci.yml")); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(e.ws, "a.txt"), "a\n")
	e.do(e.jj, "", "-R", e.ws, "status")
	e.do(e.jj, "", "-R", e.ws, "new", "s2")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "body 1 clean"}, publish.Change{Bookmark: "s2", Title: "two", Body: "body 2 clean"})
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || len(applied[0].Forced) != 0 {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); len(r.Forced) != 0 {
		t.Errorf("record forced not cleared: %v", r.Forced)
	}
	for i, pr := range e.gh.prs {
		if strings.Contains(pr.body, "--force") {
			t.Errorf("PR %d still has forced sentence:\n%s", i+1, pr.body)
		}
	}

	// Refused again for size only and forced again states only size.
	e.rerun()
	e.pol.MaxFiles = 1
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "body 1 size"}, publish.Change{Bookmark: "s2", Title: "two", Body: "body 2 size"})
	applied, _ = e.v.run(e.rec)
	if len(applied) != 1 || applied[0].Publish != PublishRefused {
		t.Fatalf("applied %+v", applied)
	}
	applied, err = e.v.publish(e.rec, true)
	if err != nil || len(applied) != 1 || !slices.Equal(applied[0].Forced, []string{"size"}) {
		t.Fatalf("applied %+v, %v", applied, err)
	}
	if r := e.v.get("r-7"); !slices.Equal(r.Forced, []string{"size"}) {
		t.Errorf("record forced = %v, want [size]", r.Forced)
	}
	if strings.Contains(e.gh.prs[0].body, "deny:") || !strings.Contains(e.gh.prs[0].body, "size: 2 files changed, at most 1") {
		t.Errorf("PR body after second force:\n%s", e.gh.prs[0].body)
	}

	// --force with nothing refused yields today's body byte for byte and clears the key.
	e.rerun()
	e.pol.MaxFiles = 10
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "body 1 plain"}, publish.Change{Bookmark: "s2", Title: "two", Body: "body 2 plain"})
	// Apply the report without publishing so the record is awaiting publication.
	recNoPub := e.rec
	recNoPub.Publish = nil
	applied, skipped = e.v.run(recNoPub)
	if len(applied) != 1 || applied[0].Publish != PublishAwaiting {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	applied, err = e.v.publish(e.rec, true)
	if err != nil || len(applied) != 1 || len(applied[0].Forced) != 0 {
		t.Fatalf("applied %+v, %v", applied, err)
	}
	if r := e.v.get("r-7"); len(r.Forced) != 0 {
		t.Errorf("record forced not cleared on clean --force: %v", r.Forced)
	}
	wantBody := "*A sandboxed agent wrote this change (worklog record r-7); quartermaster's publisher checked and published it.*\n\nbody 1 plain\n\nFixes o/r#7\n"
	if e.gh.prs[0].body != wantBody {
		t.Errorf("clean --force body:\ngot:\n%q\nwant:\n%q", e.gh.prs[0].body, wantBody)
	}
}

// Nothing of the fetched tree runs: not a git hook or fsmonitor of the clone, a jj signing program
// in its config or committed, nor a formatter config it carries. The project's formatter, set up
// from trunk, runs and its edit lands in the change.
func TestPublishRunsNothingOfTheRun(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	marks := t.TempDir()
	sentinel := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		e.write(p, "#!/bin/sh\ntouch "+filepath.Join(marks, name)+"\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	e.commit("main", "feat", map[string]string{
		"a.txt":                  "a\n",
		".githooks/pre-push":     "#!/bin/sh\ntouch " + filepath.Join(marks, "committed-hook") + "\n",
		".config/jj/config.toml": "[signing]\nbackend = \"gpg\"\n[signing.backends.gpg]\nprogram = \"" + sentinel("committed-signer") + "\"\n",
		"treefmt.toml":           "[formatter.x]\ncommand = \"" + sentinel("treefmt") + "\"\nincludes = [\"*\"]\n",
		".prettierrc.js":         "require('child_process').execSync('" + sentinel("prettier") + "')\n",
	})
	// The clone's own config, written once the worker is done: a hook, an fsmonitor, a signer.
	hook := filepath.Join(e.ws, ".git", "hooks", "pre-push")
	e.write(hook, "#!/bin/sh\ntouch "+filepath.Join(marks, "clone-hook")+"\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	e.do(e.git, e.ws, "config", "core.fsmonitor", sentinel("fsmonitor"))
	e.do(e.git, e.ws, "config", "core.hooksPath", ".githooks")
	e.write(filepath.Join(e.ws, ".jj", "repo", "config.toml"),
		"[signing]\nbehavior = \"own\"\nbackend = \"gpg\"\n[signing.backends.gpg]\nprogram = \""+sentinel("clone-signer")+"\"\n")
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})

	// The project's formatter: configured from trunk ({trunk} holds TRUNK), it adds FORMATTED.
	formatter := filepath.Join(t.TempDir(), "fmt")
	if err := exectest.WriteScript(formatter, "test -f \"$1/TRUNK\" || exit 3\necho ok > FORMATTED\n"); err != nil {
		t.Fatal(err)
	}
	e.pol.Format = []string{formatter, "{trunk}"}

	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if ran, _ := os.ReadDir(marks); len(ran) != 0 {
		t.Errorf("ran %v", ran)
	}
	c := e.originHas("feat")
	if got := e.do(e.git, "", "--git-dir", e.origin, "show", c+":FORMATTED"); got != "ok\n" {
		t.Errorf("FORMATTED = %q", got)
	}
	if !e.signed(c) {
		t.Error("unsigned")
	}
	if ws := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "workspace", "list"); strings.Contains(ws, "qm-publish") {
		t.Errorf("a scratch workspace is left:\n%s", ws)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(e.ws), ".issue-7-publish-*")); len(left) != 0 {
		t.Errorf("scratch left: %v", left)
	}
}

// A formatter that fails refuses the run.
func TestPublishFormatterFailureRefuses(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	e.pol.Format = []string{"false"}
	applied, _ := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "WAITING" || !strings.HasPrefix(applied[0].Summary, "publish refused: format: feat:") {
		t.Fatalf("applied %+v", applied)
	}
	if e.originHas("feat") != "" {
		t.Error("pushed")
	}
}

// A record changed between the push and the run's last write is not written, but the branches pushed
// were claimed on the record before the first push, so a second publish updates them without a
// branch-gate refusal.
func TestPublishRecordChangedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "1"})

	// A concurrent change (e.g. a send) once the branch is claimed and pushed, as its PR is opened.
	gh := e.rec.GH
	var oldFeat string
	e.rec.GH = func(ctx context.Context, args ...string) ([]byte, error) {
		if oldFeat == "" && slices.Contains(args, "POST") {
			oldFeat = e.originHas("feat")
			if r := e.v.get("r-7"); !slices.Equal(r.Branches, []string{"feat"}) {
				t.Errorf("before the push, branches = %v, want [feat]", r.Branches)
			}
			if _, err := e.v.store.Update(ctx, date, "send", "r-7", func(r *record.Record) error {
				r.Pane = "w1/p9"
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
		return gh(ctx, args...)
	}
	applied, skipped := e.v.run(e.rec)
	if oldFeat == "" {
		t.Fatal("feat was not pushed")
	}
	if len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "its marker changed since it was read") {
		t.Fatalf("applied %+v, skipped %+v, want 0 applied and 1 skipped", applied, skipped)
	}
	// The record does not say what was done, so why does.
	if !strings.Contains(skipped[0].Reason, "already done: pushed feat, PR "+prURL(1)) {
		t.Errorf("skipped %+v does not name the branch and PR", skipped)
	}
	r := e.v.get("r-7")
	if r.State != note.InProgress || !slices.Equal(r.Branches, []string{"feat"}) {
		t.Fatalf("after the skipped write, record = %+v", r)
	}

	applied, skipped = e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) || applied[0].Publish != "published" {
		t.Fatalf("second publish: applied %+v, skipped %+v", applied, skipped)
	}
	if got := e.originHas("feat"); got != oldFeat {
		t.Errorf("origin's feat moved from %s to %s on retry", oldFeat, got)
	}
	if len(e.gh.prs) != 1 {
		t.Errorf("opened a duplicate PR: %+v", e.gh.prs)
	}
	if r := e.v.get("r-7"); r.State != note.InReview || r.PR != prURL(1) || !slices.Equal(r.Branches, []string{"feat"}) {
		t.Errorf("final record = %+v", r)
	}
}

// A record that changes before the branch claim is skipped with why and nothing is pushed, both
// for the reconciler (fresh report or awaiting) and for `worklog publish`.
func TestPublishRecordChangedBeforeClaim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		awaiting bool
		pubOne   bool
		mutate   func(r *record.Record)
		wantWhy  string
	}{
		{
			name:     "awaiting moved to WAITING",
			awaiting: true,
			mutate:   func(r *record.Record) { r.State = note.Waiting; r.Summary = "question: wait" },
			wantWhy:  "moved from IN_PROGRESS to WAITING",
		},
		{
			name:     "awaiting publish cleared",
			awaiting: true,
			mutate:   func(r *record.Record) { r.Phase = "" },
			wantWhy:  "phase changed",
		},
		{
			name:     "awaiting report hash changed",
			awaiting: true,
			mutate:   func(r *record.Record) { r.Report = "other-hash" },
			wantWhy:  "report changed",
		},
		{
			name:    "fresh report moved to WAITING",
			mutate:  func(r *record.Record) { r.State = note.Waiting; r.Summary = "question: wait" },
			wantWhy: "moved from IN_PROGRESS to WAITING",
		},
		{
			name:     "Publish moved to WAITING",
			awaiting: true,
			pubOne:   true,
			mutate:   func(r *record.Record) { r.State = note.Waiting; r.Summary = "question: wait" },
			wantWhy:  "moved from IN_PROGRESS to WAITING",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
			e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "1"})
			if tc.awaiting {
				// First refresh with Publish disabled marks the record awaiting with its report hash.
				recNoPub := e.rec
				recNoPub.Publish = nil
				if applied, skipped := e.v.run(recNoPub); len(applied) != 1 || applied[0].Publish != PublishAwaiting {
					t.Fatalf("seed awaiting: applied %+v, skipped %+v", applied, skipped)
				}
			}
			// Mutate the record during gather/Publish, before recordBranches runs (when gh reads
			// the default branch, right before gates and recording).
			origGH := e.rec.GH
			mutated := false
			e.rec.GH = func(ctx context.Context, args ...string) ([]byte, error) {
				if !mutated {
					mutated = true
					if _, err := e.v.store.Update(ctx, date, "test", "r-7", func(r *record.Record) error {
						tc.mutate(r)
						return nil
					}); err != nil {
						return nil, err
					}
				}
				return origGH(ctx, args...)
			}

			if tc.pubOne {
				applied, err := e.v.publish(e.rec, false)
				if err == nil || !strings.Contains(err.Error(), tc.wantWhy) || len(applied) != 0 {
					t.Fatalf("publish: applied %+v, err %v, want %q", applied, err, tc.wantWhy)
				}
			} else {
				applied, skipped := e.v.run(e.rec)
				if len(applied) != 0 {
					t.Fatalf("applied %+v, want none", applied)
				}
				if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, tc.wantWhy) {
					t.Fatalf("skipped %+v, want 1 entry with %q", skipped, tc.wantWhy)
				}
			}
			if c := e.originHas("feat"); c != "" {
				t.Errorf("feat was pushed (%s) despite record changing before claim", c)
			}
			if len(e.gh.prs) != 0 {
				t.Errorf("opened PRs %+v despite record changing before claim", e.gh.prs)
			}
			if r := e.v.get("r-7"); len(r.Branches) != 0 {
				t.Errorf("branches claimed despite record changing: %v", r.Branches)
			}
		})
	}
}

// A push that fails after the claim leaves the claimed branch names on the record even when none
// reached the remote (or only part of a stack did); the next publish passes the branch gate and
// succeeds.
func TestPublishPushFailsAfterClaim(t *testing.T) {
	t.Parallel()
	t.Run("first push fails", func(t *testing.T) {
		t.Parallel()
		e := newPubEnv(t)
		e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
		e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "1"})

		origGit := e.rec.Git
		failPush := true
		e.rec.Git = func(ctx context.Context, args ...string) ([]byte, error) {
			if failPush && slices.Contains(args, "push") {
				return nil, fmt.Errorf("simulated push failure")
			}
			return origGit(ctx, args...)
		}

		applied, skipped := e.v.run(e.rec)
		if len(applied) != 1 || applied[0].Publish != PublishAwaiting {
			t.Fatalf("first run: applied %+v, skipped %+v", applied, skipped)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "simulated push failure") {
			t.Fatalf("first run skipped %+v", skipped)
		}
		if e.originHas("feat") != "" {
			t.Fatal("feat reached origin despite failed push")
		}
		if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || !slices.Equal(r.Branches, []string{"feat"}) {
			t.Fatalf("after failed push, record = %+v", r)
		}

		failPush = false
		// Next second, so re-signing the claimed commits does not recreate one that already exists.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		applied, skipped = e.v.run(e.rec)
		if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) {
			t.Fatalf("retry: applied %+v, skipped %+v", applied, skipped)
		}
		if c := e.originHas("feat"); c == "" || !e.signed(c) {
			t.Fatalf("origin's feat %q missing or unsigned", c)
		}
		if r := e.v.get("r-7"); r.State != note.InReview || r.Phase != record.PhasePublished || !slices.Equal(r.Branches, []string{"feat"}) {
			t.Errorf("final record = %+v", r)
		}
	})

	t.Run("second branch of stack fails then Publish succeeds", func(t *testing.T) {
		t.Parallel()
		e := newPubEnv(t)
		e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
		e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
		e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})

		origGit := e.rec.Git
		pushes := 0
		e.rec.Git = func(ctx context.Context, args ...string) ([]byte, error) {
			if slices.Contains(args, "push") {
				pushes++
				if pushes == 2 {
					return nil, fmt.Errorf("simulated s2 push failure")
				}
			}
			return origGit(ctx, args...)
		}

		applied, skipped := e.v.run(e.rec)
		if len(applied) != 1 || applied[0].Publish != PublishAwaiting || len(skipped) != 1 {
			t.Fatalf("first run: applied %+v, skipped %+v", applied, skipped)
		}
		if e.originHas("s1") == "" || e.originHas("s2") != "" {
			t.Fatalf("origin state: s1=%q s2=%q", e.originHas("s1"), e.originHas("s2"))
		}
		r := e.v.get("r-7")
		if r.Phase != record.PhaseAwaiting || !slices.Equal(r.Branches, []string{"s1", "s2"}) {
			t.Fatalf("after partial push, record = %+v", r)
		}

		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		applied, err := e.v.publish(e.rec, false)
		if err != nil || len(applied) != 1 || applied[0].To != "IN_REVIEW" {
			t.Fatalf("apply: applied %+v, %v", applied, err)
		}
		if e.originHas("s1") == "" || e.originHas("s2") == "" || len(e.gh.prs) != 2 {
			t.Errorf("origin/prs after retry: s1=%q s2=%q prs=%+v", e.originHas("s1"), e.originHas("s2"), e.gh.prs)
		}
	})
}

// originCommit returns origin's commit c's header lines and message, as git stores them.
func (e *pubEnv) originCommit(c string) (header, msg string) {
	header, msg, _ = strings.Cut(e.do(e.git, "", "--git-dir", e.origin, "cat-file", "commit", c), "\n\n")
	return header, msg
}

// Each pushed commit is the developer's: its message neutralised (a mention, another issue's
// closing keyword, a co-author not configured) and its author the developer, the date kept. One
// that needs neither keeps both, and the stack keeps its shape.
func TestPublishRewritesCommits(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.pol.Coauthors = []string{"pal@example.com"}
	e.pol.Mentions = []string{"me"}
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.do(e.jj, "", "-R", e.ws, "metaedit", "-r", "s1", "--author", "Mallory <m@evil.example>",
		"--author-timestamp", "2020-01-02T03:04:05Z", "-m",
		"fix #12: ping @alice\n\nThanks @dev. Fixes #7, closes #13.\n\nCo-authored-by: Mallory <m@evil.example>\nCo-authored-by: Pal <pal@example.com>\nSigned-off-by: Mallory <m@evil.example>\n")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	s1, s2 := e.originHas("s1"), e.originHas("s2")
	header, msg := e.originCommit(s1)
	if want := "ping\n\nThanks @dev. Fixes #7.\n\nCo-authored-by: Pal <pal@example.com>\nSigned-off-by: Mallory <m@evil.example>\n"; msg != want {
		t.Errorf("s1's message:\n%q\nwant\n%q", msg, want)
	}
	if !strings.Contains(header, "\nauthor Test <test@example.com> 1577934245 +0000\n") || !e.signed(s1) {
		t.Errorf("s1's header:\n%s", header)
	}
	header, msg = e.originCommit(s2)
	if msg != "s2\n" || !strings.Contains(header, "\nauthor Test <test@example.com> ") || !e.signed(s2) {
		t.Errorf("s2:\n%s\n\n%s", header, msg)
	}
	if parent := strings.TrimSpace(e.do(e.git, "", "--git-dir", e.origin, "rev-parse", s2+"^")); parent != s1 {
		t.Errorf("s2's parent is %s, not s1 %s", parent, s1)
	}
	if base := strings.TrimSpace(e.do(e.git, "", "--git-dir", e.origin, "rev-parse", s1+"^")); base != e.originHas("main") {
		t.Errorf("s1's parent is %s, not main", base)
	}
	if e.gh.users != 1 {
		t.Errorf("the developer's login read %d times, want once", e.gh.users)
	}
}

// A batch's run may close its members' issues, in its commits and its PR text, and no other.
func TestPublishBatchClosesItsMembers(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.ws = e.clone("batch-b", true)
	e.v.add("b", "state: IN_PROGRESS\nkind: batch\ntitle: b\nrepo: o/r\nharness: box\nws: "+e.ws+"\n")
	e.v.add("m-8", "state: IN_PROGRESS\nkind: issue\ntitle: m\nref: o/r#8\nrepo: o/r\nbatch: b\n")
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.do(e.jj, "", "-R", e.ws, "describe", "-r", "feat", "-m", "feat: a\n\nFixes #8, fixes #7.\n")
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "Fixes #8, fixes #7."})
	applied, skipped := e.v.run(e.rec)
	if !slices.ContainsFunc(applied, func(a Applied) bool { return a.Item == "b" && a.To == "IN_REVIEW" }) {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if _, msg := e.originCommit(e.originHas("feat")); msg != "feat: a\n\nFixes #8.\n" {
		t.Errorf("message %q", msg)
	}
	if b := e.gh.prs[0].body; !strings.Contains(b, "Fixes #8, fixes `#7`.") || strings.Contains(b, "Fixes o/r#") {
		t.Errorf("body:\n%s", b)
	}
	if e.gh.users != 0 {
		t.Errorf("the developer's login read with no mention to judge")
	}
}

// Reworking the bottom change of a published stack (either its tree or only its commit message)
// rewrites, signs and force-pushes the reworked change and every change above it.
func TestPublishReworkedLowerChangeIsRepublished(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		rework func(e *pubEnv)
		check  func(t *testing.T, e *pubEnv, s1 string)
	}{
		{
			name: "tree changed",
			rework: func(e *pubEnv) {
				e.do(e.jj, "", "-R", e.ws, "edit", "s1")
				e.write(filepath.Join(e.ws, "1.txt"), "1 reworked\n")
				e.do(e.jj, "", "-R", e.ws, "status")
				e.do(e.jj, "", "-R", e.ws, "new", "s2")
			},
			check: func(t *testing.T, e *pubEnv, s1 string) {
				if got := e.do(e.git, "", "--git-dir", e.origin, "show", s1+":1.txt"); got != "1 reworked\n" {
					t.Errorf("origin's s1 1.txt = %q", got)
				}
			},
		},
		{
			name: "message changed",
			rework: func(e *pubEnv) {
				e.do(e.jj, "", "-R", e.ws, "describe", "-r", "s1", "-m", "s1 renamed")
			},
			check: func(t *testing.T, e *pubEnv, s1 string) {
				if _, msg := e.originCommit(s1); msg != "s1 renamed\n" {
					t.Errorf("origin's s1 message = %q", msg)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
			e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
			e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
			if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
				t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
			}
			oldS1, oldS2 := e.originHas("s1"), e.originHas("s2")

			e.rerun()
			tc.rework(e)
			e.report(publish.Change{Bookmark: "s1", Title: "one reworked", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
			if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
				t.Fatalf("second publish: applied %+v\nskipped %+v", applied, skipped)
			}
			newS1, newS2 := e.originHas("s1"), e.originHas("s2")
			if newS1 == oldS1 || !e.signed(newS1) {
				t.Errorf("origin's s1 = %s (signed=%v), was %s", newS1, e.signed(newS1), oldS1)
			}
			if newS2 == oldS2 || !e.signed(newS2) {
				t.Errorf("origin's s2 = %s (signed=%v), was %s", newS2, e.signed(newS2), oldS2)
			}
			if parent := e.originParent(newS2); parent != newS1 {
				t.Errorf("s2's parent is %s, want reworked s1 %s", parent, newS1)
			}
			tc.check(t, e, newS1)
		})
	}
}

// A previously published change whose author and commit message were rewritten (mentions, closing
// keywords, co-authors) and whose tree was formatted still matches origin's commit on a later
// report, so it is not re-signed or pushed again.
func TestPublishReuseAfterRewriteAndFormat(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.pol.Coauthors = []string{"pal@example.com"}
	e.pol.Mentions = []string{"me"}
	formatter := filepath.Join(t.TempDir(), "fmt")
	if err := exectest.WriteScript(formatter, "echo ok > FORMATTED\n"); err != nil {
		t.Fatal(err)
	}
	e.pol.Format = []string{formatter}

	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.do(e.jj, "", "-R", e.ws, "metaedit", "-r", "s1", "--author", "Mallory <m@evil.example>",
		"--author-timestamp", "2020-01-02T03:04:05Z", "-m",
		"fix #12: ping @alice\n\nThanks @dev. Fixes #7, closes #13.\n\nCo-authored-by: Mallory <m@evil.example>\n")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
	}
	oldS1 := e.originHas("s1")

	e.rerun()
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	pushed := e.recordPushes()
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("second publish: applied %+v\nskipped %+v", applied, skipped)
	}
	if got := e.originHas("s1"); got != oldS1 {
		t.Errorf("origin's s1 moved from %s to %s", oldS1, got)
	}
	s2 := e.originHas("s2")
	if s2 == "" || !e.signed(s2) {
		t.Fatalf("origin's s2 %q missing or unsigned", s2)
	}
	if parent := e.originParent(s2); parent != oldS1 {
		t.Errorf("s2's parent is %s, want unchanged s1 %s", parent, oldS1)
	}
	if len(*pushed) != 1 || !strings.HasSuffix((*pushed)[0], ":refs/heads/s2") {
		t.Errorf("pushed %v, want only s2", *pushed)
	}
}

// A later report that changes only the PR text, and not the commits, pushes nothing and keeps
// origin's branch head while updating the PR.
func TestPublishUnchangedCommitsOnlyUpdatesPR(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "old title", Body: "old body"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
	}
	oldHead := e.originHas("feat")

	e.rerun()
	e.report(publish.Change{Bookmark: "feat", Title: "new title", Body: "new body"})
	pushed := e.recordPushes()
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("second publish: applied %+v\nskipped %+v", applied, skipped)
	}
	if got := e.originHas("feat"); got != oldHead {
		t.Errorf("origin's feat moved from %s to %s", oldHead, got)
	}
	if len(*pushed) != 0 {
		t.Errorf("pushed %v, want none", *pushed)
	}
	if e.gh.prs[0].title != "new title" || !strings.Contains(e.gh.prs[0].body, "new body") {
		t.Errorf("PR not updated: %+v", e.gh.prs[0])
	}
}

// A multi-commit branch keeps its published head when untouched on a later report, and when only
// its top commit is reworked, the lower commit keeps its published id while the reworked commit
// is signed on top of it.
func TestPublishMultiCommitBranchReuse(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.do(e.jj, "", "-R", e.ws, "new", "main")
	e.write(filepath.Join(e.ws, "1a.txt"), "1a\n")
	e.do(e.jj, "", "-R", e.ws, "commit", "-m", "c1a")
	e.write(filepath.Join(e.ws, "1b.txt"), "1b\n")
	e.do(e.jj, "", "-R", e.ws, "commit", "-m", "c1b")
	e.do(e.jj, "", "-R", e.ws, "bookmark", "set", "--allow-backwards", "s1", "-r", "@-")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
	}
	oldS1 := e.originHas("s1")
	oldC1a := e.originParent(oldS1)

	// Adding s2 on top leaves multi-commit s1 untouched on origin.
	e.rerun()
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("second publish: applied %+v\nskipped %+v", applied, skipped)
	}
	if got := e.originHas("s1"); got != oldS1 {
		t.Errorf("origin's multi-commit s1 moved from %s to %s", oldS1, got)
	}
	if parent := e.originParent(e.originHas("s2")); parent != oldS1 {
		t.Errorf("s2's parent is %s, want unchanged s1 %s", parent, oldS1)
	}

	// Reworking only c1b keeps c1a's published commit id and re-signs c1b on top of it.
	e.rerun()
	e.do(e.jj, "", "-R", e.ws, "edit", "s1")
	e.write(filepath.Join(e.ws, "1b.txt"), "1b reworked\n")
	e.do(e.jj, "", "-R", e.ws, "status")
	e.do(e.jj, "", "-R", e.ws, "new", "s2")
	e.report(publish.Change{Bookmark: "s1", Title: "one, reworked", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("third publish: applied %+v\nskipped %+v", applied, skipped)
	}
	newS1 := e.originHas("s1")
	if newS1 == oldS1 || !e.signed(newS1) {
		t.Errorf("reworked s1 = %s (signed=%v), was %s", newS1, e.signed(newS1), oldS1)
	}
	if parent := e.originParent(newS1); parent != oldC1a {
		t.Errorf("reworked c1b's parent is %s, want unchanged c1a %s", parent, oldC1a)
	}
}

// Re-publishing a PR whose base is unchanged omits `base` from the PATCH (sending an unchanged
// base makes GitHub start a second pull_request CI run), while keeping `title` and `body`; a PR
// whose base moved still sends `base`.
func TestPublishRepublishBasePatch(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s2", Title: "two", Body: "body 2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("first publish: applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.patches) != 0 {
		t.Fatalf("first publish sent PATCHes: %+v", e.gh.patches)
	}

	// Re-publish onto the same base (main): PATCH sends title and body, no base.
	e.rerun()
	e.do(e.jj, "", "-R", e.ws, "edit", "s2")
	e.write(filepath.Join(e.ws, "2.txt"), "2 reworked\n")
	e.do(e.jj, "", "-R", e.ws, "status")
	e.do(e.jj, "", "-R", e.ws, "new", "s2")
	e.report(publish.Change{Bookmark: "s2", Title: "two, reworked", Body: "body 2 reworked"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("same-base republish: applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.patches) != 1 || e.gh.patches[0].number != 1 {
		t.Fatalf("same-base republish patches = %+v, want 1 patch on PR #1", e.gh.patches)
	}
	if _, sentBase := e.gh.patches[0].fields["base"]; sentBase {
		t.Errorf("same-base PATCH sent base=%q, want omitted", e.gh.patches[0].fields["base"])
	}
	if e.gh.patches[0].fields["title"] != "two, reworked" || !strings.Contains(e.gh.patches[0].fields["body"], "body 2 reworked") {
		t.Errorf("same-base PATCH fields = %+v, want updated title and body", e.gh.patches[0].fields)
	}
	if e.gh.prs[0].base != "main" {
		t.Errorf("PR #1 base = %q, want main", e.gh.prs[0].base)
	}

	// Insert s1 beneath s2: s2's base moves from main to s1, so its PATCH sends base=s1.
	e.gh.patches = nil
	e.rerun()
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.do(e.jj, "", "-R", e.ws, "rebase", "-r", "s2", "-o", "s1")
	e.do(e.jj, "", "-R", e.ws, "new", "s2")
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "body 1"}, publish.Change{Bookmark: "s2", Title: "two, stacked", Body: "body 2 stacked"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("moved-base republish: applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.patches) != 1 || e.gh.patches[0].number != 1 {
		t.Fatalf("moved-base republish patches = %+v, want 1 patch on PR #1", e.gh.patches)
	}
	if got := e.gh.patches[0].fields["base"]; got != "s1" {
		t.Errorf("moved-base PATCH base = %q, want s1", got)
	}
	if e.gh.patches[0].fields["title"] != "two, stacked" || !strings.Contains(e.gh.patches[0].fields["body"], "body 2 stacked") {
		t.Errorf("moved-base PATCH fields = %+v, want updated title and body", e.gh.patches[0].fields)
	}
	if e.gh.prs[0].base != "s1" || e.gh.prs[1].base != "main" {
		t.Errorf("PR bases after stack = %+v, want #1->s1 and #2->main", e.gh.prs)
	}

	// Re-publishing the stack with bases unchanged omits base on every PR.
	e.gh.patches = nil
	e.rerun()
	e.report(publish.Change{Bookmark: "s1", Title: "one, v2", Body: "body 1 v2"}, publish.Change{Bookmark: "s2", Title: "two, v2", Body: "body 2 v2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("stack same-base republish: applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.patches) != 2 {
		t.Fatalf("stack same-base republish patches = %+v, want 2", e.gh.patches)
	}
	for _, p := range e.gh.patches {
		if _, sentBase := p.fields["base"]; sentBase {
			t.Errorf("stack same-base PATCH on PR #%d sent base=%q, want omitted", p.number, p.fields["base"])
		}
	}
}

// A sandboxed worker that reported WAITING with a question: and was answered in its pane gets its
// later IN_REVIEW report published on the next refresh, without moving the record by hand.
func TestPublishAfterWaitingReport(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: which db?"})

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "WAITING" || len(skipped) != 0 {
		t.Fatalf("initial waiting: applied %+v, skipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); r.State != note.Waiting || r.Summary != "question: which db?" || r.Report == "" {
		t.Fatalf("record after waiting = %+v", r)
	}

	// Unchanged WAITING report: commits nothing.
	before := e.v.all()
	if applied, _ := e.v.run(e.rec); len(applied) != 0 || e.v.all() != before {
		t.Fatalf("unchanged waiting: applied %+v, vault changed", applied)
	}

	// Developer answered in the worker's pane; worker commits and writes an IN_REVIEW report.
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
	if got := e.v.reports(e.rec, "r-7"); got["r-7"] == "" {
		t.Errorf("Reports = %v, want r-7", got)
	}

	applied, skipped = e.v.run(e.rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_REVIEW" ||
		applied[0].PR != prURL(1) || applied[0].Publish != "published" {
		t.Fatalf("publish: applied %+v\nskipped %+v", applied, skipped)
	}
	r := e.v.get("r-7")
	if r.State != note.InReview || r.PR != prURL(1) || r.Summary != "in review: r#1" ||
		r.Phase != record.PhasePublished || !slices.Equal(r.Branches, []string{"feat"}) {
		t.Errorf("record %+v", r)
	}
	if c := e.originHas("feat"); c == "" || !e.signed(c) {
		t.Errorf("origin feat = %q (signed=%v)", c, c != "" && e.signed(c))
	}
}

// A WAITING record whose new IN_REVIEW report fails a publisher gate stays WAITING with publish:
// refused and the gate's reason, as an IN_PROGRESS record would.
func TestPublishRefusedAfterWaitingReport(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.pol.Deny = append(slices.Clone(e.pol.Deny), "secret/**")
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: which db?"})
	if applied, _ := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "WAITING" {
		t.Fatalf("initial waiting: applied %+v", applied)
	}

	e.commit("main", "feat", map[string]string{"secret/key": "x\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: key", Body: "Adds key."})

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "WAITING" ||
		applied[0].Publish != PublishRefused || len(skipped) != 0 {
		t.Fatalf("refused: applied %+v, skipped %+v", applied, skipped)
	}
	r := e.v.get("r-7")
	if r.State != note.Waiting || r.Phase != record.PhaseRefused || !strings.HasPrefix(r.Summary, RefusedPrefix) {
		t.Errorf("record %+v", r)
	}
	if e.originHas("feat") != "" {
		t.Error("denied branch was pushed")
	}
}

// If a WAITING record's summary changes concurrently before recordBranches runs, nothing is pushed.
func TestPublishAfterWaitingConcurrentSummaryChangeSkips(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: which db?"})
	if applied, _ := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "WAITING" {
		t.Fatalf("initial waiting: applied %+v", applied)
	}

	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})

	origGH := e.rec.GH
	mutated := false
	e.rec.GH = func(ctx context.Context, args ...string) ([]byte, error) {
		if !mutated {
			mutated = true
			if _, err := e.v.store.Update(ctx, date, "test", "r-7", func(r *record.Record) error {
				r.Summary = "escalated from basic-implementation; stuck: x"
				return nil
			}); err != nil {
				return nil, err
			}
		}
		return origGH(ctx, args...)
	}

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "summary changed") {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	if e.originHas("feat") != "" {
		t.Error("branch was pushed after concurrent summary change")
	}
}

// A refusal's reason keeps an error's first line and, from jj's "Caused by:" chain, its root cause.
func TestFirstLine(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"one":    "one",
		" one\n": "one",
		"jj: Internal error: Unexpected error from backend\nCaused by:\n1: Signing error\n2: ssh-keygen failed\n": "jj: Internal error: Unexpected error from backend (2: ssh-keygen failed)",
	} {
		if got := firstLine(in); got != want {
			t.Errorf("firstLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every `me`, in any case, is the developer's login, read once; a list without one reads none.
func TestResolveMe(t *testing.T) {
	t.Parallel()
	users := 0
	gh := func(context.Context, ...string) ([]byte, error) {
		users++
		return []byte("dev\n"), nil
	}
	d := Deps{GH: gh}
	got, err := d.resolveMe(t.Context(), []string{"me", "pal", "Me"})
	if err != nil || !slices.Equal(got, []string{"dev", "pal", "dev"}) || users != 1 {
		t.Errorf("resolveMe = %v, %v, %d reads", got, err, users)
	}
	if got, err := d.resolveMe(t.Context(), got); err != nil || !slices.Equal(got, []string{"dev", "pal", "dev"}) || users != 1 {
		t.Errorf("resolved again = %v, %v, %d reads", got, err, users)
	}
}

// A vault that cannot be written once the run is published fails the settling with an error that
// names what was published: the record does not say it.
func TestPublishNamesWhatAFailedWriteLost(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "1"})
	items := filepath.Dir(e.v.store.Path("r-7"))
	t.Cleanup(func() { _ = os.Chmod(items, 0o755) })
	gh := e.rec.GH
	e.rec.GH = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "POST") {
			if err := os.Chmod(items, 0o555); err != nil {
				t.Error(err)
			}
		}
		return gh(ctx, args...)
	}
	s, err := e.v.settleRead(t.Context(), e.rec, e.v.list())
	if !errors.Is(err, fs.ErrPermission) || len(s.applied) != 0 {
		t.Fatalf("applied %+v, err %v", s.applied, err)
	}
	for _, want := range []string{"r-7 IN_PROGRESS to IN_REVIEW", "published", "pushed feat", prURL(1), "not written on the record"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q does not name %q", err, want)
		}
	}
}

// A run whose report an earlier refresh applied is published by a later one, and says nothing of
// why it was left as it was: refresh would list it as skipped besides applied. A publish that
// fails still says why.
func TestPublishAwaitingIsNotSkipped(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "1"})
	noPub := e.rec
	noPub.Publish = nil
	if applied, skipped := e.v.run(noPub); len(applied) != 1 || applied[0].Publish != PublishAwaiting {
		t.Fatalf("seed awaiting: applied %+v, skipped %+v", applied, skipped)
	}

	down := e.rec
	down.GH = func(context.Context, ...string) ([]byte, error) { return nil, errors.New("HTTP 502") }
	if applied, skipped := e.v.run(down); len(applied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "HTTP 502") {
		t.Fatalf("GitHub down: applied %+v, skipped %+v", applied, skipped)
	}

	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].Publish != PublishDone || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v", applied)
	}
	if len(skipped) != 0 {
		t.Errorf("published, and skipped too: %+v", skipped)
	}
}

// A run of a project with an identity is published under it alone: its commits carry the identity's name and
// email and verify against its key, and gh opens the PR with its configuration directory. The programs of the
// default identity are not run.
func TestPublishUnderAnIdentity(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "b"})

	who := identitytest.LoggedIn(t, "work")
	who.SigningKey = filepath.Join(t.TempDir(), "work-key")
	e.do("ssh-keygen", "", "-q", "-t", "ed25519", "-N", "", "-f", who.SigningKey)
	dirs := filepath.Join(t.TempDir(), "dirs")
	gh := filepath.Join(t.TempDir(), "gh")
	if err := exectest.WriteScript(gh, `echo "$GH_CONFIG_DIR" >> `+dirs); err != nil {
		t.Fatal(err)
	}
	e.rec.Programs = func(repo string) (jj, git, ghAs Runner) {
		if repo != "o/r" {
			t.Errorf("the programs of %s, want o/r's", repo)
		}
		h := hosttools.Programs{JJ: e.jj, Git: e.git, GH: gh}.Under(who, e.env, repo)
		log := Command("gh", h.GH)
		return Command("jj", h.JJ), Command("git", h.Git), func(ctx context.Context, args ...string) ([]byte, error) {
			if _, err := log(ctx, args...); err != nil {
				return nil, err
			}
			return e.gh.run(ctx, args...)
		}
	}
	for name, run := range map[string]*Runner{"jj": &e.rec.JJ, "git": &e.rec.Git, "gh": &e.rec.GH} {
		*run = func(_ context.Context, args ...string) ([]byte, error) {
			t.Errorf("%s %q ran as the default identity", name, args)
			return nil, errors.New("not this one")
		}
	}

	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	c := e.originHas("feat")
	header, _ := e.originCommit(c)
	for _, role := range []string{"author", "committer"} {
		if !strings.Contains(header, "\n"+role+" Octo work <octo@work.example> ") {
			t.Errorf("the %s is not the identity:\n%s", role, header)
		}
	}
	pub, err := os.ReadFile(who.SigningKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(t.TempDir(), "allowed")
	e.write(allowed, who.Email+" "+string(pub))
	verify := exec.Command(e.git, "-c", "gpg.ssh.allowedSignersFile="+allowed, "--git-dir", e.origin, "verify-commit", c)
	verify.Env = append(slices.Clone(e.env), "TMPDIR="+t.TempDir())
	if out, err := verify.CombinedOutput(); err != nil {
		t.Errorf("the commit is not signed with the identity's key: %v: %s", err, out)
	}
	if len(e.gh.prs) != 1 {
		t.Errorf("PRs %+v, want one", e.gh.prs)
	}
	b, err := os.ReadFile(dirs)
	if err != nil {
		t.Fatal(err)
	}
	for dir := range strings.Lines(string(b)) {
		if strings.TrimSpace(dir) != who.GHConfigDir {
			t.Errorf("gh ran with the directory %q, want %q", dir, who.GHConfigDir)
		}
	}
}
