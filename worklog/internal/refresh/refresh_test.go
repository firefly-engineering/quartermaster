package refresh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// fake stands in for gh: each call's key, from keyOf, names its reply. A call with no
// reply fails the test, so a test also proves what refresh does not ask.
type fake struct {
	t       *testing.T
	keyOf   func(args []string) string
	replies map[string]reply
	calls   []string
}

type reply struct {
	out string
	err error
}

func (f *fake) run(_ context.Context, args ...string) ([]byte, error) {
	k := f.keyOf(args)
	f.calls = append(f.calls, k)
	base, closerAsk := strings.CutSuffix(k, closerKey)
	r, ok := f.replies[base]
	if !ok {
		f.t.Errorf("unexpected call %q", k)
		return nil, errors.New("unexpected call")
	}
	if closerAsk { // the GraphQL call for what closed an issue, from the reply's `_closer`
		var x struct {
			Closer json.RawMessage `json:"_closer"`
		}
		_ = json.Unmarshal([]byte(r.out), &x)
		nodes := "[]"
		if len(x.Closer) > 0 {
			nodes = `[{"closer":` + string(x.Closer) + `}]`
		}
		return []byte(`{"data":{"repository":{"issue":{"timelineItems":{"nodes":` + nodes + `}}}}}`), r.err
	}
	return []byte(r.out), r.err
}

// closerKey ends the key of the GraphQL call that asks what closed an issue.
const closerKey = " closer"

// ghKey keys a gh call by the ref it asks about: the REST read of the issue, or the GraphQL
// call for what closed it.
func ghKey(t *testing.T) func([]string) string {
	return func(args []string) string {
		if len(args) == 2 && args[0] == "api" {
			// api repos/<owner>/<name>/issues/<n>
			parts := strings.Split(args[1], "/")
			if len(parts) == 5 && parts[0] == "repos" && parts[3] == "issues" {
				return parts[1] + "/" + parts[2] + "#" + parts[4]
			}
		}
		if len(args) < 2 || args[0] != "api" || args[1] != "graphql" {
			t.Errorf("gh %v: want gh api repos/<repo>/issues/<n> or gh api graphql", args)
			return ""
		}
		var owner, name, number string
		for i := 2; i+1 < len(args); i += 2 {
			k, v, _ := strings.Cut(args[i+1], "=")
			switch {
			case args[i] == "-f" && k == "query": // the tracker package tests the query
			case args[i] == "-f" && k == "owner":
				owner = v
			case args[i] == "-f" && k == "name":
				name = v
			case args[i] == "-F" && k == "number":
				number = v
			default:
				t.Errorf("gh: unexpected flag %s %s", args[i], args[i+1])
			}
		}
		return owner + "/" + name + "#" + number + closerKey
	}
}

// issue and pr are gh's REST replies, state as GitHub's GraphQL spells it (OPEN, CLOSED, MERGED)
// and reason likewise. An issue's closer, if any, rides in `_closer`, which the fake serves as
// the GraphQL answer for what closed it.
func issue(state, reason, closer string) string {
	r := "null"
	if reason != "" {
		r = `"` + strings.ToLower(reason) + `"`
	}
	c := ""
	if closer != "" {
		c = `,"_closer":` + closer
	}
	return `{"state":"` + strings.ToLower(state) + `","state_reason":` + r +
		`,"html_url":"https://github.com/o/r/issues/0"` + c + `}`
}

func pr(state, url string) string {
	merged := "null"
	if state == "MERGED" {
		merged = `"2026-01-01T00:00:00Z"`
	}
	st := "open"
	if state != "OPEN" {
		st = "closed"
	}
	return `{"state":"` + st + `","html_url":"` + url + `","pull_request":{"merged_at":` + merged + `}}`
}

const (
	byPR     = `{"__typename":"PullRequest","url":"https://github.com/o/r/pull/31"}`
	byCommit = `{"__typename":"Commit","url":"https://github.com/o/r/commit/abc1234"}`
)

// paneText is a pane's screen whose agent took item id's prompt and replied: earlier transcript, the prompt with the tag `worklog send` closes it with,
// then the reply. It is plain text, not JSON.
func paneText(id, prompt, reply string) string {
	return "  ⎿  Working copy  (@) : uoytrlvu 201be9fb (empty)\n" +
		"     … +3 lines (ctrl+o to expand)\n\n" +
		"⏺ Earlier work landed in https://github.com/o/infra/pull/1.\n\n" +
		"❯ " + prompt + "\n\n" +
		"  When this is done, update the worklog with the worklog skill: work item " + id + " in /v/items/" + id + ".md. Record the outcome and refresh Next.\n\n" +
		"⏺ Bash(jj st | tail -2)\n" +
		"  ⎿  Parent commit (@-): kxkkuqqz 88a136f1 main\n\n" +
		reply + "\n\n" +
		"──────────────────────────────\n" +
		"❯ \n"
}

const date = "2026-10-18"

// vault is a vault of records, and the way refresh reads and writes them: Gather over every
// record, then Apply in one mutation, as the tool does.
type vault struct {
	t     *testing.T
	store *record.Store
}

func newVault(t *testing.T) *vault {
	t.Helper()
	return &vault{t: t, store: &record.Store{Engine: &engine.Engine{Repo: t.TempDir()}}}
}

// add writes record id with frontmatter fm.
func (v *vault) add(id, fm string) {
	v.t.Helper()
	path := v.store.Path(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\n"+fm+"---\n"), 0o644); err != nil {
		v.t.Fatal(err)
	}
}

func (v *vault) get(id string) *record.Record {
	v.t.Helper()
	r, err := v.store.Get(id)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func (v *vault) raw(id string) string {
	v.t.Helper()
	b, err := os.ReadFile(v.store.Path(id))
	if err != nil {
		v.t.Fatal(err)
	}
	return string(b)
}

// all is every record's file as one string, to compare for "nothing was written".
func (v *vault) all() string {
	v.t.Helper()
	rs, err := v.store.List(nil)
	if err != nil {
		v.t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rs {
		raw, err := r.Bytes()
		if err != nil {
			v.t.Fatal(err)
		}
		b.WriteString(r.ID + "\n" + string(raw))
	}
	return b.String()
}

// gather reads every record and gathers rec's plan.
func (v *vault) gather(rec Reconciler) Plan {
	v.t.Helper()
	rs, err := v.store.List(nil)
	if err != nil {
		v.t.Fatal(err)
	}
	if rec.Run.Store == nil {
		rec.Run.Store, rec.Run.Date = v.store, date // where the runs are written, as the tool sets it
	}
	if rec.Run.Programs == nil {
		all := run.Programs{JJ: rec.JJ, Git: rec.Git, GH: rec.GH}
		rec.Run.Programs = func(string) run.Programs { return all }
	}
	if rec.Environment == nil {
		// Playpen's: these tests' checkouts and reports are on disk.
		git := rec.Git
		rec.Environment = environment.Set{Default: sandbox.New(config.Config{Projects: rec.Projects}, hosttools.Tools{
			Git: func(ctx context.Context, _ string, args ...string) ([]byte, error) { return git(ctx, args...) },
		}, sandbox.Paths{Dir: v.t.TempDir()})}
	}
	return rec.Gather(v.t.Context(), rs)
}

// apply applies plan in one mutation.
func (v *vault) apply(plan Plan) (applied []Applied, skipped []Skipped, err error) {
	v.t.Helper()
	if err := plan.Err(); err != nil {
		return nil, nil, err
	}
	_, err = v.store.Mutate(v.t.Context(), date, "refresh", func(tx *record.Tx) (string, error) {
		var err error
		applied, skipped, err = plan.Apply(tx, date)
		return "refresh", err
	})
	return applied, skipped, err
}

// run gathers and applies.
func (v *vault) run(rec Reconciler) (applied []Applied, skipped []Skipped) {
	v.t.Helper()
	applied, skipped, err := v.apply(v.gather(rec))
	if err != nil {
		v.t.Fatal(err)
	}
	return applied, skipped
}

// refreshRecords has a record for each case refresh tells apart; the ids are the old note's item
// ids.
var refreshRecords = []struct{ id, fm string }{
	{"by-pr", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\n"},
	{"by-commit", "state: IN_REVIEW\nkind: issue\nref: o/r#2\nsummary: PR up\n"},
	{"not-planned", "state: TODO\nkind: issue\nref: o/r#3\n"},
	{"open", "state: TODO\nkind: issue\nref: o/r#4\n"},
	{"merged", "state: IN_REVIEW\nkind: issue\nref: o/r#5\n"},
	{"unmerged", "state: IN_REVIEW\nkind: issue\nref: o/r#6\n"},
	{"gone", "state: IN_PROGRESS\nkind: issue\nref: o/r#7\npane: w1/p7\nws: /ws/7\n"},
	{"exited", "state: IN_PROGRESS\nkind: issue\nref: o/r#8\npane: w1/p8\nws: /ws/8\n"},
	{"working", "state: IN_PROGRESS\nkind: issue\nref: o/r#9\npane: w1/p9\nws: /ws/9\n"},
	{"waits", "state: WAITING\nkind: issue\nref: o/r#10\nsummary: on review\npane: w10/p1\nws: /ws/10\n"},
	{"waits-closed", "state: WAITING\nkind: issue\nref: o/r#11\nsummary: on a person\n"},
	{"no-reason", "state: TODO\nkind: issue\nref: o/r#12\n"},
	{"gh-fails", "state: TODO\nkind: issue\nref: o/r#13\n"},
	{"closed-gone", "state: IN_PROGRESS\nkind: issue\nref: o/r#14\n"},
	{"done", "state: DONE\nkind: issue\nref: o/r#15\npane: w15/p1\nclosed: 2026-10-01\n"},
	{"session", "state: IN_PROGRESS\nkind: issue\nref: o/r#17\npane: w17/p1\n"},
	{"plain", "state: IN_PROGRESS\nkind: issue\ntitle: no ref, nothing to check\n"},
	{"rotate", "state: TODO\nkind: action\ntitle: Rotate the token\ndone: false\n"},
	{"port", "state: WAITING\nkind: send\nref: o/infra#40\npane: w5/p1\n"},
	{"unsent", "state: WAITING\nkind: send\nref: o/infra#41\n"},
	{"third", "state: IN_PROGRESS\nkind: send\nref: o/infra#42\nsummary: 'acked: https://github.com/o/infra/pull/2'\npane: w6/p1\n"},
	{"fourth", "state: WAITING\nkind: send\nref: o/infra#43\npane: w6/p2\n"},
}

func TestGatherAndApply(t *testing.T) {
	t.Parallel()
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
		"o/r#1":      {out: issue("CLOSED", "COMPLETED", byPR)},
		"o/r#2":      {out: issue("CLOSED", "COMPLETED", byCommit)},
		"o/r#3":      {out: issue("CLOSED", "NOT_PLANNED", "")},
		"o/r#4":      {out: issue("OPEN", "", "")},
		"o/r#5":      {out: pr("MERGED", "https://github.com/o/r/pull/5")},
		"o/r#6":      {out: pr("CLOSED", "https://github.com/o/r/pull/6")},
		"o/r#7":      {out: issue("OPEN", "", "")},
		"o/r#8":      {out: issue("OPEN", "", "")},
		"o/r#9":      {out: issue("OPEN", "", "")},
		"o/r#10":     {out: issue("OPEN", "", "")},
		"o/r#11":     {out: issue("CLOSED", "COMPLETED", byPR)},
		"o/r#12":     {out: issue("CLOSED", "", "")},
		"o/r#13":     {err: errors.New("gh api: HTTP 502")},
		"o/r#14":     {out: issue("CLOSED", "COMPLETED", "")},
		"o/r#17":     {out: issue("OPEN", "", "")},
		"o/infra#40": {out: issue("OPEN", "", "")},
		"o/infra#41": {out: issue("OPEN", "", "")},
		"o/infra#42": {out: issue("CLOSED", "COMPLETED", byPR)},
		"o/infra#43": {out: issue("CLOSED", "COMPLETED", byCommit)},
	}}
	// Pane w1/p7 is gone, w1/p8 holds only its shell; the panes of the records asked nothing are
	// in sessions rex does not have, so asking about one shows in its calls.
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Pane(rex.Pane{ID: "w1/p8", Workspace: "w1", Tab: "w1/t8"})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t9", Pane: "w1/p9", Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Idle})
		s.Block("w5/p1").Screen = paneText("port",
			"open the port for https://github.com/o/infra/issues/40",
			"⏺ Opened the port in https://github.com/o/infra/pull/77 (merged), run: https://github.com/o/infra/actions/runs/9.\n"+
				"  See also [the issue](https://github.com/o/infra/issues/40).")
	})
	v := newVault(t)
	for _, r := range refreshRecords {
		v.add(r.id, r.fm)
	}
	applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()})

	// Records are read in id order.
	wantApplied := []Applied{
		{Applied: run.Applied{Item: "by-commit", Ref: "o/r#2", From: "IN_REVIEW", To: "DONE", Summary: "closed by https://github.com/o/r/commit/abc1234"}},
		{Applied: run.Applied{Item: "by-pr", Ref: "o/r#1", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"}},
		{Applied: run.Applied{Item: "closed-gone", Ref: "o/r#14", From: "IN_PROGRESS", To: "DONE", Summary: "closed as completed: https://github.com/o/r/issues/0"}},
		{Applied: run.Applied{Item: "exited", Ref: "o/r#8", From: "IN_PROGRESS", To: "WAITING", Summary: "worker exited: no agent in pane w1/p8"}},
		{Applied: run.Applied{Item: "fourth", Ref: "o/infra#43", From: "WAITING", To: "DONE", Summary: "closed by https://github.com/o/r/commit/abc1234"}, Status: "done"},
		{Applied: run.Applied{Item: "gone", Ref: "o/r#7", From: "IN_PROGRESS", To: "WAITING", Summary: "worker exited: pane w1/p7 is gone"}},
		{Applied: run.Applied{Item: "merged", Ref: "o/r#5", From: "IN_REVIEW", To: "DONE", Summary: "merged https://github.com/o/r/pull/5"}},
		{Applied: run.Applied{Item: "not-planned", Ref: "o/r#3", From: "TODO", To: "DROPPED", Summary: "closed as not planned: https://github.com/o/r/issues/0"}},
		{Applied: run.Applied{Item: "port", Ref: "o/infra#40", From: "WAITING", To: "WAITING"}, Status: "acked", Links: []string{"https://github.com/o/infra/pull/77", "https://github.com/o/infra/actions/runs/9"}},
		{Applied: run.Applied{Item: "third", Ref: "o/infra#42", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"}, Status: "done"},
		{Applied: run.Applied{Item: "waits-closed", Ref: "o/r#11", From: "WAITING", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"}},
	}
	if !slices.EqualFunc(applied, wantApplied, equalApplied) {
		t.Errorf("applied:\n%+v\nwant:\n%+v", applied, wantApplied)
	}
	wantSkipped := map[string]string{
		"open":      "o/r#4 is open",
		"unmerged":  "o/r#6 was closed without being merged",
		"working":   "o/r#9 is open; its worker claude in pane w1/p9 is working",
		"waits":     "o/r#10 is open",
		"no-reason": "o/r#12 is closed with no reason recorded",
		"gh-fails":  "gh: gh api: HTTP 502",
		"unsent":    "o/infra#41 is open; not sent yet",
		"session":   "o/r#17 is open",
	}
	got := map[string]string{}
	for _, s := range skipped {
		got[s.Item] = s.Reason
	}
	for id, want := range wantSkipped {
		if got[id] != want {
			t.Errorf("%s skipped %q, want %q", id, got[id], want)
		}
	}
	for id := range got {
		if _, ok := wantSkipped[id]; !ok {
			t.Errorf("%s skipped unexpectedly: %q", id, got[id])
		}
	}
	// A terminal record with no fresh dispatch, a record with no ref and a manual action ask
	// nothing; nor does a session send's pane (no ws): its agent leaving is no worker exiting,
	// so its record stays IN_PROGRESS.
	for _, c := range append(gh.calls, rx.Calls()...) {
		if c == "o/r#15" || strings.HasSuffix(c, " w15") || strings.HasSuffix(c, " w10") ||
			strings.HasSuffix(c, " w14") || strings.HasSuffix(c, " w17") {
			t.Errorf("asked %q", c)
		}
	}
	if w := rx.Writes(); w != "" {
		t.Errorf("rex written to:\n%s", w)
	}

	for id, want := range map[string]struct {
		state   note.State
		summary string
		closed  string
	}{
		"by-pr":        {note.Done, "closed by r#31", date},
		"not-planned":  {note.Dropped, "closed as not planned: github.com", date},
		"gone":         {note.Waiting, "worker exited: pane w1/p7 is gone", ""},
		"open":         {note.Todo, "", ""},
		"working":      {note.InProgress, "", ""},
		"done":         {note.Done, "", "2026-10-01"},
		"waits":        {note.Waiting, "on review", ""},
		"port":         {note.Waiting, "acked: infra#77, github.com", ""},
		"third":        {note.Done, "closed by r#31", date},
		"rotate":       {note.Todo, "", ""},
		"closed-gone":  {note.Done, "closed as completed: github.com", date},
		"waits-closed": {note.Done, "closed by r#31", date},
	} {
		r := v.get(id)
		if r.State != want.state || r.Summary != want.summary || r.Closed != want.closed {
			t.Errorf("%s is %s %q closed %q, want %s %q closed %q", id, r.State, r.Summary, r.Closed, want.state, want.summary, want.closed)
		}
	}
	// A worker that exited leaves its marker for the next dispatch to read.
	if r := v.get("gone"); r.Pane != "w1/p7" || r.WS != "/ws/7" || r.Phase != record.PhaseExited {
		t.Errorf("gone's marker %+v", r)
	}
}

func equalApplied(a, b Applied) bool {
	return a.Item == b.Item && a.Ref == b.Ref && a.From == b.From && a.To == b.To && a.Summary == b.Summary &&
		a.Status == b.Status && a.Blocked == b.Blocked && slices.Equal(a.Links, b.Links)
}

// TestApplyChangedSinceRead skips a record whose state changed between the read the evidence
// was gathered on and the write.
func TestApplyChangedSinceRead(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("fix", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\n")
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)}}}
	rx := rextest.New(t)
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()})
	if calls := rx.Calls(); len(calls) != 0 {
		t.Errorf("rex asked %q", calls)
	}
	v.add("fix", "state: WAITING\nkind: issue\nref: o/r#1\nsummary: on a person\n")
	before := v.all()
	applied, skipped, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	if v.all() != before || len(applied) != 0 {
		t.Errorf("applied %+v:\n%s", applied, v.all())
	}
	if len(skipped) != 1 || skipped[0].Reason != "it moved from IN_PROGRESS to WAITING since refresh read it" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestApplyRefChanged skips a record whose ref was edited after the read.
func TestApplyRefChanged(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("fix", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\n")
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)}}}
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rextest.New(t).Client()})
	v.add("fix", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\n")
	before := v.all()
	applied, skipped, err := v.apply(plan)
	if err != nil || v.all() != before || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v", applied, err)
	}
	if len(skipped) != 1 || skipped[0].Reason != "its ref changed from o/r#1 since refresh read it" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestApplyMarkerChanged keeps a re-dispatched record's new pane: the closed tab was the old one's.
func TestApplyMarkerChanged(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("fix", "state: DONE\nkind: issue\nref: o/r#1\npane: w1/p1\nws: /ws/o/r/issue-1\nclosed: 2026-10-01\n")
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) { s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"}) })
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client(),
		Git: noGit, Projects: config.Projects{Root: "/src"}})
	if w := rx.Writes(); w != "close w1/t1\n" {
		t.Errorf("rex writes %q, want the tab closed", w)
	}
	v.add("fix", "state: DONE\nkind: issue\nref: o/r#1\npane: w1/p2\nws: /ws/o/r/issue-1\nclosed: 2026-10-01\n")
	before := v.all()
	applied, skipped, err := v.apply(plan)
	if err != nil || v.all() != before || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v", applied, err)
	}
	if len(skipped) != 1 || skipped[0].Reason != "it no longer records pane w1/p1" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestNoRunners reports a missing gh or rex per record, and changes nothing.
func TestNoRunners(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("fix", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\npane: w1/p1\nws: /ws\n")
	before := v.all()
	applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(Command("gh", nil)), Rex: rex.New("", nil)})
	if v.all() != before || len(applied) != 0 {
		t.Fatalf("applied %+v", applied)
	}
	if want := "gh: gh not found on PATH; rex: rex not found on PATH"; len(skipped) != 1 || skipped[0].Reason != want {
		t.Errorf("skipped %+v, want %q", skipped, want)
	}
}

func TestReplyLinks(t *testing.T) {
	t.Parallel()
	text := "noise https://github.com/o/r/pull/1\n" +
		"> " + send.Closing(send.Item("port"), "/v/n.md", "", config.Flags{}) + "\n" +
		"Done: [PR](https://github.com/o/infra/pull/7), https://github.com/o/infra/pull/7.\n" +
		"not GitHub: https://example.com/o/r/pull/8 and `https://github.com/o/infra/issues/9`\n"
	got, ok := replyLinks(text, "port")
	want := []string{"https://github.com/o/infra/pull/7", "https://github.com/o/infra/issues/9"}
	if !ok || !slices.Equal(got, want) {
		t.Errorf("links %v %v, want %v", got, ok, want)
	}
	if _, ok := replyLinks("no prompt here https://github.com/o/r/pull/1", "port"); ok {
		t.Error("a reply with no prompt for port")
	}
}

// TestReplyLinksWithFlags: refresh still finds an agent's reply when the prompt's closing line
// carries --config and --vault flags, and still ends it at a later prompt's closing line.
func TestReplyLinksWithFlags(t *testing.T) {
	t.Parallel()
	flags := config.Flags{Config: "/my cfg/worklog.toml", Vault: "/my vault/repo"}
	text := "> " + send.Closing(send.Item("port"), "/v/n.md", "/bin/worklog", flags) + "\n" +
		"Done: https://github.com/o/infra/pull/7\n" +
		"> " + send.Closing(send.Item("dns"), "/v/n.md", "/bin/worklog", flags) + "\n" +
		"Done: https://github.com/o/infra/pull/8\n"
	for id, want := range map[string][]string{
		"port": {"https://github.com/o/infra/pull/7"},
		"dns":  {"https://github.com/o/infra/pull/8"},
	} {
		if got, ok := replyLinks(text, id); !ok || !slices.Equal(got, want) {
			t.Errorf("^%s: links %v %v, want %v", id, got, ok, want)
		}
	}
}

// TestReplyLinksTwoPrompts gives each of the prompts sent to one pane only the links from its
// own reply: a reply ends at the next prompt's closing line, for a work item or a ref, not at
// a mention of an item in reply prose.
func TestReplyLinksTwoPrompts(t *testing.T) {
	t.Parallel()
	text := "> " + send.Closing(send.Item("port"), "/v/n.md", "", config.Flags{}) + "\n" +
		"Done, unlike work item ^dns: https://github.com/o/infra/pull/7\n" +
		"Recorded work item ^port in the worklog.\n" +
		"> " + send.Closing(send.Item("dns"), "/v/n.md", "", config.Flags{}) + "\n" +
		"Done: https://github.com/o/infra/pull/8\n" +
		"> " + send.Closing("o/infra#3", "/v/n.md", "", config.Flags{}) + "\n" +
		"Done: https://github.com/o/infra/pull/9\n"
	for id, want := range map[string][]string{
		"port": {"https://github.com/o/infra/pull/7"},
		"dns":  {"https://github.com/o/infra/pull/8"},
	} {
		if got, ok := replyLinks(text, id); !ok || !slices.Equal(got, want) {
			t.Errorf("^%s: links %v %v, want %v", id, got, ok, want)
		}
	}
}

// TestReplyLinksLaterPromptBody pins the limit spec §11 records: a later prompt's own body, before
// its closing line, still counts as the earlier item's reply.
func TestReplyLinksLaterPromptBody(t *testing.T) {
	t.Parallel()
	text := "> " + send.Closing(send.Item("port"), "/v/n.md", "", config.Flags{}) + "\n" +
		"Done: https://github.com/o/infra/pull/7\n" +
		"> Fix https://github.com/o/infra/issues/5\n" +
		"> " + send.Closing(send.Item("dns"), "/v/n.md", "", config.Flags{}) + "\n"
	want := []string{"https://github.com/o/infra/pull/7", "https://github.com/o/infra/issues/5"}
	if got, ok := replyLinks(text, "port"); !ok || !slices.Equal(got, want) {
		t.Errorf("links %v %v, want %v", got, ok, want)
	}
}

func TestCommand(t *testing.T) {
	t.Parallel()
	sh := "/bin/sh"
	out, err := Command("sh", hosttools.Program(sh, nil))(t.Context(), "-c", "echo out")
	if err != nil || string(out) != "out\n" {
		t.Fatalf("out %q, err %v", out, err)
	}
	const script = `echo '{"error":{"code":"pane_not_found"}}' >&2; exit 1`
	_, err = Command("sh", hosttools.Program(sh, nil))(t.Context(), "-c", script)
	var exit *ExitError
	if !errors.As(err, &exit) || string(exit.Stderr) != "{\"error\":{\"code\":\"pane_not_found\"}}\n" {
		t.Fatalf("err %v", err)
	}
	if err.Error() != "sh -c "+script+`: {"error":{"code":"pane_not_found"}}` {
		t.Errorf("message %q", err)
	}
}

// TestReplyRoutes reads a reply from the pane the send recorded on the record, whatever
// workspace its prompt names, appends only the links the summary lacks, and reads none for a
// record that records no pane.
func TestReplyRoutes(t *testing.T) {
	t.Parallel()
	read := func(id, links string) string { return paneText(id, "do the thing", "⏺ "+links) }
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Done})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t2", Pane: "w5/p2", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w9", Tab: "w9/t2", Pane: "w9/p2", Status: rex.Idle})
		s.Block("w5/p2").Screen = read("port", "PR: https://github.com/o/infra/pull/5")
		s.Block("w9/p2").Screen = read("key", "https://github.com/o/infra/pull/1 and https://github.com/o/infra/pull/2")
	})
	v := newVault(t)
	v.add("port", "state: WAITING\nkind: send\ntitle: open the port\npane: w5/p2\n")
	v.add("key", "state: WAITING\nkind: send\ntitle: rotate the key\nsummary: 'acked: https://github.com/o/infra/pull/1'\npane: w9/p2\nws: /ws\n")
	v.add("old", "state: WAITING\nkind: send\ntitle: sent before panes were recorded\n")
	applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()})
	if len(applied) != 2 {
		t.Fatalf("applied %+v skipped %+v", applied, skipped)
	}
	if want := []Skipped{{Item: "old", Reason: "not sent yet"}}; !slices.Equal(skipped, want) {
		t.Errorf("skipped %+v, want %+v", skipped, want)
	}
	if r := v.get("port"); !r.Acked || r.Summary != "acked: infra#5" || !slices.Equal(r.Links, []string{"https://github.com/o/infra/pull/5"}) || r.State != note.Waiting {
		t.Errorf("port %+v", r)
	}
	if r := v.get("key"); !r.Acked || r.Summary != "acked: infra#1, infra#2" || !slices.Equal(r.Links, []string{"https://github.com/o/infra/pull/1", "https://github.com/o/infra/pull/2"}) {
		t.Errorf("key %+v", r)
	}
	for _, id := range []string{"port", "key"} {
		if raw := v.raw(id); !strings.Contains(raw, "\nacked: true\n") {
			t.Errorf("%s did not write acked: true on disk:\n%s", id, raw)
		}
	}
}

// An acknowledged send record keeps its acked status when its summary is reworded by hand:
// sentStatus still reports acked, and a later reply appends to the reworded summary instead of
// replacing it with `acked: ...`.
func TestSendAckedSurvivesRewordedSummary(t *testing.T) {
	t.Parallel()
	read := func(id, links string) string { return paneText(id, "do the thing", "⏺ "+links) }
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t2", Pane: "w5/p2", Status: rex.Idle})
		s.Block("w5/p2").Screen = read("port", "PR: https://github.com/o/infra/pull/5")
	})
	v := newVault(t)
	v.add("port", "state: WAITING\nkind: send\ntitle: open the port\npane: w5/p2\n")
	rec := Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()}
	if applied, _ := v.run(rec); len(applied) != 1 || applied[0].Status != statusAcked {
		t.Fatalf("first ack: %+v", applied)
	}
	if raw := v.raw("port"); !strings.Contains(raw, "\nacked: true\n") {
		t.Fatalf("first ack did not write acked key on disk:\n%s", raw)
	}
	// Reword the summary by hand; acked stays set and sentStatus still reads acked.
	if _, err := v.store.Update(t.Context(), date, "test", "port", func(r *record.Record) error {
		r.Summary = "infra team opened the PR"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := sentStatus(v.get("port")); got != statusAcked {
		t.Fatalf("sentStatus after reword = %q, want %q", got, statusAcked)
	}
	// A later reply appends to the reworded summary rather than starting over with `acked: `.
	rx.Edit(func(s *rextest.State) {
		s.Block("w5/p2").Screen = read("port", "https://github.com/o/infra/pull/5 and https://github.com/o/infra/pull/6")
	})
	if applied, _ := v.run(rec); len(applied) != 1 || applied[0].Status != statusAcked {
		t.Fatalf("second reply: %+v", applied)
	}
	if r := v.get("port"); !r.Acked || r.Summary != "infra team opened the PR, infra#6" ||
		!slices.Equal(r.Links, []string{"https://github.com/o/infra/pull/5", "https://github.com/o/infra/pull/6"}) {
		t.Errorf("after second reply: %+v", r)
	}
}

// TestReplyReadFails reports a screen capture that exits non-zero as why the record stays sent.
func TestReplyReadFails(t *testing.T) {
	t.Parallel()
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w9", Tab: "w9/t2", Pane: "w9/p2", Status: rex.Idle})
		s.Fail = map[string]string{"capture": "Error: block gone (status=404 code=not_found)"}
	})
	v := newVault(t)
	v.add("key", "state: WAITING\nkind: send\ntitle: rotate the key\npane: w9/p2\nws: /ws\n")
	before := v.all()
	applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()})
	if v.all() != before || len(applied) != 0 {
		t.Fatalf("applied %+v", applied)
	}
	want := `rex: rex capture: Error: block gone (status=404 code=not_found)`
	if len(skipped) != 1 || skipped[0].Reason != want {
		t.Errorf("skipped %+v, want %q", skipped, want)
	}
}

// TestGatherThroughAnyTracker reads evidence from a tracker.Tracker that is not GitHub's, so
// refresh holds no gh output of its own.
func TestGatherThroughAnyTracker(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("done", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\n")
	v.add("gone", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\n")
	v.add("merged", "state: IN_PROGRESS\nkind: issue\nref: o/r#3\n")
	tr := trackertest.New(t)
	tr.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, State: tracker.Closed, Reason: tracker.Completed,
		ClosedBy: "https://github.com/o/r/pull/31"})
	tr.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 3}, State: tracker.Merged, PullRequest: true,
		URL: "https://github.com/o/r/pull/3"})
	applied, skipped := v.run(Reconciler{Tracker: tr, Rex: rextest.New(t).Client()})
	want := []Applied{
		{Applied: run.Applied{Item: "done", Ref: "o/r#1", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"}},
		{Applied: run.Applied{Item: "merged", Ref: "o/r#3", From: "IN_PROGRESS", To: "DONE", Summary: "merged https://github.com/o/r/pull/3"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || skipped[0].Reason != "o/r#2: not found" {
		t.Errorf("skipped %+v", skipped)
	}
}

// addLinear adds one record per Linear ref, ids lin1... in the order of the refs.
func addLinear(v *vault) {
	v.add("lin1", "state: IN_PROGRESS\nkind: issue\nref: acme/ENG-1\n")
	v.add("lin2", "state: IN_PROGRESS\nkind: issue\nref: acme/ENG-2\n")
	v.add("lin3", "state: IN_PROGRESS\nkind: issue\nref: acme/ENG-3\n")
	v.add("lin4", "state: IN_PROGRESS\nkind: issue\nref: acme/ENG-4\n")
	v.add("gh9", "state: IN_PROGRESS\nkind: issue\nref: o/r#9\n")
}

// TestGatherReconcilesLinearRefs routes a Linear ref to the Linear tracker and a GitHub ref to
// GitHub: completed is DONE, canceled DROPPED, each naming the Linear state; others prove nothing.
func TestGatherReconcilesLinearRefs(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	addLinear(v)
	lref := func(k int) tracker.Ref { return tracker.Ref{Workspace: "acme", Team: "ENG", N: k} }
	gh, lin := trackertest.New(t), trackertest.New(t)
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, State: tracker.Closed, Reason: tracker.NotPlanned, URL: "https://github.com/o/r/issues/9"})
	lin.Add(tracker.Issue{Ref: lref(1), State: tracker.Closed, Reason: tracker.Completed, URL: "https://linear.app/acme/issue/ENG-1"})
	lin.Add(tracker.Issue{Ref: lref(2), State: tracker.Closed, Reason: tracker.NotPlanned, URL: "https://linear.app/acme/issue/ENG-2"})
	lin.Add(tracker.Issue{Ref: lref(3)})
	applied, skipped := v.run(Reconciler{Tracker: tracker.Router{GitHub: gh, Linear: lin}, Rex: rextest.New(t).Client()})
	want := []Applied{
		{Applied: run.Applied{Item: "gh9", Ref: "o/r#9", From: "IN_PROGRESS", To: "DROPPED", Summary: "closed as not planned: https://github.com/o/r/issues/9"}},
		{Applied: run.Applied{Item: "lin1", Ref: "acme/ENG-1", From: "IN_PROGRESS", To: "DONE", Summary: "Linear state completed: https://linear.app/acme/issue/ENG-1"}},
		{Applied: run.Applied{Item: "lin2", Ref: "acme/ENG-2", From: "IN_PROGRESS", To: "DROPPED", Summary: "Linear state canceled: https://linear.app/acme/issue/ENG-2"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 2 || !strings.Contains(skipped[0].Reason, "acme/ENG-3 is open") ||
		!strings.Contains(skipped[1].Reason, "not found") {
		t.Errorf("skipped %+v", skipped)
	}
	if len(gh.Reads()) != 1 || len(lin.Reads()) != 4 {
		t.Errorf("reads: gh %v, linear %v", gh.Reads(), lin.Reads())
	}
}

// TestGatherSkipsLinearFailures leaves a Linear record alone, with why, when its workspace has no
// key or the API fails, and still reconciles the GitHub record beside it.
func TestGatherSkipsLinearFailures(t *testing.T) {
	t.Parallel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	t.Cleanup(api.Close)
	for name, keys := range map[string]map[string]tracker.Key{
		"no workspace": {},
		"api failure":  {"acme": func(context.Context) (string, error) { return "k", nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			addLinear(v)
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, State: tracker.Closed, Reason: tracker.Completed, ClosedBy: "https://github.com/o/r/pull/9"})
			lin := tracker.NewLinear(api.Client(), api.URL, keys)
			applied, skipped := v.run(Reconciler{Tracker: tracker.Router{GitHub: gh, Linear: lin}, Rex: rextest.New(t).Client()})
			if len(applied) != 1 || applied[0].Item != "gh9" || len(skipped) != 4 {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			want := "no [linear.acme] in config"
			if name == "api failure" {
				want = "HTTP 502"
			}
			if !strings.Contains(skipped[0].Reason, want) {
				t.Errorf("reason %q, want %q", skipped[0].Reason, want)
			}
		})
	}
}

// TestGatherLinearNotAvailable skips a Linear ref when no Linear tracker was built.
func TestGatherLinearNotAvailable(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	addLinear(v)
	_, skipped := v.run(Reconciler{Tracker: tracker.Router{GitHub: trackertest.New(t)}, Rex: rextest.New(t).Client()})
	if i := slices.IndexFunc(skipped, func(s Skipped) bool { return s.Item == "lin1" }); i < 0 || !strings.Contains(skipped[i].Reason, "linear: not available") {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestInReviewClosesIdleTab closes the tab of an IN_REVIEW record's idle worker (#293) and drops
// its pane, keeping ws (so the checkout stays, and a later DONE removes it as before); a working
// worker is left alone.
func TestInReviewClosesIdleTab(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Working})
	})
	v := newVault(t)
	v.add("i1", "state: IN_REVIEW\nkind: issue\nref: o/r#1\npane: w1/p1\nws: "+ws+"1\n")
	v.add("i2", "state: IN_REVIEW\nkind: issue\nref: o/r#2\npane: w2/p1\nws: "+ws+"2\n")
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("OPEN", "", "")}, "o/r#2": {out: issue("OPEN", "", "")}}}
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()})
	if w := rx.Writes(); w != "close w1/t1\n" {
		t.Errorf("rex writes %q, want only the idle worker's tab closed", w)
	}
	applied, _, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 1 || applied[0].Item != "i1" || applied[0].To != "IN_REVIEW" || applied[0].Pane != "w1/p1" || applied[0].Tab != "w1/t1" {
		t.Errorf("applied %+v", applied)
	}
	if r := v.get("i1"); r.Pane != "" || r.WS != ws+"1" || r.State != note.InReview {
		t.Errorf("i1 %+v", r)
	}
	if r := v.get("i2"); r.Pane != "w2/p1" || r.WS != ws+"2" {
		t.Errorf("i2 %+v", r)
	}
}

// TestInProgressStalledWorker moves an IN_PROGRESS record to WAITING `stalled:` when its fresh
// worker is idle or done and still bears its dispatch name (#294). A working worker, a renamed
// one and a session's agent (no ws) leave the record alone.
func TestInProgressStalledWorker(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "mine", Workspace: "w3", Tab: "w3/t1", Pane: "w3/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-4", Workspace: "w4", Tab: "w4/t1", Pane: "w4/p1", Status: rex.Done})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-5", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("i1", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\npane: w1/p1\nws: "+ws+"1\n")
	v.add("i2", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\npane: w2/p1\nws: "+ws+"2\n")
	v.add("i3", "state: IN_PROGRESS\nkind: issue\nref: o/r#3\npane: w3/p1\nws: "+ws+"3\n")
	v.add("i4", "state: IN_PROGRESS\nkind: issue\nref: o/r#4\npane: w4/p1\nws: "+ws+"4\n")
	v.add("i5", "state: IN_PROGRESS\nkind: issue\nref: o/r#5\npane: w5/p1\n")
	replies := map[string]reply{}
	for i := 1; i <= 5; i++ {
		replies[fmt.Sprintf("o/r#%d", i)] = reply{out: issue("OPEN", "", "")}
	}
	gh := &fake{t: t, keyOf: ghKey(t), replies: replies}
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()})
	if w := rx.Writes(); w != "" {
		t.Errorf("rex writes %q, want none", w)
	}
	applied, _, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	want := []Applied{
		{Applied: run.Applied{Item: "i1", Ref: "o/r#1", From: "IN_PROGRESS", To: "WAITING", Summary: "stalled: worker idle in pane w1/p1"}},
		{Applied: run.Applied{Item: "i4", Ref: "o/r#4", From: "IN_PROGRESS", To: "WAITING", Summary: "stalled: worker idle in pane w4/p1"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied:\n%+v\nwant:\n%+v", applied, want)
	}
	if r := v.get("i1"); r.State != note.Waiting || !strings.HasPrefix(r.Summary, run.StalledPrefix) {
		t.Errorf("i1 %+v", r)
	}
}

// TestInProgressSupervisedWorker checks refresh's worker checks against a claude running under
// playpen (#400): working stays IN_PROGRESS as claude, idle stalls, and a bare supervisor with
// no status record is an exited worker.
func TestInProgressSupervisedWorker(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "playpen", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Working})
		s.Block("w1/p1").App = "claude-code"
		s.Agent(rex.Agent{Kind: "playpen", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Idle})
		s.Block("w2/p1").App = "claude-code"
		s.Agent(rex.Agent{Kind: "playpen", Name: "r-3", Workspace: "w3", Tab: "w3/t1", Pane: "w3/p1"})
	})
	v := newVault(t)
	v.add("i1", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\npane: w1/p1\nws: "+ws+"1\n")
	v.add("i2", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\npane: w2/p1\nws: "+ws+"2\n")
	v.add("i3", "state: IN_PROGRESS\nkind: issue\nref: o/r#3\npane: w3/p1\nws: "+ws+"3\n")
	replies := map[string]reply{
		"o/r#1": {out: issue("OPEN", "", "")},
		"o/r#2": {out: issue("OPEN", "", "")},
		"o/r#3": {out: issue("OPEN", "", "")},
	}
	gh := &fake{t: t, keyOf: ghKey(t), replies: replies}
	plan := v.gather(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()})
	applied, skipped, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	want := []Applied{
		{Applied: run.Applied{Item: "i2", Ref: "o/r#2", From: "IN_PROGRESS", To: "WAITING", Summary: "stalled: worker idle in pane w2/p1"}},
		{Applied: run.Applied{Item: "i3", Ref: "o/r#3", From: "IN_PROGRESS", To: "WAITING", Summary: "worker exited: no agent in pane w3/p1"}},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied:\n%+v\nwant:\n%+v", applied, want)
	}
	if len(skipped) != 1 || skipped[0].Item != "i1" || !strings.Contains(skipped[0].Reason, "its worker claude in pane w1/p1 is working") {
		t.Errorf("skipped = %+v, want i1 working as claude", skipped)
	}
}

// gitCalls is a Runner for git that records its calls and succeeds, as `git worktree prune` does
// for a checkout already gone: the checkouts of these tests are not on disk.
type gitCalls struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (g *gitCalls) run(_ context.Context, args ...string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, strings.Join(args, " "))
	return nil, g.err
}

func noGit(context.Context, ...string) ([]byte, error) { return nil, nil }

// TestFinishingRefreshClosesTabAndCheckout is #347: the refresh that moves a fresh dispatch's
// record to DONE closes its tab and removes its checkout, in its one mutation.
func TestFinishingRefreshClosesTabAndCheckout(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-"
	projects := config.Projects{Root: "/src"}
	merged := func(n string) map[string]reply {
		return map[string]reply{"o/r#" + n: {out: pr("MERGED", "https://github.com/o/r/pull/"+n)}}
	}
	t.Run("idle agent: moved, tab closed, checkout removed", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		})
		v := newVault(t)
		v.add("i1", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\npane: w1/p1\nws: "+ws+"1\n")
		git := &gitCalls{}
		gh := &fake{t: t, keyOf: ghKey(t), replies: merged("1")}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(applied) != 1 || applied[0].To != "DONE" || applied[0].Pane != "w1/p1" || applied[0].Tab != "w1/t1" || applied[0].Workspace != ws+"1" {
			t.Errorf("applied %+v", applied)
		}
		if len(skipped) != 0 {
			t.Errorf("skipped %+v", skipped)
		}
		if w := rx.Writes(); w != "close w1/t1\n" {
			t.Errorf("rex writes %q", w)
		}
		if r := v.get("i1"); r.State != note.Done || r.Pane != "" || r.WS != "" {
			t.Errorf("i1 %+v", r)
		}
		if len(git.calls) != 1 {
			t.Errorf("git calls %q, want the checkout removed", git.calls)
		}
	})
	t.Run("unattended prefixed tab: moved, tab closed, checkout removed", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			role     string
			tabLabel string
			wsPath   string
		}{
			{"implement", "🤖 r-5", ws + "5"},
			{"rework", "♻️ r-5", ws + "5+rework"},
			{"review", "🔍 r-5", ws + "5"},
			{"respond", "💬 r-5", ws + "5"},
		} {
			t.Run(tc.role, func(t *testing.T) {
				t.Parallel()
				rx := rextest.New(t)
				rx.Edit(func(s *rextest.State) {
					s.Agent(rex.Agent{Kind: "claude", Name: "r-5", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Idle})
					s.Sessions[0].WindowLabels = map[string]string{"t1": tc.tabLabel}
				})
				v := newVault(t)
				v.add("i5", "state: IN_PROGRESS\nkind: issue\nref: o/r#5\npane: w5/p1\nws: "+tc.wsPath+"\n")
				git := &gitCalls{}
				gh := &fake{t: t, keyOf: ghKey(t), replies: merged("5")}
				applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
				if len(applied) != 1 || applied[0].To != "DONE" || applied[0].Pane != "w5/p1" || applied[0].Tab != "w5/t1" || applied[0].Workspace != tc.wsPath {
					t.Errorf("applied %+v", applied)
				}
				if len(skipped) != 0 {
					t.Errorf("skipped %+v", skipped)
				}
				if w := rx.Writes(); w != "close w5/t1\n" {
					t.Errorf("rex writes %q", w)
				}
				if r := v.get("i5"); r.State != note.Done || r.Pane != "" || r.WS != "" {
					t.Errorf("i5 %+v", r)
				}
				if len(git.calls) != 1 {
					t.Errorf("git calls %q, want the checkout removed", git.calls)
				}
			})
		}
		t.Run("triage", func(t *testing.T) {
			t.Parallel()
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: "r-triage-claude-default", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
				s.Sessions[0].WindowLabels = map[string]string{"t1": "🏷️ triage r-1 one"}
			})
			v := newVault(t)
			v.add("r-1", "state: DONE\nkind: triage\nrepo: o/r\nref: o/r#1\ntitle: one\npane: w1/p1\n")
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, Title: "one"})
			router := tracker.Router{GitHub: gh}
			plan := v.gather(Reconciler{Tracker: router, Sources: router, Rex: rx.Client(), Projects: projects,
				Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
				Models:    []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}}})
			if _, skipped, err := v.apply(plan); err != nil || len(skipped) != 0 {
				t.Fatalf("apply err=%v skipped=%+v", err, skipped)
			}
			if w := rx.Writes(); w != "close w1/t1\n" {
				t.Errorf("rex writes %q, want close w1/t1", w)
			}
			if r := v.get("r-1"); r.Pane != "" {
				t.Errorf("triage pane not dropped: %+v", r)
			}
		})
	})
	t.Run("working agent: moved, tab and checkout kept", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Working})
		})
		v := newVault(t)
		v.add("i2", "state: IN_PROGRESS\nkind: issue\nref: o/r#2\npane: w2/p1\nws: "+ws+"2\n")
		git := &gitCalls{}
		gh := &fake{t: t, keyOf: ghKey(t), replies: merged("2")}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(applied) != 1 || applied[0].To != "DONE" || applied[0].Pane != "" || applied[0].Workspace != "" {
			t.Errorf("applied %+v", applied)
		}
		if len(skipped) != 1 {
			t.Errorf("skipped %+v, want why the tab stays", skipped)
		}
		if r := v.get("i2"); r.State != note.Done || r.Pane != "w2/p1" || r.WS != ws+"2" {
			t.Errorf("i2 %+v", r)
		}
		if w := rx.Writes(); w != "" || len(git.calls) != 0 {
			t.Errorf("rex writes %q, git calls %q", w, git.calls)
		}
	})
	t.Run("checkout removal fails: tab closed, ws kept", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-3", Workspace: "w3", Tab: "w3/t1", Pane: "w3/p1", Status: rex.Idle})
		})
		v := newVault(t)
		v.add("i3", "state: IN_PROGRESS\nkind: issue\nref: o/r#3\npane: w3/p1\nws: "+ws+"3\n")
		git := &gitCalls{err: errors.New("boom")}
		gh := &fake{t: t, keyOf: ghKey(t), replies: merged("3")}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(applied) != 1 || applied[0].Pane != "w3/p1" || applied[0].Workspace != "" {
			t.Errorf("applied %+v", applied)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "retried next refresh") {
			t.Errorf("skipped %+v", skipped)
		}
		if r := v.get("i3"); r.State != note.Done || r.Pane != "" || r.WS != ws+"3" {
			t.Errorf("i3 %+v", r)
		}
	})
	t.Run("an old DONE record with pane and ws finishes in one pass", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-4", Workspace: "w4", Tab: "w4/t1", Pane: "w4/p1", Status: rex.Idle})
		})
		v := newVault(t)
		v.add("i4", "state: DONE\nkind: issue\nref: o/r#4\npane: w4/p1\nws: "+ws+"4\nclosed: 2026-10-01\n")
		git := &gitCalls{}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(applied) != 1 || applied[0].Tab != "w4/t1" || applied[0].Workspace != ws+"4" || len(skipped) != 0 {
			t.Errorf("applied %+v, skipped %+v", applied, skipped)
		}
		if r := v.get("i4"); r.Pane != "" || r.WS != "" {
			t.Errorf("i4 %+v", r)
		}
	})
}

// TestRemovedCheckoutIsUntrusted: the refresh that removes a checkout drops its entry, and no
// other, from the trust files; a file it cannot edit is a warning, and the checkout still goes.
func TestRemovedCheckoutIsUntrusted(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-1"
	trusted := `{"trustedWorkspaces": ["/ws/o/r", "` + ws + `", "/ws/o/r/issue-10"]}`
	for _, c := range []struct {
		name, body, want string
		git              error
		warnings         int
	}{
		{"removed", trusted, `{"trustedWorkspaces":["/ws/o/r","/ws/o/r/issue-10"]}`, nil, 0},
		{"checkout kept", trusted, `{"trustedWorkspaces":["/ws/o/r","` + ws + `","/ws/o/r/issue-10"]}`, errors.New("dirty"), 0},
		{"unparsable", "{", "{", nil, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(file, []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			v := newVault(t)
			v.add("i1", "state: DONE\nkind: issue\nref: o/r#1\nws: "+ws+"\nclosed: 2026-10-01\n")
			git := &gitCalls{err: c.git}
			plan := v.gather(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rextest.New(t).Client(),
				Git: git.run, Projects: config.Projects{Root: "/src"}, TrustFiles: []string{file}})
			if w := plan.Warnings(); len(w) != c.warnings {
				t.Errorf("warnings %q, want %d", w, c.warnings)
			}
			if _, _, err := v.apply(plan); err != nil {
				t.Fatal(err)
			}
			if got := v.get("i1").WS; (got == "") != (c.git == nil) {
				t.Errorf("ws %q", got)
			}
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if json.Compact(&got, b) != nil {
				got.Write(b)
			}
			if got.String() != c.want {
				t.Errorf("trust file %s, want %s", got.String(), c.want)
			}
		})
	}
}

// TestRemovedCheckoutDropsItsRun: the refresh that removes a checkout has its environment remove
// the run, and warns of what is left; a kept checkout keeps it.
func TestRemovedCheckoutDropsItsRun(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-1"
	run := []environment.Checkout{{Repo: "o/r", Name: "issue-1", Path: ws}}
	for _, c := range []struct {
		name     string
		git      error
		left     []string
		removed  []environment.Checkout
		warnings []string
	}{
		{name: "removed", removed: run},
		{name: "something is left", left: []string{"not its x: y"}, removed: run,
			warnings: []string{"i1: its checkout " + ws + " is removed but not its x: y"}},
		{name: "checkout kept", git: errors.New("dirty")},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			env := environmenttest.New(t)
			env.Leave(c.left...)
			v := newVault(t)
			v.add("i1", "state: DONE\nkind: issue\nref: o/r#1\nws: "+ws+"\nclosed: 2026-10-01\n")
			plan := v.gather(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rextest.New(t).Client(),
				Git: (&gitCalls{err: c.git}).run, Projects: config.Projects{Root: "/src"}, Environment: environment.Set{Default: env}})
			if w := plan.Warnings(); !slices.Equal(w, c.warnings) {
				t.Errorf("warnings %q, want %q", w, c.warnings)
			}
			if got := env.Removed(); !slices.Equal(got, c.removed) {
				t.Errorf("removed %v, want %v", got, c.removed)
			}
		})
	}
}

// TestInReviewTakesItsPRFromTheSummary sets the pr of an IN_REVIEW record whose worker linked its
// PR only in the summary, even when no other evidence changes it, and leaves a set pr alone.
func TestInReviewTakesItsPRFromTheSummary(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("bare", "state: IN_REVIEW\nkind: batch\nsummary: '[r#5](https://github.com/o/r/pull/5): CI green'\n")
	v.add("set", "state: IN_REVIEW\nkind: batch\nsummary: '[r#5](https://github.com/o/r/pull/5)'\npr: o/r#4\n")
	applied, _ := v.run(Reconciler{Tracker: tracker.NewGitHub(Command("gh", nil)), Rex: rex.New("", nil)})
	if len(applied) != 1 || applied[0].Item != "bare" || applied[0].PR != "https://github.com/o/r/pull/5" || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v", applied)
	}
	if r := v.get("bare"); r.PR != "https://github.com/o/r/pull/5" || r.State != note.InReview {
		t.Errorf("bare %+v", r)
	}
	if r := v.get("set"); r.PR != "o/r#4" {
		t.Errorf("set %+v", r)
	}
}

// TestBatchRefresh: a batch record stays open while any member is open (or it has none), moves
// to DONE once every member is DONE or DROPPED, moves to DROPPED when every member is DROPPED,
// and closes its tab and removes its checkout under the same guards as any fresh dispatch.
func TestBatchRefresh(t *testing.T) {
	t.Parallel()
	const (
		batchID = "bosun-batch-r-1"
		ws      = "/ws/o/r/" + batchID
	)
	projects := config.Projects{Root: "/src"}

	t.Run("partial stays open", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-" + batchID, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Working})
		})
		v := newVault(t)
		v.add(batchID, "state: IN_PROGRESS\nkind: batch\nrepo: o/r\npane: w1/p1\nws: "+ws+"\n")
		v.add("r-1", "state: IN_PROGRESS\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\n")
		v.add("r-2", "state: IN_PROGRESS\nkind: issue\nrepo: o/r\nref: o/r#2\nbatch: "+batchID+"\n")
		gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
			"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)},
			"o/r#2": {out: issue("OPEN", "", "")},
		}}
		git := &gitCalls{}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(applied) != 1 || applied[0].Item != "r-1" || applied[0].To != "DONE" {
			t.Fatalf("applied %+v", applied)
		}
		if r := v.get(batchID); r.State != note.InProgress || r.Pane != "w1/p1" || r.WS != ws {
			t.Errorf("batch %+v, want still IN_PROGRESS with marker", r)
		}
		if w := rx.Writes(); w != "" || len(git.calls) != 0 {
			t.Errorf("rex writes %q, git calls %q, want none", w, git.calls)
		}
		if !slices.ContainsFunc(skipped, func(s Skipped) bool { return s.Item == batchID && strings.Contains(s.Reason, "still open") }) {
			t.Errorf("skipped %+v, want batch named with still open", skipped)
		}
	})

	t.Run("all done closes batch, tab and checkout", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-" + batchID, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		})
		v := newVault(t)
		v.add(batchID, "state: IN_PROGRESS\nkind: batch\nrepo: o/r\npane: w1/p1\nws: "+ws+"\n")
		v.add("r-1", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\nclosed: 2026-10-17\n")
		v.add("r-2", "state: IN_REVIEW\nkind: issue\nrepo: o/r\nref: o/r#2\nbatch: "+batchID+"\n")
		gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
			"o/r#2": {out: issue("CLOSED", "COMPLETED", byPR)},
		}}
		git := &gitCalls{}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(skipped) != 0 {
			t.Errorf("skipped %+v", skipped)
		}
		var gotBatch *Applied
		for i := range applied {
			if applied[i].Item == batchID {
				gotBatch = &applied[i]
			}
		}
		if gotBatch == nil || gotBatch.To != "DONE" || gotBatch.Pane != "w1/p1" || gotBatch.Tab != "w1/t1" || gotBatch.Workspace != ws {
			t.Fatalf("applied %+v", applied)
		}
		if r := v.get(batchID); r.State != note.Done || r.Closed != date || r.Pane != "" || r.WS != "" {
			t.Errorf("batch %+v", r)
		}
		if w := rx.Writes(); w != "close w1/t1\n" || len(git.calls) != 1 {
			t.Errorf("rex writes %q, git calls %q", w, git.calls)
		}
	})

	t.Run("mixed done and dropped moves batch to DONE", func(t *testing.T) {
		t.Parallel()
		v := newVault(t)
		v.add(batchID, "state: IN_REVIEW\nkind: batch\nrepo: o/r\nws: "+ws+"\n")
		v.add("r-1", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\nclosed: 2026-10-17\n")
		v.add("r-2", "state: IN_PROGRESS\nkind: issue\nrepo: o/r\nref: o/r#2\nbatch: "+batchID+"\n")
		gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
			"o/r#2": {out: issue("CLOSED", "NOT_PLANNED", "")},
		}}
		git := &gitCalls{}
		_, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rextest.New(t).Client(), Git: git.run, Projects: projects})
		if len(skipped) != 0 {
			t.Errorf("skipped %+v", skipped)
		}
		if r := v.get(batchID); r.State != note.Done || r.WS != "" {
			t.Errorf("batch %+v, want DONE with ws cleared", r)
		}
		if len(git.calls) != 1 {
			t.Errorf("git calls %q, want checkout removed", git.calls)
		}
	})

	t.Run("all dropped moves batch to DROPPED and releases tab and checkout", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-" + batchID, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Done})
		})
		v := newVault(t)
		v.add(batchID, "state: IN_PROGRESS\nkind: batch\nrepo: o/r\npane: w1/p1\nws: "+ws+"\n")
		v.add("r-1", "state: DROPPED\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\nclosed: 2026-10-17\n")
		v.add("r-2", "state: IN_PROGRESS\nkind: issue\nrepo: o/r\nref: o/r#2\nbatch: "+batchID+"\n")
		gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{
			"o/r#2": {out: issue("CLOSED", "NOT_PLANNED", "")},
		}}
		git := &gitCalls{}
		applied, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(skipped) != 0 {
			t.Errorf("skipped %+v", skipped)
		}
		if !slices.ContainsFunc(applied, func(a Applied) bool {
			return a.Item == batchID && a.To == "DROPPED" && a.Tab == "w1/t1" && a.Workspace == ws
		}) {
			t.Fatalf("applied %+v", applied)
		}
		if r := v.get(batchID); r.State != note.Dropped || r.Closed != date || r.Pane != "" || r.WS != "" {
			t.Errorf("batch %+v", r)
		}
		if w := rx.Writes(); w != "close w1/t1\n" || len(git.calls) != 1 {
			t.Errorf("rex writes %q, git calls %q", w, git.calls)
		}
	})

	t.Run("working agent: batch closes, tab and checkout kept", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Name: "r-" + batchID, Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Working})
		})
		v := newVault(t)
		v.add(batchID, "state: IN_PROGRESS\nkind: batch\nrepo: o/r\npane: w1/p1\nws: "+ws+"\n")
		v.add("r-1", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\nclosed: 2026-10-17\n")
		git := &gitCalls{}
		_, skipped := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client(), Git: git.run, Projects: projects})
		if len(skipped) != 1 || skipped[0].Item != batchID {
			t.Errorf("skipped %+v", skipped)
		}
		if r := v.get(batchID); r.State != note.Done || r.Pane != "w1/p1" || r.WS != ws {
			t.Errorf("batch %+v, want DONE keeping pane and ws", r)
		}
		if w := rx.Writes(); w != "" || len(git.calls) != 0 {
			t.Errorf("rex writes %q, git calls %q", w, git.calls)
		}
	})

	t.Run("batch with no members stays open", func(t *testing.T) {
		t.Parallel()
		v := newVault(t)
		v.add("empty-batch", "state: TODO\nkind: batch\nrepo: o/r\n")
		applied, _ := v.run(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rextest.New(t).Client()})
		if len(applied) != 0 || v.get("empty-batch").State != note.Todo {
			t.Errorf("applied %+v, state %s", applied, v.get("empty-batch").State)
		}
	})

	t.Run("member added before Apply skips closing the batch", func(t *testing.T) {
		t.Parallel()
		v := newVault(t)
		v.add(batchID, "state: IN_PROGRESS\nkind: batch\nrepo: o/r\n")
		v.add("r-1", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nbatch: "+batchID+"\nclosed: 2026-10-17\n")
		plan := v.gather(Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rextest.New(t).Client()})
		v.add("r-2", "state: TODO\nkind: issue\nrepo: o/r\nref: o/r#2\nbatch: "+batchID+"\n")
		applied, skipped, err := v.apply(plan)
		if err != nil {
			t.Fatal(err)
		}
		if len(applied) != 0 || v.get(batchID).State != note.InProgress || len(skipped) != 1 || skipped[0].Item != batchID {
			t.Errorf("applied %+v, skipped %+v, state %s", applied, skipped, v.get(batchID).State)
		}
	})
}

// TestTodoDeadSendPane is #383: a TODO record with a pane and no ws (from a send) drops its pane
// once rex no longer lists it, keeps it while rex still lists it in any status, and keeps it with
// a skipped reason when rex fails.
func TestTodoDeadSendPane(t *testing.T) {
	t.Parallel()
	openRef := func(t *testing.T) tracker.Tracker {
		t.Helper()
		tr := trackertest.New(t)
		tr.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, State: tracker.Open})
		return tr
	}
	t.Run("pane gone: dropped, record stays TODO", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			edit func(*rextest.State)
		}{
			{"workspace gone", func(*rextest.State) {}},
			{"pane gone in live workspace", func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Status: rex.Idle})
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rx := rextest.New(t)
				rx.Edit(tc.edit)
				v := newVault(t)
				v.add("r-1", "state: TODO\nkind: issue\nref: o/r#1\npane: w1/p1\n")
				applied, skipped := v.run(Reconciler{Tracker: openRef(t), Rex: rx.Client()})
				want := []Applied{{Applied: run.Applied{Item: "r-1", Ref: "o/r#1", From: "TODO", To: "TODO"}, Pane: "w1/p1"}}
				if !slices.EqualFunc(applied, want, func(a, b Applied) bool {
					return equalApplied(a, b) && a.Pane == b.Pane && a.Tab == b.Tab && a.Workspace == b.Workspace
				}) {
					t.Errorf("applied %+v, want %+v", applied, want)
				}
				if len(skipped) != 0 {
					t.Errorf("skipped %+v, want none", skipped)
				}
				if w := rx.Writes(); w != "" {
					t.Errorf("rex writes %q, want none", w)
				}
				if r := v.get("r-1"); r.State != note.Todo || r.Pane != "" {
					t.Errorf("r-1 %+v, want TODO with empty pane", r)
				}
			})
		}
	})
	t.Run("pane alive: kept for every status", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			kind   string
			status string
		}{
			{"working", "claude", rex.Working},
			{"idle", "claude", rex.Idle},
			{"done", "claude", rex.Done},
			{"blocked", "claude", rex.Blocked},
			{"no status", "claude", ""},
			{"shell only", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rx := rextest.New(t)
				rx.Edit(func(s *rextest.State) {
					s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1", Kind: tc.kind, Status: tc.status})
				})
				v := newVault(t)
				v.add("r-1", "state: TODO\nkind: issue\nref: o/r#1\npane: w1/p1\n")
				before := v.all()
				applied, skipped := v.run(Reconciler{Tracker: openRef(t), Rex: rx.Client()})
				if tc.status == rex.Blocked {
					// The record is kept, and says its agent waits (panes.go).
					if len(applied) != 1 || applied[0].Blocked != paneBlocked {
						t.Errorf("applied %+v, want blocked", applied)
					}
				} else if len(applied) != 0 || v.all() != before {
					t.Errorf("applied %+v, record changed", applied)
				}
				if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "w1/p1") {
					t.Errorf("skipped %+v, want reason naming w1/p1", skipped)
				}
				if w := rx.Writes(); w != "" {
					t.Errorf("rex writes %q, want none", w)
				}
				if r := v.get("r-1"); r.State != note.Todo || r.Pane != "w1/p1" {
					t.Errorf("r-1 %+v", r)
				}
			})
		}
	})
	t.Run("rex error: kept and skipped", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		rx.Edit(func(s *rextest.State) {
			s.Fail = map[string]string{"session.list_blocks": "rex daemon unreachable"}
		})
		v := newVault(t)
		v.add("r-1", "state: TODO\nkind: issue\nref: o/r#1\npane: w1/p1\n")
		before := v.all()
		applied, skipped := v.run(Reconciler{Tracker: openRef(t), Rex: rx.Client()})
		if len(applied) != 0 || v.all() != before {
			t.Errorf("applied %+v, record changed", applied)
		}
		if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "rex:") {
			t.Errorf("skipped %+v, want rex error reason", skipped)
		}
		if r := v.get("r-1"); r.State != note.Todo || r.Pane != "w1/p1" {
			t.Errorf("r-1 %+v", r)
		}
	})
	t.Run("TODO with ws is not a send pane and is left alone", func(t *testing.T) {
		t.Parallel()
		rx := rextest.New(t)
		v := newVault(t)
		v.add("r-1", "state: TODO\nkind: issue\nref: o/r#1\npane: w1/p1\nws: /ws/o/r/issue-1\n")
		before := v.all()
		applied, _ := v.run(Reconciler{Tracker: openRef(t), Rex: rx.Client()})
		if len(applied) != 0 || v.all() != before {
			t.Errorf("applied %+v, record changed", applied)
		}
		// Only whether the pane is blocked is asked (panes.go).
		if calls := rx.Calls(); !slices.Equal(calls, []string{"session.list"}) {
			t.Errorf("rex calls %q, want the agents' list alone", calls)
		}
	})
}

// A run whose next agent was started in a named environment is in the plan's Started, with the project of
// its checkout; one whose record names none proves nothing of any, and is not. One in a playpen on another
// machine is there with it, and one on the bare host there without, as it proves nothing of the machine.
func TestStarted(t *testing.T) {
	t.Parallel()
	started := func(id, environment string) run.Result {
		return run.Result{Started: true, Record: &record.Record{ID: id, AgentRun: record.AgentRun{WS: "/w/o/r/" + id, Environment: environment}}}
	}
	var p Plan
	p.wrote(started("r-7", "box"))
	p.wrote(started("r-8", ""))
	p.wrote(run.Result{Record: started("r-9", "box").Record})
	for id, environment := range map[string]string{"r-10": environment.BySandbox, "r-11": environment.None} {
		away := started(id, environment)
		away.Record.Machine = "shirka"
		p.wrote(away)
	}
	slices.SortFunc(p.started, func(a, b Started) int { return strings.Compare(a.Item, b.Item) })
	if want := []Started{{Item: "r-10", Repo: "o/r", Environment: environment.BySandbox, Machine: "shirka"},
		{Item: "r-11", Repo: "o/r", Environment: environment.None}, {Item: "r-7", Repo: "o/r", Environment: "box"}}; !slices.Equal(p.Started(), want) {
		t.Errorf("started %+v, want %+v", p.Started(), want)
	}
}
