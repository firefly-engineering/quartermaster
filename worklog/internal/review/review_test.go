package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/ghstack"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

const date = "2026-12-20"

const twoComments = `[
 {"id":"a","location":"line","path":"a.go","start_line":12,"end_line":12,"comment_type":"issue","author":"user","content":"Handle nil."},
 {"id":"b","location":"review","path":null,"start_line":null,"end_line":null,"comment_type":"suggestion","author":"user","content":"Split the file."},
 {"id":"c","location":"review","path":null,"comment_type":"praise","author":"user","content":"Nice."}
]`

// gh is a fake gh executable: it appends its arguments to a log and answers the calls of a
// merge. Its stacks answer is stacksJSON.
func fakeGH(t *testing.T, stacksJSON, pulls string) (path, log string) {
	t.Helper()
	dir := t.TempDir()
	path, log = filepath.Join(dir, "gh"), filepath.Join(dir, "calls")
	body := `echo "$*" >> ` + log + `
case "$*" in
"api repos/o/r") echo '{"default_branch":"main"}' ;;
"api --paginate repos/o/r/pulls?state=open&per_page=100") echo '` + pulls + `' ;;
"api --paginate repos/o/r/stacks?per_page=100") echo '` + stacksJSON + `' ;;
"api --method PUT repos/o/r/pulls/9/merge-async") echo '{"status":"pending","details":{"uuid":"u1"}}' ;;
"api repos/o/r/pulls/9/merge-async/u1") echo '{"status":"merged"}' ;;
"pr merge 7 -R o/r --merge") ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := exectest.WriteScript(path, body); err != nil {
		t.Fatal(err)
	}
	return path, log
}

const (
	loneStack = `[]`
	lonePulls = `[{"number":7,"html_url":"u7","head":{"ref":"h7","sha":"s","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]`
	// a stack of #7 and #9, native.
	twoPulls = `[{"number":7,"html_url":"u7","head":{"ref":"h7","sha":"s","repo":{"full_name":"o/r"}},"base":{"ref":"main"}},` +
		`{"number":9,"html_url":"u9","head":{"ref":"h9","sha":"s","repo":{"full_name":"o/r"}},"base":{"ref":"h7"}}]`
	nativeStacks = `[{"open":true,"pull_requests":[{"number":7},{"number":9}]}]`
)

// freshFake stands in for dispatch.Dispatcher: it claims the record as a fresh dispatch does,
// and keeps the instruction.
type freshFake struct {
	engine      *engine.Engine
	mu          sync.Mutex
	instruction string
	comments    []runlog.DevComment
	sandboxed   bool // the agent it starts
	calls       int
	err         error
}

func (f *freshFake) DispatchTold(ctx context.Context, date, id string, instruction func(sandboxed bool) string) (dispatch.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.instruction = instruction(f.sandboxed)
	if f.err != nil {
		return dispatch.Result{}, f.err
	}
	_, err := (&record.Store{Engine: f.engine}).Update(ctx, date, "test", id, func(r *record.Record) error {
		r.Pane = "wZ/p50"
		return r.Claim("dispatched to a fresh agent", date)
	})
	return dispatch.Result{Pane: "wZ/p50"}, err
}

func (f *freshFake) SendBackTold(ctx context.Context, date, id, told string, comments []runlog.DevComment) (dispatch.Result, error) {
	f.comments = comments
	return f.DispatchTold(ctx, date, id, func(bool) string { return told })
}

type fixture struct {
	v        Reviewer
	rex      *rextest.Fake
	fresh    *freshFake
	out      *strings.Builder
	attached [][]string
	captured [][]string
	vault    string
	ghLog    string
}

// setup is a vault with IN_REVIEW record rv, whose pr is o/r#7 and worker pane wZ/p6, an idle
// agent; tuicr leaves comments.
func setup(t *testing.T, comments, stacks, pulls, answer string) *fixture {
	t.Helper()
	f := &fixture{rex: rextest.New(t), out: &strings.Builder{}, vault: t.TempDir()}
	r, err := record.Parse("rv", []byte("---\nstate: IN_REVIEW\nkind: issue\ntitle: T\nrepo: o/r\nref: o/r#3\npr: https://github.com/o/r/pull/7\npane: wZ/p6\n---\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.vault, record.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.vault, record.Dir, "rv.md"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	f.rex.Edit(func(s *rextest.State) {
		s.Workspace("wZ", "r")
		s.Agent(rex.Agent{Kind: "claude", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/r", Status: rex.Idle})
	})
	e := &engine.Engine{Repo: f.vault}
	f.fresh = &freshFake{engine: e}
	gh, log := fakeGH(t, stacks, pulls)
	f.ghLog = log
	api := ghstack.New(func(ctx context.Context, args ...string) ([]byte, error) {
		return command.Run(ctx, gh, "", nil, args)
	})
	api.Sleep = func(context.Context, time.Duration) error { return nil }
	f.v = Reviewer{
		Config: config.Config{
			Harness:     map[string]config.Harness{"claude": {Kind: "claude"}},
			Models:      []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}},
			TierMinimum: map[string]string{config.DefaultTier: "default"},
			Review:      config.Review{Command: []string{"tuicr", "--theme", "x"}},
		},
		Engine: e, Host: hosttools.Tools{Rex: f.rex.Client()},
		Attach: func(_ context.Context, _ string, argv []string) error {
			f.attached = append(f.attached, argv)
			return nil
		},
		Capture: func(_ context.Context, argv []string) ([]byte, error) {
			f.captured = append(f.captured, argv)
			return []byte(comments), nil
		},
		GH: api, Fresh: f.fresh, In: strings.NewReader(answer), Out: f.out,
	}
	return f
}

func (f *fixture) record(t *testing.T) *record.Record {
	t.Helper()
	r, err := (&record.Store{Engine: f.v.Engine}).Get("rv")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) ghCalls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.ghLog)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func (f *fixture) merged(t *testing.T) bool {
	t.Helper()
	c := f.ghCalls(t)
	return strings.Contains(c, "merge-async") && strings.Contains(c, "PUT") || strings.Contains(c, "pr merge")
}

// TestCommentsToLivePane: tuicr ran on the PR; its comments, but not the praise, go to the
// worker's idle agent with the PR's link, and the record returns to IN_PROGRESS.
func TestCommentsToLivePane(t *testing.T) {
	t.Parallel()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	res, err := f.v.Run(context.Background(), date, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Sent || res.Comments != 2 || res.Pane != "wZ/p6" {
		t.Fatalf("got %+v", res)
	}
	if got, want := f.attached, [][]string{{"tuicr", "--theme", "x", "pr", "https://github.com/o/r/pull/7"}}; !equal(got, want) {
		t.Errorf("tuicr ran as %q, want %q", got, want)
	}
	if got, want := f.captured, [][]string{{"tuicr", "--theme", "x", "review", "comments", "--session", "gh:o/r/pr/7"}}; !equal(got, want) {
		t.Errorf("comments read as %q, want %q", got, want)
	}
	w := f.rex.Writes()
	for _, want := range []string{"paste wZ/p6 ", "https://github.com/o/r/pull/7", "a.go:12: Handle nil.", "[suggestion] Split the file."} {
		if !strings.Contains(w, want) {
			t.Errorf("rex writes %q, want %q", w, want)
		}
	}
	if strings.Contains(w, "Nice.") {
		t.Errorf("praise was sent: %q", w)
	}
	if f.fresh.calls != 0 || f.merged(t) {
		t.Errorf("a fresh dispatch or a merge happened")
	}
	if r := f.record(t); r.State != note.InProgress || r.Summary != "review: 2 comments sent" {
		t.Errorf("record %s %q", r.State, r.Summary)
	}
}

// setupSandboxed is setup with a sandboxed harness ("box") on the record, and ws set as a
// fresh dispatch's checkout.
func setupSandboxed(t *testing.T, ws string) *fixture {
	t.Helper()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	f.fresh.sandboxed = true
	f.v.Config.Harness["box"] = config.Harness{Kind: "claude", Sandbox: config.SandboxPlaypen}
	if _, err := (&record.Store{Engine: f.v.Engine}).Update(context.Background(), date, "test", "rv", func(r *record.Record) error {
		r.WS = ws
		r.Harness = "box"
		r.Report = "oldhash"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestCommentsToSandboxedWorker: a sandboxed worker always receives review comments through a
// fresh re-dispatch, even when its old pane is still alive and idle — never by typing into the
// pane, which would skip clearing the previous run's report.
func TestCommentsToSandboxedWorker(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		alive bool
		ws    string
		named bool // sandboxed by its project's environment, not its harness's key
	}{
		{"alive idle pane", true, "/ws/o/r/issue-3", false},
		{"alive idle pane, by the environment", true, "/ws/o/r/issue-3", true},
		{"gone pane", false, "/ws/o/r/issue-3", false},
		{"gone session pane on sandboxed harness", false, "", false},
		{"gone session pane, by the environment", false, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setupSandboxed(t, tc.ws)
			if tc.named {
				f.v.Config.Harness["box"] = config.Harness{Kind: "claude"}
				f.v.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}}
				f.v.Config.Projects.Wildcards = map[string]config.Project{"o": {Environment: config.EnvironmentNames{"box"}}}
			}
			if !tc.alive {
				f.rex.Edit(func(s *rextest.State) { s.Sessions = nil; s.Workspace("wZ", "r") })
			}
			res, err := f.v.Run(context.Background(), date, "rv")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != Sent || res.Comments != 2 || res.Pane != "wZ/p50" {
				t.Fatalf("got %+v", res)
			}
			if w := f.rex.Writes(); w != "" {
				t.Errorf("rex was written to for a sandboxed worker:\n%s", w)
			}
			if f.fresh.calls != 1 {
				t.Fatalf("fresh dispatches: %d, want 1", f.fresh.calls)
			}
			for _, want := range []string{"https://github.com/o/r/pull/7", "a.go:12: Handle nil.", "[suggestion] Split the file.", "commit", "report"} {
				if !strings.Contains(f.fresh.instruction, want) {
					t.Errorf("fresh instruction lacks %q:\n%s", want, f.fresh.instruction)
				}
			}
			for _, not := range []string{"push", "IN_REVIEW", "move the work item", "Nice.", send.ClosingLead} {
				if strings.Contains(f.fresh.instruction, not) {
					t.Errorf("fresh instruction says %q:\n%s", not, f.fresh.instruction)
				}
			}
			if f.merged(t) {
				t.Errorf("a merge happened")
			}
			if r := f.record(t); r.State != note.InProgress || r.Summary != "review: 2 comments sent" || r.Pane != "wZ/p50" || r.Report != "" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// TestBusySandboxedWorker: a sandboxed worker whose pane is working or blocked is refused,
// leaving its comments in tuicr's session and dispatching nothing.
func TestBusySandboxedWorker(t *testing.T) {
	t.Parallel()
	for _, status := range []string{rex.Working, rex.Blocked} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f := setupSandboxed(t, "/ws/o/r/issue-3")
			f.rex.Edit(func(s *rextest.State) {
				s.Sessions = nil
				s.Workspace("wZ", "r")
				s.Agent(rex.Agent{Kind: "claude", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/r", Status: status})
			})
			if _, err := f.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), status) {
				t.Fatalf("got %v, want an error naming %s", err, status)
			}
			if f.rex.Writes() != "" || f.fresh.calls != 0 || f.record(t).State != note.InReview {
				t.Fatal("something was sent, dispatched, or changed")
			}
		})
	}
}

// TestCommentsToLiveUnsandboxedPane: an unsandboxed live worker — an unconfined harness, a
// session agent with no ws on a sandboxed harness, or a record with no harness recorded — keeps
// the unsandboxed instruction and closing line.
func TestCommentsToLiveUnsandboxedPane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		ws      string
		harness string
		flags   config.Flags
	}{
		{"unsandboxed fresh worker", "/ws/o/r/issue-3", "claude", config.Flags{}},
		{"session agent on sandboxed harness", "", "box", config.Flags{}},
		{"legacy record with no harness", "/ws/o/r/issue-3", "", config.Flags{}},
		{"with config and vault flags", "/ws/o/r/issue-3", "claude", config.Flags{Config: "/etc/worklog.toml", Vault: "/my vault/repo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t, twoComments, loneStack, lonePulls, "")
			f.v.Config.Harness["box"] = config.Harness{Kind: "claude", Sandbox: config.SandboxPlaypen}
			if tc.harness == "" {
				// Even when the nominal harness is sandboxed, a record with no harness is not.
				f.v.Config.Models = []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "box"}}}}
			}
			if _, err := (&record.Store{Engine: f.v.Engine}).Update(context.Background(), date, "test", "rv", func(r *record.Record) error {
				r.WS = tc.ws
				r.Harness = tc.harness
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.v.Exe, f.v.ClosingFlags = "/bin/worklog", tc.flags
			if _, err := f.v.Run(context.Background(), date, "rv"); err != nil {
				t.Fatal(err)
			}
			w := f.rex.Writes()
			closing := send.Closing(send.Item("rv"), filepath.Join(f.vault, record.Dir, "rv.md"), "/bin/worklog", tc.flags)
			for _, want := range []string{"Address them, push, and move the work item back to IN_REVIEW.", closing} {
				if !strings.Contains(w, want) {
					t.Errorf("rex writes lack %q:\n%s", want, w)
				}
			}
			if strings.Contains(w, send.ClosingSandboxed()) {
				t.Errorf("unsandboxed worker got ClosingSandboxed:\n%s", w)
			}
		})
	}
}

// TestCommentsToFreshDispatch: with the worker's pane gone, a fresh dispatch gets the comments
// as its instruction, and the record's summary says they were sent.
func TestCommentsToFreshDispatch(t *testing.T) {
	t.Parallel()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	f.rex.Edit(func(s *rextest.State) { s.Sessions = nil; s.Workspace("wZ", "r") })
	res, err := f.v.Run(context.Background(), date, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Sent || res.Pane != "wZ/p50" {
		t.Fatalf("got %+v", res)
	}
	if f.fresh.calls != 1 || !strings.Contains(f.fresh.instruction, "https://github.com/o/r/pull/7") || !strings.Contains(f.fresh.instruction, "Handle nil.") {
		t.Errorf("instruction %q", f.fresh.instruction)
	}
	if w := f.rex.Writes(); w != "" {
		t.Errorf("rex was written to: %s", w)
	}
	if r := f.record(t); r.State != note.InProgress || r.Summary != "review: 2 comments sent" {
		t.Errorf("record %s %q", r.State, r.Summary)
	}
}

// TestCommentsToPaneThatIsNoAgent: a pane that exists but runs only a shell is not a worker.
func TestCommentsToPaneThatIsNoAgent(t *testing.T) {
	t.Parallel()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	f.rex.Edit(func(s *rextest.State) {
		s.Sessions = nil
		s.Pane(rex.Pane{ID: "wZ/p6", Workspace: "wZ", Tab: "wZ/t6", Cwd: "/src/r"})
	})
	if _, err := f.v.Run(context.Background(), date, "rv"); err != nil {
		t.Fatal(err)
	}
	if f.fresh.calls != 1 {
		t.Fatalf("fresh dispatches: %d, want 1", f.fresh.calls)
	}
}

// TestBusyWorker: an agent that is working would take the comments into its turn: nothing is
// sent, and the record stays as it is.
func TestBusyWorker(t *testing.T) {
	t.Parallel()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	f.rex.Edit(func(s *rextest.State) {
		s.Sessions = nil
		s.Workspace("wZ", "r")
		s.Agent(rex.Agent{Kind: "claude", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/r", Status: rex.Working})
	})
	if _, err := f.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "working") {
		t.Fatalf("got %v, want an error naming the status", err)
	}
	if f.rex.Writes() != "" || f.fresh.calls != 0 || f.record(t).State != note.InReview {
		t.Fatal("something was sent or changed")
	}
}

// TestFreshFails: a fresh dispatch that fails leaves the record as it is.
func TestFreshFails(t *testing.T) {
	t.Parallel()
	f := setup(t, twoComments, loneStack, lonePulls, "")
	f.rex.Edit(func(s *rextest.State) { s.Sessions = nil })
	f.fresh.err = errors.New("no checkout")
	if _, err := f.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "no checkout") {
		t.Fatalf("got %v", err)
	}
	if r := f.record(t); r.State != note.InReview {
		t.Fatalf("record %s", r.State)
	}
}

// TestSandboxedFreshFailsWithLivePane: a failed fresh re-dispatch of a live sandboxed worker
// leaves the record as it is and does not claim its worker is gone.
func TestSandboxedFreshFailsWithLivePane(t *testing.T) {
	t.Parallel()
	f := setupSandboxed(t, "/ws/o/r/issue-3")
	f.fresh.err = errors.New("no checkout")
	_, err := f.v.Run(context.Background(), date, "rv")
	if err == nil || !strings.Contains(err.Error(), "no checkout") {
		t.Fatalf("got %v, want no checkout", err)
	}
	if strings.Contains(err.Error(), "worker is gone") {
		t.Errorf("error falsely claims worker is gone: %v", err)
	}
	if r := f.record(t); r.State != note.InReview {
		t.Fatalf("record %s", r.State)
	}
}

// TestNoCommentsDeclined: no comments asks the question, and anything but y changes nothing.
func TestNoCommentsDeclined(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"", "\n", "n\n", "no\n", "yes please\n", "x"} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			t.Parallel()
			f := setup(t, `[{"comment_type":"praise","content":"Nice."}]`, loneStack, lonePulls, answer)
			res, err := f.v.Run(context.Background(), date, "rv")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != Unchanged {
				t.Fatalf("got %+v", res)
			}
			if !strings.Contains(f.out.String(), "merge https://github.com/o/r/pull/7? [y/N] ") {
				t.Errorf("asked %q", f.out.String())
			}
			if f.merged(t) || f.rex.Writes() != "" || f.fresh.calls != 0 {
				t.Errorf("something was merged or sent: %s", f.ghCalls(t))
			}
			if r := f.record(t); r.State != note.InReview || r.Summary != "" {
				t.Errorf("record %s %q", r.State, r.Summary)
			}
		})
	}
}

// TestNoCommentsMerge: y merges a PR on the default branch with gh pr merge --merge.
func TestNoCommentsMerge(t *testing.T) {
	t.Parallel()
	f := setup(t, `[]`, loneStack, lonePulls, "y\n")
	res, err := f.v.Run(context.Background(), date, "rv")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Merged {
		t.Fatalf("got %+v", res)
	}
	if c := f.ghCalls(t); !strings.Contains(c, "pr merge 7 -R o/r --merge") || strings.Contains(c, "merge-async") {
		t.Errorf("gh calls:\n%s", c)
	}
	if f.record(t).State != note.InReview {
		t.Error("the record moved: refresh finishes a merged one")
	}
}

// TestMergeNativeStack: a PR in a native stack merges through merge-async on the stack's top,
// and the question says so.
func TestMergeNativeStack(t *testing.T) {
	t.Parallel()
	f := setup(t, `[]`, nativeStacks, twoPulls, "Y\n")
	if _, err := f.v.Run(context.Background(), date, "rv"); err != nil {
		t.Fatal(err)
	}
	c := f.ghCalls(t)
	if !strings.Contains(c, "api --method PUT repos/o/r/pulls/9/merge-async") || strings.Contains(c, "pr merge") {
		t.Errorf("gh calls:\n%s", c)
	}
	if q := f.out.String(); !strings.Contains(q, "#9") || !strings.Contains(q, "#7, #9") {
		t.Errorf("asked %q, want it to name the stack", q)
	}
}

// TestMergeChainNotNative: a chain that is no native stack is never merged: its top would merge
// into its parent branch.
func TestMergeChainNotNative(t *testing.T) {
	t.Parallel()
	f := setup(t, `[]`, `[]`, twoPulls, "y\n")
	if _, err := f.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "native stack") {
		t.Fatalf("got %v", err)
	}
	if f.merged(t) || f.out.Len() != 0 {
		t.Error("asked or merged")
	}
}

// TestNeverMergesOnError: tuicr failing, or its comments unreadable, asks nothing and merges
// nothing.
func TestNeverMergesOnError(t *testing.T) {
	t.Parallel()
	f := setup(t, `not json`, loneStack, lonePulls, "y\n")
	if _, err := f.v.Run(context.Background(), date, "rv"); err == nil {
		t.Fatal("want an error")
	}
	g := setup(t, `[]`, loneStack, lonePulls, "y\n")
	g.v.Attach = func(context.Context, string, []string) error { return errors.New("exit status 1") }
	if _, err := g.v.Run(context.Background(), date, "rv"); err == nil {
		t.Fatal("want an error")
	}
	if f.merged(t) || g.merged(t) || g.out.Len() != 0 {
		t.Error("asked or merged")
	}
}

// TestRefuses: no command, a record not in review, no pr.
func TestRefuses(t *testing.T) {
	t.Parallel()
	f := setup(t, `[]`, loneStack, lonePulls, "y\n")
	f.v.Config.Review.Command = nil
	if _, err := f.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "review.command") {
		t.Errorf("no command: %v", err)
	}
	g := setup(t, `[]`, loneStack, lonePulls, "y\n")
	if _, err := (&record.Store{Engine: g.v.Engine}).Update(context.Background(), date, "test", "rv", func(r *record.Record) error { r.PR = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := g.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "pr") {
		t.Errorf("no pr: %v", err)
	}
	h := setup(t, `[]`, loneStack, lonePulls, "y\n")
	if _, err := (&record.Store{Engine: h.v.Engine}).Update(context.Background(), date, "test", "rv", func(r *record.Record) error {
		return r.Claim("x", date)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.v.Run(context.Background(), date, "rv"); err == nil || !strings.Contains(err.Error(), "IN_REVIEW") {
		t.Errorf("not in review: %v", err)
	}
	for _, x := range []*fixture{f, g, h} {
		if len(x.attached) != 0 {
			t.Error("tuicr ran")
		}
	}
}

func TestParsePR(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/o/r/pull/7": "gh:o/r/pr/7",
		"o/r#7":                         "gh:o/r/pr/7",
	} {
		pr, err := ParsePR(in)
		if err != nil || pr.Session() != want {
			t.Errorf("%q: %v %v", in, pr, err)
		}
	}
	for _, in := range []string{"", "#7", "acme/ENG-4", "https://example.com/o/r/pull/7", "beadwork:o/r/bw-a1b2"} {
		if _, err := ParsePR(in); err == nil {
			t.Errorf("%q parsed", in)
		}
	}
}

func equal(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.Join(a[i], "\x00") != strings.Join(b[i], "\x00") {
			return false
		}
	}
	return true
}
