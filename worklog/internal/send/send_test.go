package send

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// date is the journal's date of every send; a record is not dated.
const date = "2026-10-16"

// testRecords are the records of the vault: a batch with a one-line prompt, two sends with a
// prompt to the IaC workspace, one of them with a relative indent, and a record with none.
var testRecords = []struct{ id, fm, to, prompt string }{
	{"batch-c", "state: TODO\nkind: issue\ntitle: Run batch\nrepo: o/trunk\n", "trunk", "/mass-implement arbora-partners/trunk #871 #819"},
	{"ask-iac", "state: TODO\nkind: send\ntitle: Deleter SA for IaC\nrepo: o/trunk\n", "IaC", "Please create the deleter SA.\n  Indented line.\nReply with links."},
	{"send-bare", "state: TODO\nkind: send\ntitle: Bare canary\n", "IaC", "Please do it."},
	{"bare", "state: TODO\nkind: send\ntitle: No prompt\n", "", ""},
	{"decide", "state: WAITING\nkind: decision\ntitle: Pick the cache layout\nrepo: o/trunk\nsummary: two layouts, one disk\nref: o/trunk#12\n", "", ""},
	{"finished", "state: DONE\nkind: issue\ntitle: Old\nrepo: o/trunk\n", "", ""},
	{"claimed", "state: IN_PROGRESS\nkind: issue\ntitle: Taken\nrepo: o/trunk\n", "trunk", "Do the thing."},
}

// writeRecord writes record id into the vault's items directory, with prompt block to and text
// when to is not empty.
func writeRecord(t *testing.T, vault, id, fm, to, text string) {
	t.Helper()
	r, err := record.Parse(id, []byte("---\n"+fm+"---\n"))
	if err != nil {
		t.Fatal(err)
	}
	if to != "" {
		if err := r.SetPrompt(to, text); err != nil {
			t.Fatal(err)
		}
	}
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vault, record.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, record.Dir, id+".md"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// getRecord reads record id back.
func getRecord(t *testing.T, vault, id string) *record.Record {
	t.Helper()
	r, err := (&record.Store{Engine: &engine.Engine{Repo: vault}}).Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// recordPath is the file of record id.
func recordPath(vault, id string) string { return filepath.Join(vault, record.Dir, id+".md") }

// setup returns a vault holding the note and a Sender wired to a fake rex: workspaces trunk
// (wZ) and IaC (wX), the sessions of projects o/trunk and o/iac, with a claude agent in each
// checkout, trunk's with status. A spawn's tab is wZ/t9, its pane wZ/p9.
func setup(t *testing.T, status string) (vault string, s Sender, f *rextest.Fake) {
	t.Helper()
	vault = t.TempDir()
	for _, r := range testRecords {
		writeRecord(t, vault, r.id, r.fm, r.to, r.prompt)
	}
	f = rextest.New(t)
	f.Edit(func(st *rextest.State) {
		st.Workspace("wZ", "trunk")
		st.Workspace("wX", "IaC")
		st.Agent(rex.Agent{Kind: "claude", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: status})
		st.Agent(rex.Agent{Kind: "claude", Workspace: "wX", Tab: "wX/t9", Pane: "wX/p9", Cwd: "/src/iac/sub", Status: rex.Idle})
	})
	s = Sender{
		Config: config.Config{
			Harness: map[string]config.Harness{"claude": {Kind: "claude"}, "glm": {Kind: "omp"}},
			Models: []config.Model{
				{Name: "glm", Channels: []config.Channel{{Harness: "glm"}}},
				{Name: "default", Channels: []config.Channel{{Harness: "claude"}}},
			},
			TierMinimum: map[string]string{config.DefaultTier: "default", "basic-implementation": "glm"},
			Projects: config.Projects{Repos: map[string]config.Project{
				"o/trunk": {Path: "/src/trunk", Workspace: "trunk"},
				"o/iac":   {Path: "/src/iac", Workspace: "IaC"},
			}},
		},
		Engine: &engine.Engine{Repo: vault},
		Host:   hosttools.Tools{Rex: f.Client()},
	}
	return vault, s, f
}

// sent is the last text pasted, after the pane it went to and a newline: the prompt.
func sent(t *testing.T, f *rextest.Fake) string {
	t.Helper()
	calls := f.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(calls[i], "paste "); ok {
			pane, text, _ := strings.Cut(rest, " ")
			return pane + "\n" + text
		}
	}
	t.Fatal("nothing was sent")
	return ""
}

func assertNothingSent(t *testing.T, f *rextest.Fake) {
	t.Helper()
	if w := f.Writes(); w != "" {
		t.Fatalf("rex was written to:\n%s", w)
	}
}

func TestSendOneLinePrompt(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	got, err := s.Send(context.Background(), vault, date, "batch-c")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Sent{ID: "batch-c", To: "trunk", Pane: "wZ/p6", Path: recordPath(vault, "batch-c")}); got.ID != want.ID ||
		got.To != want.To || got.Pane != want.Pane || got.Path != want.Path || !got.Note.Changed {
		t.Fatalf("got %+v, want %+v, recorded", got, want)
	}
	if r := getRecord(t, vault, "batch-c"); r.Pane != "wZ/p6" || r.WS != "" || r.State != note.Todo {
		t.Fatalf("the record does not record the pane and leave its state: %+v", r)
	}
	if got.String() != "sent batch-c to trunk (wZ/p6)" {
		t.Fatalf("message %q", got.String())
	}
	out := sent(t, f)
	if !strings.HasPrefix(out, "wZ/p6\n/mass-implement arbora-partners/trunk #871 #819\n\nWhen this is done, update the worklog") {
		t.Fatalf("sent %q", out)
	}
	want := "work item batch-c in " + recordPath(vault, "batch-c") + ". Record the outcome and refresh Next."
	if !strings.HasSuffix(out, want) {
		t.Fatalf("sent %q, want suffix %q", out, want)
	}
}

// TestSendPromptOnlyRecord: a send on a record with a prompt and nothing else records its pane
// and keeps the record parsing.
func TestSendPromptOnlyRecord(t *testing.T) {
	t.Parallel()
	vault, s, _ := setup(t, "idle")
	got, err := s.Send(context.Background(), vault, date, "send-bare")
	if err != nil {
		t.Fatal(err)
	}
	if got.Pane != "wX/p9" {
		t.Fatalf("pane %q", got.Pane)
	}
	if r := getRecord(t, vault, "send-bare"); r.Pane != "wX/p9" {
		t.Fatalf("the pane is not recorded: %+v", r)
	}
}

// TestSendKeepsFreshMarker: a send to a record a fresh dispatch started leaves its marker as
// it is, since refresh closes the tab and removes the checkout by it.
func TestSendKeepsFreshMarker(t *testing.T) {
	t.Parallel()
	vault, s, _ := setup(t, "idle")
	writeRecord(t, vault, "fresh", "state: IN_PROGRESS\nkind: issue\ntitle: F\nrepo: o/trunk\npane: wZ/p3\nws: /w/o/trunk/issue-3\n", "trunk", "Go.")
	if _, err := s.Send(context.Background(), vault, date, "fresh"); err != nil {
		t.Fatal(err)
	}
	if r := getRecord(t, vault, "fresh"); r.Pane != "wZ/p3" || r.WS != "/w/o/trunk/issue-3" || r.State != note.InProgress {
		t.Fatalf("marker %+v", r)
	}
}

// TestSendItemWithInstruction appends an instruction to the item's prompt, before the closing line.
func TestSendItemWithInstruction(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	if _, err := s.SendItem(context.Background(), vault, date, "batch-c", "Skip #819."); err != nil {
		t.Fatal(err)
	}
	if out := sent(t, f); !strings.HasPrefix(out, "wZ/p6\n/mass-implement arbora-partners/trunk #871 #819\n\nSkip #819.\n\nWhen this is done, update the worklog") {
		t.Fatalf("sent %q", out)
	}
}

// TestDeliver sends a given text to a session's agent, closed with the worklog line about
// the ref it names, through the same checks as Send, and records no pane for a ref with no item.
func TestDeliver(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	p := Prompt{
		To: Workspace{ID: "wX", Label: "IaC"}, Repo: "o/iac", Checkout: "/src/iac", Text: "/implement https://github.com/o/r/issues/3",
		Date: date, Ref: "o/r#3",
	}
	got, err := s.Deliver(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(vault, record.Dir)
	if want := (Sent{ID: "o/r#3", To: "IaC", Pane: "wX/p9", Path: path}); got.ID != want.ID || got.To != want.To ||
		got.Pane != want.Pane || got.Path != want.Path || got.Note.Changed {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	want := "wX/p9\n/implement https://github.com/o/r/issues/3\n\nWhen this is done, update the worklog with the worklog skill: " +
		"o/r#3 in " + path + ". Record the outcome and refresh Next."
	if out := sent(t, f); out != want {
		t.Fatalf("sent %q", out)
	}
	_, s, _ = setup(t, "blocked")
	p.To, p.Repo, p.Checkout = Workspace{ID: "wZ", Label: "trunk"}, "o/trunk", "/src/trunk"
	if got, err := s.Deliver(context.Background(), p); err != nil || got.Pane != "wZ/p9" {
		t.Fatalf("a blocked agent: %+v, %v, want a spawn's pane", got, err)
	}
	_, s, f = setup(t, "idle")
	for _, bad := range []Prompt{
		{To: Workspace{Label: "trunk"}, Repo: p.Repo, Text: "go"},
		{To: p.To, Repo: p.Repo, Text: " "},
		{To: p.To, Text: "go"},
		{To: p.To, Repo: p.Repo, Text: "go", Date: date},
	} {
		if _, err := s.Deliver(context.Background(), bad); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
	assertNothingSent(t, f)
}

// TestSendKeepsRelativeIndent also finds the agent under its checkout, in a subdirectory.
func TestSendKeepsRelativeIndent(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	if _, err := s.Send(context.Background(), vault, date, "ask-iac"); err != nil {
		t.Fatal(err)
	}
	if out := sent(t, f); !strings.HasPrefix(out, "wX/p9\nPlease create the deleter SA.\n  Indented line.\nReply with links.\n\n") {
		t.Fatalf("sent %q", out)
	}
}

// TestSendAvailableStatuses sends only to an idle or done agent: a working one would queue the
// prompt, a blocked one could take it as an answer, and one that reports nothing could be on
// any screen, so a new agent gets it instead.
func TestSendAvailableStatuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, status, pane string
	}{
		{"idle", "idle", "wZ/p6"},
		{"done", "done", "wZ/p6"},
		{"working", "working", "wZ/p9"},
		{"blocked", "blocked", "wZ/p9"},
		{"no report", "", "wZ/p9"},
		{"an unknown status", "unknown", "wZ/p9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, c.status)
			if _, err := s.Send(context.Background(), vault, date, "batch-c"); err != nil {
				t.Fatal(err)
			}
			if out := sent(t, f); !strings.HasPrefix(out, c.pane+"\n") {
				t.Fatalf("sent %q, want to %s", out, c.pane)
			}
		})
	}
}

func TestSendRefuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, date, id, want string
	}{
		{"an id with shell syntax", date, "x;rm", "not a record id"},
		{"an uppercase id", date, "Batch-c", "not a record id"},
		{"an empty id", date, "", "not a record id"},
		{"a path for a date", "../etc", "batch-c", "not a date"},
		{"an impossible date", "2026-02-30", "batch-c", "not a date"},
		{"an id with no record", date, "missing", "no such record"},
		{"a finished record with no prompt", date, "finished", "no prompt block"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, "idle")
			_, err := s.Send(context.Background(), vault, tt.date, tt.id)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err %v, want it to mention %q", err, tt.want)
			}
			assertNothingSent(t, f)
		})
	}
	vault, s, f := setup(t, "idle")
	if _, err := s.Send(context.Background(), t.TempDir(), date, "batch-c"); err == nil || !strings.Contains(err.Error(), "not the configured one") {
		t.Errorf("another vault: %v", err)
	}
	s.Config.Projects.Repos = nil
	if _, err := s.Send(context.Background(), vault, date, "ask-iac"); err == nil ||
		err.Error() != `no project's session is in workspace "IaC": set projects."<owner>/<repo>".workspace = "IaC"` {
		t.Errorf("no project: %v", err)
	}
	assertNothingSent(t, f)
}

// A label must name exactly one workspace.
func TestSendRefusesAmbiguity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		spaces []rextest.Session
		want   string
	}{
		{"no workspace", []rextest.Session{}, `0 workspaces labelled "trunk"`},
		{"two workspaces", []rextest.Session{{ID: "a", Label: "trunk"}, {ID: "b", Label: "trunk"}}, `2 workspaces labelled "trunk"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, "idle")
			f.Edit(func(st *rextest.State) { st.Sessions = tt.spaces })
			_, err := s.Send(context.Background(), vault, date, "batch-c")
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err %v, want %q", err, tt.want)
			}
			assertNothingSent(t, f)
		})
	}
}

// rex's own failure is reported as it comes.
func TestRexFailure(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	f.Edit(func(st *rextest.State) { st.Fail = map[string]string{"session.list": "no rex server running"} })
	want := "rex api call session.list: no rex server running"
	if _, err := s.Send(context.Background(), vault, date, "batch-c"); err == nil || err.Error() != want {
		t.Errorf("err %v, want %q", err, want)
	}
}

// dedent matches Python's textwrap.dedent, which the script applied to the block's body.
func TestDedent(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"a\n  b\n", "a\n  b\n"},
		{"  a\n    b\n", "a\n  b\n"},
		{"  a\n\n    b\n", "a\n\n  b\n"},
		{"  a\n \t\n  b", "a\n\nb"},
		{"\ta\n  b\n", "\ta\n  b\n"},
		{"\t a\n\t b\n", "a\nb\n"},
	}
	for _, tt := range tests {
		if got := dedent(tt.in); got != tt.want {
			t.Errorf("dedent(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestInCheckout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real) // t.TempDir may itself sit under a symlink
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		root, dir string
		want      bool
	}{
		{link, filepath.Join(link, "sub"), true},
		{link, filepath.Join(real, "sub"), true},
		{link, filepath.Join(dir, "other"), false},
		{filepath.Join(dir, "absent"), filepath.Join(dir, "absent"), true},
	} {
		if got := InCheckout(c.root, c.dir); got != c.want {
			t.Errorf("InCheckout(%q, %q) = %v, want %v", c.root, c.dir, got, c.want)
		}
	}
}

func TestWithin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		root, dir string
		want      bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b", "/a/b/", true},
		{"/a/b/", "/a/b/c/d", true},
		{"/a/b", "/a/bc", false},
		{"/a/b", "/a", false},
		{"/a/b", "/a/b/../c", false},
		{"/a/b", "a/b", false},
		{"/a/b", "", false},
		{"/", "/x", true},
	} {
		if got := Within(c.root, c.dir); got != c.want {
			t.Errorf("Within(%q, %q) = %v, want %v", c.root, c.dir, got, c.want)
		}
	}
}

// TestStartTypesCommand: a harness whose start command differs from its kind has the command
// typed, with its args; kind stays the process name matched on.
func TestStartTypesCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		h    config.Harness
		want string
	}{
		{"no command", config.Harness{Kind: "omp", Args: []string{"--model", "glm-5"}}, "omp --model glm-5"},
		{"a command", config.Harness{Kind: "antigravity", Command: "agy", Args: []string{"--fast"}}, "agy --fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, s, f := setup(t, rex.Idle)
			if _, err := Start(t.Context(), s.client(), tc.h, tc.h.Args, "wZ", "/src/trunk", "trunk-x", "trunk-x"); err != nil {
				t.Fatal(err)
			}
			if got := sent(t, f); !strings.HasSuffix(got, "\n"+tc.want) {
				t.Errorf("typed %q, want it to end %q", got, tc.want)
			}
		})
	}
}

// TestClaim moves a record to IN_PROGRESS with its pane in one mutation, before the prompt is
// typed: the record already reads so when rex receives the paste.
func TestClaim(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	seen := filepath.Join(t.TempDir(), "at-prompt.md")
	f.Edit(func(st *rextest.State) { st.OnPrompt = &rextest.Copy{From: recordPath(vault, "batch-c"), To: seen} })
	got, err := s.Claim(context.Background(), vault, date, "batch-c", "", "dispatched to a session")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Note.Changed || got.Pane != "wZ/p6" {
		t.Fatalf("got %+v", got)
	}
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("rex was never prompted: %v", err)
	}
	if r, err := record.Parse("batch-c", b); err != nil || r.State != note.InProgress || r.Pane != "wZ/p6" {
		t.Fatalf("when rex was prompted the record was %+v (%v), want IN_PROGRESS in pane wZ/p6", r, err)
	}
	if r := getRecord(t, vault, "batch-c"); r.State != note.InProgress || r.Summary != "dispatched to a session" || r.Pane != "wZ/p6" {
		t.Fatalf("record %+v", r)
	}
}

// TestClaimRefuses leaves a claimed or finished record, and one holding a checkout, alone and
// sends nothing.
func TestClaimRefuses(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	writeRecord(t, vault, "done", "state: DONE\nkind: issue\ntitle: D\nrepo: o/trunk\nclosed: 2026-10-01\n", "trunk", "Go.")
	writeRecord(t, vault, "waiting", "state: WAITING\nkind: issue\ntitle: W\nrepo: o/trunk\nsummary: 'question: x'\nphase: question\n", "trunk", "Go.")
	writeRecord(t, vault, "ws", "state: IN_REVIEW\nkind: issue\ntitle: R\nrepo: o/trunk\nws: /w/x\n", "trunk", "Go.")
	for id, want := range map[string]string{"claimed": "IN_PROGRESS", "done": "DONE", "ws": "fresh dispatch's checkout"} {
		_, err := s.Claim(context.Background(), vault, date, id, "", "dispatched")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", id, err, want)
		}
	}
	assertNothingSent(t, f)
	if _, err := s.Claim(context.Background(), vault, date, "waiting", "", "dispatched"); err != nil {
		t.Errorf("a WAITING record is dispatched again on purpose: %v", err)
	}
}

// TestClaimPromptFails puts the record back as it was.
func TestClaimPromptFails(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	f.Edit(func(st *rextest.State) { st.Fail = map[string]string{"prompt": ""} })
	if _, err := s.Claim(context.Background(), vault, date, "batch-c", "", "dispatched"); err == nil {
		t.Fatal("no error")
	}
	if r := getRecord(t, vault, "batch-c"); r.State != note.Todo || r.Pane != "" || r.Summary != "" {
		t.Fatalf("record %+v", r)
	}
}

// TestSendDiscussion: a record with no prompt opens a discussion agent of the design tier in
// the record's project workspace, primed with the record, and records the pane.
func TestSendDiscussion(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	// The record's project already has a claude agent in wZ; design routes to glm (omp), which
	// has none, so the discussion is a spawn in that workspace.
	s.Config.TierMinimum["design"] = "glm"
	d := getRecord(t, vault, "decide")
	d.Body = "Weigh A against B.\n"
	b, err := d.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordPath(vault, "decide"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := s.Send(context.Background(), vault, date, "decide")
	if err != nil {
		t.Fatal(err)
	}
	if got.Pane != "wZ/p9" || got.To != "trunk" {
		t.Fatalf("got %+v, want a spawn's pane in trunk", got)
	}
	out := sent(t, f)
	for _, want := range []string{"wZ/p9\n", "Pick the cache layout", "two layouts, one disk", "WAITING", "decision", "o/trunk#12", "https://github.com/o/trunk/issues/12", "Weigh A against B.", "work item decide in " + recordPath(vault, "decide")} {
		if !strings.Contains(out, want) {
			t.Errorf("sent %q, want it to hold %q", out, want)
		}
	}
	if r := getRecord(t, vault, "decide"); r.Pane != "wZ/p9" || r.State != note.Waiting {
		t.Fatalf("the pane is not recorded, or the state moved: %+v", r)
	}
}

// TestSendDiscussionNoRepo: a record with no project is discussed in the vault's own checkout,
// in the workspace holding it.
func TestSendDiscussionNoRepo(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	writeRecord(t, vault, "loose", "state: WAITING\nkind: action\ntitle: Renew the domain\n", "", "")
	f.Edit(func(st *rextest.State) {
		st.Workspace("wV", "vault")
		st.Agent(rex.Agent{Kind: "claude", Workspace: "wV", Tab: "wV/t1", Pane: "wV/p1", Cwd: vault, Status: rex.Idle})
	})
	got, err := s.Send(context.Background(), vault, date, "loose")
	if err != nil {
		t.Fatal(err)
	}
	if got.Pane != "wV/p1" {
		t.Fatalf("got %+v, want the vault's agent", got)
	}
	if out := sent(t, f); !strings.Contains(out, "Renew the domain") {
		t.Fatalf("sent %q", out)
	}
}

// TestSendStateSwitch: a record that has a prompt sends it whatever its state, and a prompt
// wins over a discussion.
func TestSendStateSwitch(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"TODO", "IN_PROGRESS", "IN_REVIEW", "WAITING", "DONE"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, "idle")
			writeRecord(t, vault, "p", "state: "+state+"\nkind: issue\ntitle: T\nrepo: o/trunk\n", "trunk", "Do it.")
			if _, err := s.Send(context.Background(), vault, date, "p"); err != nil {
				t.Fatal(err)
			}
			if out := sent(t, f); !strings.HasPrefix(out, "wZ/p6\nDo it.\n\nWhen this is done") {
				t.Fatalf("sent %q", out)
			}
		})
	}
}

// TestSendReview: send on an IN_REVIEW record with a pr opens a tab running `worklog review`,
// in the workspace of the worker's pane while it is alive, else in the project's, and prompts
// no agent, whatever prompt the record carries.
func TestSendReview(t *testing.T) {
	t.Parallel()
	const fm = "state: IN_REVIEW\nkind: issue\ntitle: T\nrepo: o/trunk\npr: https://github.com/o/trunk/pull/7\n"
	tests := []struct {
		name, pane string
		flags      config.Flags
		wantTab    string
	}{
		{"worker alive", "wX/p9", config.Flags{}, "window run wX review rv /src/iac/sub /bin/worklog review --date " + date + " rv"},
		{"worker gone", "wZ/p77", config.Flags{}, "window run wZ review rv /src/trunk /bin/worklog review --date " + date + " rv"},
		{"no worker", "", config.Flags{}, "window run wZ review rv /src/trunk /bin/worklog review --date " + date + " rv"},
		{"with config and vault", "wX/p9", config.Flags{Config: "/etc/worklog.toml", Vault: "/v"}, "window run wX review rv /src/iac/sub /bin/worklog review --config /etc/worklog.toml --vault /v --date " + date + " rv"},
		{"with vault only", "", config.Flags{Vault: "/v"}, "window run wZ review rv /src/trunk /bin/worklog review --vault /v --date " + date + " rv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, "idle")
			s.Exe, s.Config.Flags = "/bin/worklog", tt.flags
			frontmatter := fm
			if tt.pane != "" {
				frontmatter += "pane: " + tt.pane + "\n"
			}
			writeRecord(t, vault, "rv", frontmatter, "trunk", "Do it.")
			before := getRecord(t, vault, "rv")
			got, err := s.Send(context.Background(), vault, date, "rv")
			if err != nil {
				t.Fatal(err)
			}
			if !got.Review || got.ID != "rv" {
				t.Fatalf("got %+v, want a review tab", got)
			}
			if w := strings.TrimSpace(f.Writes()); w != tt.wantTab {
				t.Fatalf("rex writes %q, want %q", w, tt.wantTab)
			}
			if after := getRecord(t, vault, "rv"); after.State != before.State || after.Pane != before.Pane || after.Summary != before.Summary {
				t.Fatalf("the record changed: %+v", after)
			}
		})
	}
}

// TestSendReviewNeedsPR: an IN_REVIEW record with no pr has nothing to review, and takes the
// default action: its prompt.
func TestSendReviewNeedsPR(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	s.Exe = "/bin/worklog"
	writeRecord(t, vault, "rv", "state: IN_REVIEW\nkind: issue\ntitle: T\nrepo: o/trunk\n", "trunk", "Do it.")
	if _, err := s.Send(context.Background(), vault, date, "rv"); err != nil {
		t.Fatal(err)
	}
	if out := sent(t, f); !strings.HasPrefix(out, "wZ/p6\nDo it.") {
		t.Fatalf("sent %q", out)
	}
}

// TestSendReviewNoExe: without this executable's path the tab has no program, which is an error
// and opens nothing.
func TestSendReviewNoExe(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	writeRecord(t, vault, "rv", "state: IN_REVIEW\nkind: issue\ntitle: T\nrepo: o/trunk\npr: o/trunk#7\n", "", "")
	if _, err := s.Send(context.Background(), vault, date, "rv"); err == nil || !strings.Contains(err.Error(), "executable") {
		t.Fatalf("got %v, want an error about the executable", err)
	}
	assertNothingSent(t, f)
}

// TestSendPerimeter: a project fenced to one account spawns that account's harness even when
// another account has more slack (and even when the fenced account is ahead of pace).
func TestSendPerimeter(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, "idle")
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	record := func(acct string, used float64) {
		in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%v,"resets_at":%d}}}`, used*100, now.Add(150*time.Minute).Unix())
		if err := quota.Record(dir, acct, []byte(in), now); err != nil {
			t.Fatal(err)
		}
	}
	// Personal claude has plenty of slack (10% used); work account is ahead of pace (80% used).
	record("claude", 0.1)
	record("work", 0.8)
	s.Meter = quota.Meter{Dir: dir, Now: func() time.Time { return now }}
	s.Config.Harness = map[string]config.Harness{
		"claude":      {Kind: "claude"},
		"claude-work": {Kind: "claude", Command: "claude-work", Account: "work"},
	}
	s.Config.Account = map[string]config.Account{"work": {Reserved: true}}
	s.Config.Models = []config.Model{
		{Name: "opus", Channels: []config.Channel{
			{Harness: "claude"},
			{Harness: "claude-work"},
		}},
	}
	s.Config.TierMinimum = map[string]string{config.DefaultTier: "opus"}
	s.Config.Projects.Wildcards = map[string]config.Project{
		"o": {Accounts: []string{"work"}},
	}

	got, err := s.Send(context.Background(), vault, date, "batch-c")
	if err != nil {
		t.Fatal(err)
	}
	if got.Harness != "claude-work" || got.Model != "opus" {
		t.Fatalf("sent on %s/%s, want opus/claude-work", got.Model, got.Harness)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "work") {
		t.Errorf("warnings = %q, want warning naming work quota ahead of pace", got.Warnings)
	}
	if w := f.Writes(); !strings.Contains(w, "claude-work") {
		t.Errorf("rex writes did not start claude-work:\n%s", w)
	}
	if r := getRecord(t, vault, "batch-c"); r.Harness != "claude-work" || r.Model != "opus" {
		t.Errorf("record harness/model = %s/%s, want claude-work/opus", r.Harness, r.Model)
	}
}

// TestSendRenamesSpawnedTab: sending to a spawned agent renames its tab to the record while
// keeping the pane's channel label; ChannelOf still finds it, and a second send reuses the
// agent and relabels the tab.
func TestSendRenamesSpawnedTab(t *testing.T) {
	t.Parallel()
	vault, s, f := twoClaudes(t)
	writeRecord(t, vault, "trunk-518", "state: TODO\nkind: issue\ntitle: a re-publish starts two CI runs\nrepo: o/trunk\nroute: /implement\n", "trunk", "/implement https://github.com/o/trunk/issues/518")
	writeRecord(t, vault, "trunk-520", "state: TODO\nkind: triage\ntitle: check flaky test\nrepo: o/trunk\nroute: /triage\n", "trunk", "/triage https://github.com/o/trunk/issues/520")

	first, err := s.Send(context.Background(), vault, date, "trunk-518")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Warnings) != 0 {
		t.Errorf("first send warnings = %q", first.Warnings)
	}
	var tabLabel, paneLabel string
	f.Edit(func(st *rextest.State) {
		b := st.Block(first.Pane)
		paneLabel = b.Label
		tabLabel = st.TabLabel("wZ/" + b.Window)
	})
	if paneLabel != "trunk-claude-haiku" {
		t.Errorf("pane label = %q, want trunk-claude-haiku", paneLabel)
	}
	if tabLabel != "trunk-518 a re-publish starts two CI runs" {
		t.Errorf("tab label = %q, want %q", tabLabel, "trunk-518 a re-publish starts two CI runs")
	}

	// ChannelOf still reads the channel back from the live agent.
	agents, err := s.Host.Rex.AgentList(context.Background())
	if err != nil || len(agents) != 1 {
		t.Fatalf("AgentList = %+v, %v", agents, err)
	}
	if h, m, named := ChannelOf(s.Config, "o/trunk", agents[0]); !named || h != "claude" || m != "haiku" {
		t.Errorf("ChannelOf = %q, %q, %v; want claude, haiku, true", h, m, named)
	}

	// Second send reuses the agent and relabels the tab with the triage route leading.
	second, err := s.Send(context.Background(), vault, date, "trunk-520")
	if err != nil {
		t.Fatal(err)
	}
	if second.Pane != first.Pane {
		t.Fatalf("second send went to %s, want reused %s", second.Pane, first.Pane)
	}
	f.Edit(func(st *rextest.State) {
		b := st.Block(second.Pane)
		paneLabel = b.Label
		tabLabel = st.TabLabel("wZ/" + b.Window)
	})
	if paneLabel != "trunk-claude-haiku" {
		t.Errorf("pane label after reuse = %q, want trunk-claude-haiku", paneLabel)
	}
	if tabLabel != "triage trunk-520 check flaky test" {
		t.Errorf("tab label after reuse = %q, want %q", tabLabel, "triage trunk-520 check flaky test")
	}
}

// TestSendSkipsTabRenameWhenSharedOrManual: a tab holding more than one pane, or an agent
// started by hand rather than spawned by quartermaster, is never renamed.
func TestSendSkipsTabRenameWhenSharedOrManual(t *testing.T) {
	t.Parallel()
	t.Run("tab with two panes", func(t *testing.T) {
		t.Parallel()
		idle := rex.Agent{Kind: "claude", Name: "trunk-claude-haiku", Workspace: "wZ", Tab: "wZ/t6", Pane: "wZ/p6", Cwd: "/src/trunk", Status: rex.Idle}
		vault, s, f := twoClaudes(t, idle)
		f.Edit(func(st *rextest.State) {
			st.Pane(rex.Pane{ID: "wZ/p7", Workspace: "wZ", Tab: "wZ/t6", Cwd: "/src/trunk"})
		})
		writeRecord(t, vault, "trunk-518", "state: TODO\nkind: issue\ntitle: fix it\nrepo: o/trunk\n", "trunk", "Go.")
		got, err := s.Send(context.Background(), vault, date, "trunk-518")
		if err != nil || got.Pane != "wZ/p6" || len(got.Warnings) != 0 {
			t.Fatalf("got %+v, %v", got, err)
		}
		if w := f.Writes(); strings.Contains(w, "tab-label") {
			t.Errorf("renamed a tab holding two panes:\n%s", w)
		}
	})
	t.Run("developer-arranged agent", func(t *testing.T) {
		t.Parallel()
		vault, s, f := setup(t, rex.Idle)
		got, err := s.Send(context.Background(), vault, date, "batch-c")
		if err != nil || got.Pane != "wZ/p6" || len(got.Warnings) != 0 {
			t.Fatalf("got %+v, %v", got, err)
		}
		if w := f.Writes(); strings.Contains(w, "tab-label") {
			t.Errorf("renamed a developer-started agent's tab:\n%s", w)
		}
	})
}

// TestSendTabRenameFailureWarns: a failed tab rename is a warning on Sent, never a failed send,
// and the pane is still recorded on the record.
func TestSendTabRenameFailureWarns(t *testing.T) {
	t.Parallel()
	vault, s, f := twoClaudes(t)
	writeRecord(t, vault, "trunk-518", "state: TODO\nkind: issue\ntitle: fix it\nrepo: o/trunk\n", "trunk", "Go.")
	f.Edit(func(st *rextest.State) { st.Fail = map[string]string{"tab-label": "boom"} })

	got, err := s.Send(context.Background(), vault, date, "trunk-518")
	if err != nil {
		t.Fatalf("send failed on tab rename error: %v", err)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "boom") {
		t.Errorf("warnings = %q, want one mentioning boom", got.Warnings)
	}
	if r := getRecord(t, vault, "trunk-518"); r.Pane != got.Pane {
		t.Errorf("record pane = %q, want %q", r.Pane, got.Pane)
	}
}

// TestSendClaimRenamesTabAndSkipsOnPromptFailure: Claim renames the tab once the prompt is
// taken, and does not rename it when the prompt fails.
func TestSendClaimRenamesTabAndSkipsOnPromptFailure(t *testing.T) {
	t.Parallel()
	t.Run("claim renames spawned tab", func(t *testing.T) {
		t.Parallel()
		vault, s, f := twoClaudes(t)
		writeRecord(t, vault, "trunk-518", "state: TODO\nkind: triage\ntitle: triage me\nrepo: o/trunk\nroute: /triage\n", "trunk", "/triage https://github.com/o/trunk/issues/518")
		got, err := s.Claim(context.Background(), vault, date, "trunk-518", "", "dispatched to the project's session")
		if err != nil {
			t.Fatal(err)
		}
		var tabLabel string
		f.Edit(func(st *rextest.State) {
			tabLabel = st.TabLabel("wZ/" + st.Block(got.Pane).Window)
		})
		if tabLabel != "triage trunk-518 triage me" {
			t.Errorf("tab label = %q, want %q", tabLabel, "triage trunk-518 triage me")
		}
	})
	t.Run("failed prompt does not rename tab", func(t *testing.T) {
		t.Parallel()
		vault, s, f := twoClaudes(t)
		writeRecord(t, vault, "trunk-518", "state: TODO\nkind: issue\ntitle: fix it\nrepo: o/trunk\n", "trunk", "Go.")
		f.Edit(func(st *rextest.State) { st.Fail = map[string]string{"prompt": "eaten"} })
		if _, err := s.Claim(context.Background(), vault, date, "trunk-518", "", "dispatched"); err == nil {
			t.Fatal("expected prompt failure")
		}
		if w := f.Writes(); strings.Contains(w, "tab-label") {
			t.Errorf("renamed tab after failed prompt:\n%s", w)
		}
	})
}

// An unattended send types no command: it names the skill and says to read its file. One the
// developer chose sends the route as written.
func TestSendUnattendedNamesTheSkill(t *testing.T) {
	t.Parallel()
	for unattended, want := range map[bool]string{
		false: "/mass-implement arbora-partners/trunk",
		true:  "Follow the `mass-implement` skill: invoke it if you can, and otherwise read its `SKILL.md`",
	} {
		vault, s, f := setup(t, "idle")
		s.Unattended = unattended
		if _, err := s.Send(context.Background(), vault, date, "batch-c"); err != nil {
			t.Fatal(err)
		}
		_, text, _ := strings.Cut(sent(t, f), "\n")
		if !strings.HasPrefix(text, want) || !strings.Contains(text, "arbora-partners/trunk #871 #819") {
			t.Errorf("unattended %v: sent %q", unattended, text)
		}
	}
}

func TestSendUnattendedPrefixesTabLabel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		dispatch   config.Dispatch
		unattended bool
		wantTab    string
	}{
		{"triage default prefix and unattended", config.Defaults().Dispatch, true, "🏷️ triage trunk-518 triage me"},
		{"triage default prefix and by hand", config.Defaults().Dispatch, false, "triage trunk-518 triage me"},
		{"triage off and unattended", func() config.Dispatch {
			d := config.Defaults().Dispatch
			d.UnattendedLabelPrefixes[config.RoleTriage] = ""
			return d
		}(), true, "triage trunk-518 triage me"},
		{"triage unaffected by unattended_label_prefix", func() config.Dispatch {
			d := config.Defaults().Dispatch
			d.UnattendedLabelPrefix = "X"
			d.UnattendedLabelPrefixes[config.RoleImplement] = "X"
			return d
		}(), true, "🏷️ triage trunk-518 triage me"},
		{"triage custom prefix and unattended", config.Dispatch{
			UnattendedLabelPrefixes: map[config.Role]string{config.RoleTriage: "[tri]"},
		}, true, "[tri] triage trunk-518 triage me"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := twoClaudes(t)
			s.Config.Dispatch = c.dispatch
			s.Unattended = c.unattended
			writeRecord(t, vault, "trunk-518", "state: TODO\nkind: triage\ntitle: triage me\nrepo: o/trunk\nroute: /triage\n", "trunk", "/triage https://github.com/o/trunk/issues/518")

			got, err := s.Claim(context.Background(), vault, date, "trunk-518", "", "dispatched to the project's session")
			if err != nil {
				t.Fatal(err)
			}
			var tabLabel, paneLabel string
			f.Edit(func(st *rextest.State) {
				b := st.Block(got.Pane)
				paneLabel = b.Label
				tabLabel = st.TabLabel("wZ/" + b.Window)
			})
			if tabLabel != c.wantTab {
				t.Errorf("tab label = %q, want %q", tabLabel, c.wantTab)
			}
			want := "trunk-claude-haiku"
			if c.unattended {
				want = "trunk-triage-claude-haiku" // a triage's own agent
			}
			if paneLabel != want {
				t.Errorf("pane label = %q, want %s", paneLabel, want)
			}
			agents, err := s.Host.Rex.AgentList(context.Background())
			if err != nil || len(agents) != 1 {
				t.Fatalf("AgentList = %+v, %v", agents, err)
			}
			if h, m, named := ChannelOf(s.Config, "o/trunk", agents[0]); !named || h != "claude" || m != "haiku" {
				t.Errorf("ChannelOf = %q, %q, %v; want claude, haiku, true", h, m, named)
			}
		})
	}

	t.Run("developer-started tab is not touched; spawned tab gets prefix and keeps it on reuse", func(t *testing.T) {
		t.Parallel()
		manual := rex.Agent{Kind: "claude", Name: "mine", Workspace: "wZ", Tab: "wZ/t1", Pane: "wZ/p1", Cwd: "/src/trunk", Status: rex.Idle}
		vault, s, f := twoClaudes(t, manual)
		f.Edit(func(st *rextest.State) { st.Sessions[0].WindowLabels = map[string]string{"t1": "my tab"} })
		s.Config.Dispatch.UnattendedLabelPrefix = "🤖"
		s.Unattended = true
		writeRecord(t, vault, "trunk-518", "state: TODO\nkind: issue\ntitle: first\nrepo: o/trunk\nroute: /triage\n", "trunk", "/triage https://github.com/o/trunk/issues/518")
		writeRecord(t, vault, "trunk-519", "state: TODO\nkind: issue\ntitle: second\nrepo: o/trunk\nroute: /triage\n", "trunk", "/triage https://github.com/o/trunk/issues/519")

		first, err := s.Claim(context.Background(), vault, date, "trunk-518", "", "dispatched")
		if err != nil {
			t.Fatal(err)
		}
		if first.Pane == manual.Pane {
			t.Fatalf("unattended send took developer's pane %s", manual.Pane)
		}
		var manualTab, firstTab, firstPane string
		f.Edit(func(st *rextest.State) {
			manualTab = st.TabLabel("wZ/t1")
			b := st.Block(first.Pane)
			firstPane = b.Label
			firstTab = st.TabLabel("wZ/" + b.Window)
		})
		if manualTab != "my tab" {
			t.Errorf("developer's tab label = %q, want %q", manualTab, "my tab")
		}
		if firstTab != "🤖 triage trunk-518 first" || firstPane != "trunk-claude-haiku" {
			t.Errorf("first tab=%q pane=%q, want %q / trunk-claude-haiku", firstTab, firstPane, "🤖 triage trunk-518 first")
		}

		// Reusing the spawned agent for a second unattended send keeps the prefix and updates the record.
		second, err := s.Claim(context.Background(), vault, date, "trunk-519", "", "dispatched")
		if err != nil {
			t.Fatal(err)
		}
		if second.Pane != first.Pane {
			t.Fatalf("second unattended send went to %s, want reused %s", second.Pane, first.Pane)
		}
		var secondTab, secondPane string
		f.Edit(func(st *rextest.State) {
			b := st.Block(second.Pane)
			secondPane = b.Label
			secondTab = st.TabLabel("wZ/" + b.Window)
		})
		if secondTab != "🤖 triage trunk-519 second" || secondPane != "trunk-claude-haiku" {
			t.Errorf("second tab=%q pane=%q, want %q / trunk-claude-haiku", secondTab, secondPane, "🤖 triage trunk-519 second")
		}
	})
}

func TestClosing(t *testing.T) {
	t.Parallel()
	const base = "When this is done, update the worklog with the worklog skill: work item r-1 in /v/items/r-1.md. Record the outcome and refresh Next."
	for _, tc := range []struct {
		name  string
		exe   string
		flags config.Flags
		want  string
	}{
		{"no flags", "/bin/worklog", config.Flags{}, base},
		{"config only, default exe", "", config.Flags{Config: "/etc/worklog.toml"},
			base + " Run every worklog operation for this item, reads included, through `worklog note --config /etc/worklog.toml`, not the worklog MCP tools."},
		{"vault only, explicit exe", "/bin/worklog", config.Flags{Vault: "/v/repo"},
			base + " Run every worklog operation for this item, reads included, through `/bin/worklog note --vault /v/repo`, not the worklog MCP tools."},
		{"both flags", "/bin/worklog", config.Flags{Config: "/etc/worklog.toml", Vault: "/v/repo"},
			base + " Run every worklog operation for this item, reads included, through `/bin/worklog note --config /etc/worklog.toml --vault /v/repo`, not the worklog MCP tools."},
		{"spaces in exe and paths", "/my bin/worklog", config.Flags{Config: "/my cfg/worklog.toml", Vault: "/my vault/repo"},
			base + " Run every worklog operation for this item, reads included, through `'/my bin/worklog' note --config '/my cfg/worklog.toml' --vault '/my vault/repo'`, not the worklog MCP tools."},
		{"single quote in path", "", config.Flags{Vault: "/tmp/yann's vault"},
			base + " Run every worklog operation for this item, reads included, through `worklog note --vault '/tmp/yann'\\''s vault'`, not the worklog MCP tools."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Closing(Item("r-1"), "/v/items/r-1.md", tc.exe, tc.flags)
			if got != tc.want {
				t.Errorf("Closing = %q\n   want = %q", got, tc.want)
			}
			if !strings.HasPrefix(got, PromptTag("r-1")) {
				t.Errorf("Closing %q does not start with PromptTag %q", got, PromptTag("r-1"))
			}
			if strings.Contains(got, "\n") {
				t.Errorf("Closing contains a newline: %q", got)
			}
		})
	}
}

func TestSendWithFlags(t *testing.T) {
	t.Parallel()
	t.Run("closing flags set", func(t *testing.T) {
		t.Parallel()
		vault, s, f := setup(t, "idle")
		s.Exe = "/bin/worklog"
		s.ClosingFlags = config.Flags{Config: "/etc/my config.toml", Vault: "/v/my vault"}
		if _, err := s.Send(context.Background(), vault, date, "batch-c"); err != nil {
			t.Fatal(err)
		}
		want := "wZ/p6\n/mass-implement arbora-partners/trunk #871 #819\n\n" +
			Closing(Item("batch-c"), recordPath(vault, "batch-c"), s.Exe, s.ClosingFlags)
		if out := sent(t, f); out != want {
			t.Fatalf("sent:\n%s\nwant:\n%s", out, want)
		}
	})
	t.Run("config flags alone do not steer", func(t *testing.T) {
		t.Parallel()
		vault, s, f := setup(t, "idle")
		s.Exe = "/bin/worklog"
		s.Config.Flags = config.Flags{Vault: "/v/default"}
		if _, err := s.Send(context.Background(), vault, date, "batch-c"); err != nil {
			t.Fatal(err)
		}
		want := "wZ/p6\n/mass-implement arbora-partners/trunk #871 #819\n\n" +
			Closing(Item("batch-c"), recordPath(vault, "batch-c"), s.Exe, config.Flags{})
		if out := sent(t, f); out != want {
			t.Fatalf("sent:\n%s\nwant:\n%s", out, want)
		}
	})
}

func TestClosingSandboxed(t *testing.T) {
	t.Parallel()
	got := ClosingSandboxed()
	if !strings.Contains(got, publish.ReportFormat()) {
		t.Errorf("ClosingSandboxed() does not include publish.ReportFormat():\n%s", got)
	}
	if !strings.Contains(got, NoPush+"Once your report is written, your work is published from outside. "+publish.ReportFormat()+" Then stop.") {
		t.Errorf("ClosingSandboxed() has unexpected structure:\n%s", got)
	}
	if strings.Contains(got, "worklog") {
		t.Errorf("ClosingSandboxed() names worklog:\n%s", got)
	}
}

// TestTriageHasItsOwnAgent: an unattended send of a triage record never takes an idle agent, an
// earlier triage's included, goes back to its record's agent while that record waits, and
// leaves every other send off a triage's agent.
func TestTriageHasItsOwnAgent(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		state, pane string // the record's
		id          string // the record sent
		unattended  bool
		status      string // of the earlier triage's agent in wZ/p7
		want        string // the pane prompted
	}{
		"another issue's triage":      {"TODO", "", "tri", true, rex.Idle, "wZ/p9"},
		"waiting, to its own agent":   {"WAITING", "wZ/p7", "tri", true, rex.Idle, "wZ/p7"},
		"waiting, its agent busy":     {"WAITING", "wZ/p7", "tri", true, rex.Working, "wZ/p9"},
		"waiting, its agent gone":     {"WAITING", "wZ/p8", "tri", true, rex.Idle, "wZ/p9"},
		"by hand, another record":     {"TODO", "", "batch-c", false, rex.Idle, "wZ/p6"},
		"by hand, its own record":     {"WAITING", "wZ/p7", "tri", false, rex.Working, "wZ/p6"},
		"by hand, own idle record":    {"WAITING", "wZ/p7", "tri", false, rex.Done, "wZ/p6"},
		"unattended work, not triage": {"TODO", "", "batch-c", true, rex.Idle, "wZ/p9"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, rex.Idle)
			fm := "state: " + c.state + "\nkind: triage\ntitle: t\nrepo: o/trunk\n"
			if c.pane != "" {
				fm += "pane: " + c.pane + "\n"
			}
			writeRecord(t, vault, "tri", fm, "trunk", "/triage x")
			f.Edit(func(st *rextest.State) {
				// The earlier triage's agent is listed first, so only the rule passes it over.
				st.Agent(rex.Agent{Kind: "claude", Name: "trunk-triage-claude-default", Workspace: "wZ", Tab: "wZ/t7", Pane: "wZ/p7", Cwd: "/src/trunk", Status: c.status})
			})
			s.Unattended = c.unattended
			if _, err := s.Send(context.Background(), vault, date, c.id); err != nil {
				t.Fatal(err)
			}
			if got, _, _ := strings.Cut(sent(t, f), "\n"); got != c.want {
				t.Errorf("prompted %s, want %s; writes:\n%s", got, c.want, f.Writes())
			}
			// A replaced triage agent's pane is kept, for refresh to close.
			var old []string
			if c.id == "tri" && c.pane != "" && c.want != c.pane {
				old = []string{c.pane}
			}
			if r := getRecord(t, vault, "tri"); !slices.Equal(r.OldPanes, old) {
				t.Errorf("old panes %q, want %q", r.OldPanes, old)
			}
		})
	}
}

// TestTriagePromptFailsClosesItsAgent leaves no tab of an agent that was never told anything.
func TestTriagePromptFailsClosesItsAgent(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, rex.Idle)
	writeRecord(t, vault, "tri", "state: TODO\nkind: triage\ntitle: t\nrepo: o/trunk\n", "trunk", "/triage x")
	f.Edit(func(st *rextest.State) { st.Fail = map[string]string{"prompt": ""} })
	s.Unattended = true
	_, err := s.Claim(context.Background(), vault, date, "tri", "", "dispatched")
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.Contains(f.Writes(), "close wZ/t9\n") {
		t.Errorf("writes:\n%s", f.Writes())
	}
}

// TestTriageClaimKeepsTheReplacedPane: a claim that puts another agent's pane on a triage record
// keeps the replaced one, and a prompt that fails leaves both as they were.
func TestTriageClaimKeepsTheReplacedPane(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]bool{"prompted": false, "prompt fails": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vault, s, f := setup(t, rex.Idle)
			writeRecord(t, vault, "tri", "state: WAITING\nkind: triage\ntitle: t\nrepo: o/trunk\npane: wZ/p7\nold_panes: [wZ/p3]\n", "trunk", "/triage x")
			f.Edit(func(st *rextest.State) {
				st.Agent(rex.Agent{Kind: "claude", Name: "trunk-triage-claude-default", Workspace: "wZ", Tab: "wZ/t7", Pane: "wZ/p7", Cwd: "/src/trunk", Status: rex.Working})
				if fail {
					st.Fail = map[string]string{"prompt": ""}
				}
			})
			s.Unattended = true
			_, err := s.Claim(context.Background(), vault, date, "tri", "", "dispatched")
			if (err != nil) != fail {
				t.Fatalf("err %v", err)
			}
			pane, old := "wZ/p9", []string{"wZ/p3", "wZ/p7"}
			if fail {
				pane, old = "wZ/p7", []string{"wZ/p3"}
			}
			if r := getRecord(t, vault, "tri"); r.Pane != pane || !slices.Equal(r.OldPanes, old) {
				t.Errorf("pane %q, old panes %q, want %q and %q", r.Pane, r.OldPanes, pane, old)
			}
		})
	}
}

// TestTriageAnswerKeepsItsChannel: the record names the channel its triage agent was started on,
// not the one its tier resolves to now.
func TestTriageAnswerKeepsItsChannel(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, rex.Idle)
	writeRecord(t, vault, "tri", "state: WAITING\nkind: triage\ntitle: t\nrepo: o/trunk\npane: wZ/p7\n", "trunk", "/triage x")
	f.Edit(func(st *rextest.State) {
		st.Agent(rex.Agent{Kind: "omp", Name: "trunk-triage-glm-glm", Workspace: "wZ", Tab: "wZ/t7", Pane: "wZ/p7", Cwd: "/src/trunk", Status: rex.Idle})
	})
	s.Unattended = true
	got, err := s.Claim(context.Background(), vault, date, "tri", "", "dispatched")
	if err != nil {
		t.Fatal(err)
	}
	if r := getRecord(t, vault, "tri"); got.Pane != "wZ/p7" || r.Harness != "glm" || r.Model != "glm" {
		t.Errorf("sent to %s, record on %s/%s, want wZ/p7 on glm/glm", got.Pane, r.Harness, r.Model)
	}
}

// TestWhichRepoStartsOwnAgent: an unattended dispatch of a which-repo triage record (kind triage,
// no ref) starts a new triage agent even when an idle agent of the channel already sits in the
// project's workspace.
func TestWhichRepoStartsOwnAgent(t *testing.T) {
	t.Parallel()
	vault, s, f := setup(t, rex.Idle)
	writeRecord(t, vault, "which-repo-eng-1", "state: TODO\nkind: triage\ntitle: 'Triage ENG-1: which repo?'\nrepo: o/trunk\n", "o/trunk", "Triage the Linear issue ENG-1.")
	f.Edit(func(st *rextest.State) {
		st.Agent(rex.Agent{Kind: "claude", Name: "trunk-claude-default", Workspace: "wZ", Tab: "wZ/t7", Pane: "wZ/p7", Cwd: "/src/trunk", Status: rex.Idle})
	})
	s.Unattended = true
	got, err := s.Claim(context.Background(), vault, date, "which-repo-eng-1", "", "dispatched")
	if err != nil {
		t.Fatal(err)
	}
	if got.Pane != "wZ/p9" {
		t.Errorf("pane = %s, want wZ/p9 (new agent); writes:\n%s", got.Pane, f.Writes())
	}
	if !strings.Contains(f.Writes(), "label wZ/p9 trunk-triage-claude-default\n") {
		t.Errorf("want new triage agent started; writes:\n%s", f.Writes())
	}
}

// TestWorkspaceEmptyForRunAndReview verifies ProjectWorkspace, WorkspaceElsewhere, OpenWorkspace,
// openReview, and triage sends when no project workspace exists yet: sends, runs, and reviews
// create an empty workspace with no bare shell tab, closeUntold closes an untold triage tab even
// in a newly created workspace, OpenWorkspace keeps rex new's initial shell, and an existing
// workspace's tabs are never touched.
func TestWorkspaceEmptyForRunAndReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		resolve func(context.Context, rex.Client, config.Projects, string) (Workspace, error)
		needDir bool
	}{
		{"ProjectWorkspace", ProjectWorkspace, true},
		{"WorkspaceElsewhere", WorkspaceElsewhere, false},
	} {
		t.Run(tc.name+" creates an empty workspace and preserves existing ones", func(t *testing.T) {
			t.Parallel()
			f := rextest.New(t)
			var projects config.Projects
			if tc.needDir {
				projects = config.Projects{Repos: map[string]config.Project{"o/r": {Path: t.TempDir()}}}
			}
			ws, err := tc.resolve(t.Context(), f.Client(), projects, "o/r")
			if err != nil || ws != (Workspace{ID: "w9", Label: "r"}) {
				t.Fatalf("%s = %+v, %v", tc.name, ws, err)
			}
			if panes, err := f.Client().PaneList(t.Context()); err != nil || len(panes) != 0 {
				t.Errorf("PaneList = %+v, %v; want empty workspace", panes, err)
			}
			// Add a developer tab; resolving again leaves it untouched.
			f.Edit(func(s *rextest.State) { s.Pane(rex.Pane{ID: "w9/p1", Workspace: "w9", Tab: "w9/t1", Cwd: "/home"}) })
			ws2, err := tc.resolve(t.Context(), f.Client(), projects, "o/r")
			if err != nil || ws2 != ws {
				t.Fatalf("second %s = %+v, %v", tc.name, ws2, err)
			}
			if panes, err := f.Client().PaneList(t.Context()); err != nil || len(panes) != 1 || panes[0].ID != "w9/p1" {
				t.Errorf("existing tab changed: %+v, %v", panes, err)
			}
		})
	}

	t.Run("OpenWorkspace creates a shell once and reuses an existing workspace", func(t *testing.T) {
		t.Parallel()
		f := rextest.New(t)
		checkout := t.TempDir()
		projects := config.Projects{Repos: map[string]config.Project{"o/r": {Path: checkout}}}
		ws, opened, err := OpenWorkspace(t.Context(), f.Client(), projects, "o/r")
		if err != nil || !opened || ws != (Workspace{ID: "w9", Label: "r"}) {
			t.Fatalf("first OpenWorkspace = %+v, opened=%v, err=%v", ws, opened, err)
		}
		if panes, err := f.Client().PaneList(t.Context()); err != nil || len(panes) != 1 || panes[0].Cwd != checkout {
			t.Errorf("PaneList = %+v, %v; want one initial shell at %s", panes, err, checkout)
		}
		ws2, opened2, err := OpenWorkspace(t.Context(), f.Client(), projects, "o/r")
		if err != nil || opened2 || ws2 != ws {
			t.Fatalf("second OpenWorkspace = %+v, opened=%v, err=%v", ws2, opened2, err)
		}
	})

	t.Run("openReview creates an empty workspace so only the review tab exists", func(t *testing.T) {
		t.Parallel()
		vault, s, f := setup(t, rex.Idle)
		checkout := t.TempDir()
		s.Config.Projects.Repos["o/trunk"] = config.Project{Path: checkout}
		s.Exe = "/bin/worklog"
		f.Edit(func(st *rextest.State) { st.Sessions = nil })
		writeRecord(t, vault, "rv", "state: IN_REVIEW\nkind: issue\ntitle: review me\nrepo: o/trunk\npr: https://github.com/o/trunk/pull/1\n", "", "")

		got, err := s.Send(t.Context(), vault, date, "rv")
		if err != nil || !got.Review {
			t.Fatalf("Send review = %+v, %v", got, err)
		}
		panes, err := f.Client().PaneList(t.Context())
		if err != nil || len(panes) != 1 || panes[0].ID != got.Pane {
			t.Errorf("PaneList = %+v, %v; want only review pane %s\nwrites:\n%s", panes, err, got.Pane, f.Writes())
		}
	})

	t.Run("triage in a new workspace closes untold tab and leaves only the retry tab", func(t *testing.T) {
		t.Parallel()
		vault, s, f := setup(t, rex.Idle)
		checkout := t.TempDir()
		s.Config.Projects.Repos["o/trunk"] = config.Project{Path: checkout}
		s.Unattended = true
		f.Edit(func(st *rextest.State) {
			st.Sessions = nil
			st.Fail = map[string]string{"prompt": ""}
		})
		writeRecord(t, vault, "tri", "state: TODO\nkind: triage\ntitle: t\nrepo: o/trunk\n", "o/trunk", "/triage x")

		if _, err := s.Claim(t.Context(), vault, date, "tri", "", "dispatched"); err == nil {
			t.Fatal("expected prompt failure")
		}
		if panes, err := f.Client().PaneList(t.Context()); err != nil || len(panes) != 0 {
			t.Fatalf("PaneList after failed triage prompt = %+v, %v; want 0 panes\nwrites:\n%s", panes, err, f.Writes())
		}

		// Retrying reuses the empty workspace and leaves only the new triage tab.
		f.Edit(func(st *rextest.State) { st.Fail = nil })
		got, err := s.Claim(t.Context(), vault, date, "tri", "", "dispatched")
		if err != nil {
			t.Fatalf("retry Claim = %v", err)
		}
		panes, err := f.Client().PaneList(t.Context())
		if err != nil || len(panes) != 1 || panes[0].ID != got.Pane {
			t.Errorf("PaneList after retry = %+v, %v; want only triage pane %s\nwrites:\n%s", panes, err, got.Pane, f.Writes())
		}
	})
}
