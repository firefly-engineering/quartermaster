package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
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
		"  When this is done, update the worklog with the worklog skill: work item ^" + id + " in /v/2026-10-18.md. Record the outcome and refresh Next.\n\n" +
		"⏺ Bash(jj st | tail -2)\n" +
		"  ⎿  Parent commit (@-): kxkkuqqz 88a136f1 main\n\n" +
		reply + "\n\n" +
		"──────────────────────────────\n" +
		"❯ \n"
}

// refreshNote has an item for each case refresh tells apart.
const refreshNote = "# Worklog — 2026-10-18\n" + `
## Next

1. [ ] Rotate the token · [[#^rotate|details]]

## 🔄 o/r

### 🔄 What remains

#### 🔄 Agent queue

- 🔄 [r#1](https://github.com/o/r/issues/1): closed by a PR ^by-pr
- 🔍 [r#2](https://github.com/o/r/issues/2): closed by a commit — PR up ^by-commit
- ⬜ [r#3](https://github.com/o/r/issues/3): closed as not planned ^not-planned
- ⬜ [r#4](https://github.com/o/r/issues/4): still open ^open
- 🔍 [r#5](https://github.com/o/r/pull/5): a merged PR ^merged
- 🔍 [r#6](https://github.com/o/r/pull/6): a PR closed unmerged ^unmerged
- 🔄 [r#7](https://github.com/o/r/issues/7): its pane is gone <!-- qm pane=w1/p7 ws=/ws/7 --> ^gone
- 🔄 [r#8](https://github.com/o/r/issues/8): its agent exited <!-- qm pane=w1/p8 ws=/ws/8 --> ^exited
- 🔄 [r#9](https://github.com/o/r/issues/9): its agent works <!-- qm pane=w1/p9 ws=/ws/9 --> ^working
- ⏳ [r#10](https://github.com/o/r/issues/10): waits, pane gone — on review <!-- qm pane=w10/p1 ws=/ws/10 --> ^waits
- ⏳ [r#11](https://github.com/o/r/issues/11): waits, issue closed — on a person ^waits-closed
- ⬜ [r#12](https://github.com/o/r/issues/12): closed with no reason ^no-reason
- ⬜ [r#13](https://github.com/o/r/issues/13): gh fails ^gh-fails
- 🔄 [r#14](https://github.com/o/r/issues/14): closed, its pane gone too <!-- qm pane=w14/p1 ws=/ws/14 --> ^closed-gone
- ✅ [r#15](https://github.com/o/r/issues/15): done already, a session send <!-- qm pane=w15/p1 --> ^done
- 🔄 [r#17](https://github.com/o/r/issues/17): a session send, its agent gone <!-- qm pane=w17/p1 --> ^session
- 🔄 no ref, nothing to check ^plain
- 🔄 mentions [r#16](https://github.com/o/r/issues/16) after its text ^mention

#### ⬜ Your actions

- [x] Rotate the token ^rotate

#### ⏳ Sent to other repos

- ⏳ [infra#40](https://github.com/o/infra/issues/40): open the port → infra, **sent**, asked 10:00 <!-- qm pane=w5/p1 --> ^port
- ⏳ [infra#41](https://github.com/o/infra/issues/41): a second ask → infra, **to send** ^unsent
- 🔄 [infra#42](https://github.com/o/infra/issues/42): a third ask → infra, **acked** ^third
- ⏳ [infra#43](https://github.com/o/infra/issues/43): a fourth ask → infra, **sent** ^fourth
`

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
	// Pane w1/p7 is gone, w1/p8 holds only its shell; the panes of the items asked nothing are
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
	src := []byte(refreshNote)
	n, err := note.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	plan := Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()}.Gather(t.Context(), n)
	out, applied, skipped, err := plan.Apply(src)
	if err != nil {
		t.Fatal(err)
	}

	wantApplied := []Applied{
		{Item: "by-pr", Ref: "o/r#1", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"},
		{Item: "by-commit", Ref: "o/r#2", From: "IN_REVIEW", To: "DONE", Summary: "closed by https://github.com/o/r/commit/abc1234"},
		{Item: "not-planned", Ref: "o/r#3", From: "TODO", To: "DROPPED", Summary: "closed as not planned: https://github.com/o/r/issues/0"},
		{Item: "merged", Ref: "o/r#5", From: "IN_REVIEW", To: "DONE", Summary: "merged https://github.com/o/r/pull/5"},
		{Item: "gone", Ref: "o/r#7", From: "IN_PROGRESS", To: "WAITING", Summary: "worker exited: pane w1/p7 is gone"},
		{Item: "exited", Ref: "o/r#8", From: "IN_PROGRESS", To: "WAITING", Summary: "worker exited: no agent in pane w1/p8"},
		{Item: "waits-closed", Ref: "o/r#11", From: "WAITING", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"},
		{Item: "closed-gone", Ref: "o/r#14", From: "IN_PROGRESS", To: "DONE", Summary: "closed as completed: https://github.com/o/r/issues/0"},
		{Item: "port", Ref: "o/infra#40", From: "WAITING", To: "WAITING", Status: "acked",
			Links: []string{"https://github.com/o/infra/pull/77", "https://github.com/o/infra/actions/runs/9"}},
		{Item: "third", Ref: "o/infra#42", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31", Status: "done"},
		{Item: "fourth", Ref: "o/infra#43", From: "WAITING", To: "DONE", Summary: "closed by https://github.com/o/r/commit/abc1234", Status: "done"},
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
			t.Errorf("^%s skipped %q, want %q", id, got[id], want)
		}
	}
	for id := range got {
		if _, ok := wantSkipped[id]; !ok {
			t.Errorf("^%s skipped unexpectedly: %q", id, got[id])
		}
	}
	// A terminal item with no fresh dispatch, an item with no ref and one whose ref is not its
	// leading link ask nothing; nor does a session send's pane (no ws=): its agent leaving is
	// no worker exiting, so its item stays IN_PROGRESS.
	for _, c := range append(gh.calls, rx.Calls()...) {
		if c == "o/r#15" || c == "o/r#16" || strings.HasSuffix(c, " w15") || strings.HasSuffix(c, " w10") ||
			strings.HasSuffix(c, " w14") || strings.HasSuffix(c, " w17") {
			t.Errorf("asked %q", c)
		}
	}
	if w := rx.Writes(); w != "" {
		t.Errorf("rex written to:\n%s", w)
	}

	want := refreshNote
	for _, r := range [][2]string{
		{"- 🔄 [r#1](https://github.com/o/r/issues/1): closed by a PR ^by-pr",
			"- ✅ [r#1](https://github.com/o/r/issues/1): closed by a PR — closed by https://github.com/o/r/pull/31 ^by-pr"},
		{"- 🔍 [r#2](https://github.com/o/r/issues/2): closed by a commit — PR up ^by-commit",
			"- ✅ [r#2](https://github.com/o/r/issues/2): closed by a commit — closed by https://github.com/o/r/commit/abc1234 ^by-commit"},
		{"- ⬜ [r#3](https://github.com/o/r/issues/3): closed as not planned ^not-planned",
			"- ❌ [r#3](https://github.com/o/r/issues/3): closed as not planned — closed as not planned: https://github.com/o/r/issues/0 ^not-planned"},
		{"- 🔍 [r#5](https://github.com/o/r/pull/5): a merged PR ^merged",
			"- ✅ [r#5](https://github.com/o/r/pull/5): a merged PR — merged https://github.com/o/r/pull/5 ^merged"},
		{"- 🔄 [r#7](https://github.com/o/r/issues/7): its pane is gone <!-- qm pane=w1/p7 ws=/ws/7 --> ^gone",
			"- ⏳ [r#7](https://github.com/o/r/issues/7): its pane is gone — worker exited: pane w1/p7 is gone <!-- qm pane=w1/p7 ws=/ws/7 --> ^gone"},
		{"- 🔄 [r#8](https://github.com/o/r/issues/8): its agent exited <!-- qm pane=w1/p8 ws=/ws/8 --> ^exited",
			"- ⏳ [r#8](https://github.com/o/r/issues/8): its agent exited — worker exited: no agent in pane w1/p8 <!-- qm pane=w1/p8 ws=/ws/8 --> ^exited"},
		{"- ⏳ [r#11](https://github.com/o/r/issues/11): waits, issue closed — on a person ^waits-closed",
			"- ✅ [r#11](https://github.com/o/r/issues/11): waits, issue closed — closed by https://github.com/o/r/pull/31 ^waits-closed"},
		{"- 🔄 [r#14](https://github.com/o/r/issues/14): closed, its pane gone too <!-- qm pane=w14/p1 ws=/ws/14 --> ^closed-gone",
			"- ✅ [r#14](https://github.com/o/r/issues/14): closed, its pane gone too — closed as completed: https://github.com/o/r/issues/0 <!-- qm pane=w14/p1 ws=/ws/14 --> ^closed-gone"},
		{"→ infra, **sent**, asked 10:00 <!-- qm pane=w5/p1 --> ^port",
			"→ infra, **acked**, asked 10:00, https://github.com/o/infra/pull/77, https://github.com/o/infra/actions/runs/9 <!-- qm pane=w5/p1 --> ^port"},
		{"- 🔄 [infra#42](https://github.com/o/infra/issues/42): a third ask → infra, **acked** ^third",
			"- ✅ [infra#42](https://github.com/o/infra/issues/42): a third ask → infra, **done** — closed by https://github.com/o/r/pull/31 ^third"},
		{"- ⏳ [infra#43](https://github.com/o/infra/issues/43): a fourth ask → infra, **sent** ^fourth",
			"- ✅ [infra#43](https://github.com/o/infra/issues/43): a fourth ask → infra, **done** — closed by https://github.com/o/r/commit/abc1234 ^fourth"},
	} {
		if strings.Count(want, r[0]) != 1 {
			t.Fatalf("no one %q in the note", r[0])
		}
		want = strings.Replace(want, r[0], r[1], 1)
	}
	if string(out) != want {
		t.Errorf("note:\n%s\nwant:\n%s", out, want)
	}
}

func equalApplied(a, b Applied) bool {
	return a.Item == b.Item && a.Ref == b.Ref && a.From == b.From && a.To == b.To && a.Summary == b.Summary &&
		a.Status == b.Status && slices.Equal(a.Links, b.Links)
}

// TestApplyChangedSinceRead skips an item whose state changed between the read the evidence
// was gathered on and the write.
func TestApplyChangedSinceRead(t *testing.T) {
	t.Parallel()
	const before = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- 🔄 [r#1](https://github.com/o/r/issues/1): fix it ^fix\n"
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)}}}
	n, err := note.Parse([]byte(before))
	if err != nil {
		t.Fatal(err)
	}
	rx := rextest.New(t)
	plan := Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()}.Gather(t.Context(), n)
	if calls := rx.Calls(); len(calls) != 0 {
		t.Errorf("rex asked %q", calls)
	}
	now := strings.Replace(before, "🔄 [r#1]", "⏳ [r#1]", 1)
	out, applied, skipped, err := plan.Apply([]byte(now))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != now || len(applied) != 0 {
		t.Errorf("applied %+v:\n%s", applied, out)
	}
	if len(skipped) != 1 || skipped[0].Reason != "it moved from IN_PROGRESS to WAITING since refresh read it" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestApplyRefChanged skips an item whose leading ref was edited after the read.
func TestApplyRefChanged(t *testing.T) {
	t.Parallel()
	const before = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- 🔄 [r#1](https://github.com/o/r/issues/1): fix it ^fix\n"
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", byPR)}}}
	n, err := note.Parse([]byte(before))
	if err != nil {
		t.Fatal(err)
	}
	rx := rextest.New(t)
	plan := Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()}.Gather(t.Context(), n)
	if calls := rx.Calls(); len(calls) != 0 {
		t.Errorf("rex asked %q", calls)
	}
	now := strings.Replace(before, "[r#1](https://github.com/o/r/issues/1)", "[r#2](https://github.com/o/r/issues/2)", 1)
	out, applied, skipped, err := plan.Apply([]byte(now))
	if err != nil || string(out) != now || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v", applied, err)
	}
	if len(skipped) != 1 || skipped[0].Reason != "its ref changed from o/r#1 since refresh read it" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestApplyMarkerChanged keeps a re-dispatched item's new pane: the closed tab was the old one's.
func TestApplyMarkerChanged(t *testing.T) {
	t.Parallel()
	const before = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- ✅ [r#1](https://github.com/o/r/issues/1): fix it <!-- qm pane=w1/p1 ws=/ws/o/r/issue-1 --> ^fix\n"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) { s.Pane(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"}) })
	n, err := note.Parse([]byte(before))
	if err != nil {
		t.Fatal(err)
	}
	plan := Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()}.Gather(t.Context(), n)
	if w := rx.Writes(); w != "close w1/t1\n" {
		t.Errorf("rex writes %q, want the tab closed", w)
	}
	now := strings.Replace(before, "pane=w1/p1", "pane=w1/p2", 1)
	out, applied, skipped, err := plan.Apply([]byte(now))
	if err != nil || string(out) != now || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v:\n%s", applied, err, out)
	}
	if len(skipped) != 1 || skipped[0].Reason != "its marker no longer records pane w1/p1" {
		t.Errorf("skipped %+v", skipped)
	}
}

// TestNoRunners reports a missing gh or rex per item, and changes nothing.
func TestNoRunners(t *testing.T) {
	t.Parallel()
	const src = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- 🔄 [r#1](https://github.com/o/r/issues/1): fix it <!-- qm pane=w1/p1 ws=/ws --> ^fix\n"
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, applied, skipped, err := Reconciler{Tracker: tracker.NewGitHub(Command("gh", "", nil)), Rex: rex.New("", nil)}.
		Gather(t.Context(), n).Apply([]byte(src))
	if err != nil || string(out) != src || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v", applied, err)
	}
	if want := "gh: gh not found on PATH; rex: rex not found on PATH"; len(skipped) != 1 || skipped[0].Reason != want {
		t.Errorf("skipped %+v, want %q", skipped, want)
	}
}

func TestReplyLinks(t *testing.T) {
	t.Parallel()
	text := "noise https://github.com/o/r/pull/1\n" +
		"> " + send.Closing(send.Item("port"), "/v/n.md") + "\n" +
		"Done: [PR](https://github.com/o/infra/pull/7), https://github.com/o/infra/pull/7.\n" +
		"not GitHub: https://example.com/o/r/pull/8 and `https://github.com/o/infra/issues/9`\n"
	got, ok := replyLinks(text, "port")
	want := []string{"https://github.com/o/infra/pull/7", "https://github.com/o/infra/issues/9"}
	if !ok || !slices.Equal(got, want) {
		t.Errorf("links %v %v, want %v", got, ok, want)
	}
	if _, ok := replyLinks("no prompt here https://github.com/o/r/pull/1", "port"); ok {
		t.Error("a reply with no prompt for ^port")
	}
}

// TestReplyLinksTwoPrompts gives each of the prompts sent to one pane only the links from its
// own reply: a reply ends at the next prompt's closing line, for a work item or a ref, not at
// a mention of an item in reply prose.
func TestReplyLinksTwoPrompts(t *testing.T) {
	t.Parallel()
	text := "> " + send.Closing(send.Item("port"), "/v/n.md") + "\n" +
		"Done, unlike work item ^dns: https://github.com/o/infra/pull/7\n" +
		"Recorded work item ^port in the worklog.\n" +
		"> " + send.Closing(send.Item("dns"), "/v/n.md") + "\n" +
		"Done: https://github.com/o/infra/pull/8\n" +
		"> " + send.Closing("o/infra#3", "/v/n.md") + "\n" +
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
	text := "> " + send.Closing(send.Item("port"), "/v/n.md") + "\n" +
		"Done: https://github.com/o/infra/pull/7\n" +
		"> Fix https://github.com/o/infra/issues/5\n" +
		"> " + send.Closing(send.Item("dns"), "/v/n.md") + "\n"
	want := []string{"https://github.com/o/infra/pull/7", "https://github.com/o/infra/issues/5"}
	if got, ok := replyLinks(text, "port"); !ok || !slices.Equal(got, want) {
		t.Errorf("links %v %v, want %v", got, ok, want)
	}
}

func TestCommand(t *testing.T) {
	t.Parallel()
	sh := "/bin/sh"
	out, err := Command("sh", sh, nil)(t.Context(), "-c", "echo out")
	if err != nil || string(out) != "out\n" {
		t.Fatalf("out %q, err %v", out, err)
	}
	const script = `echo '{"error":{"code":"pane_not_found"}}' >&2; exit 1`
	_, err = Command("sh", sh, nil)(t.Context(), "-c", script)
	var exit *ExitError
	if !errors.As(err, &exit) || string(exit.Stderr) != "{\"error\":{\"code\":\"pane_not_found\"}}\n" {
		t.Fatalf("err %v", err)
	}
	if err.Error() != "sh -c "+script+`: {"error":{"code":"pane_not_found"}}` {
		t.Errorf("message %q", err)
	}
}

// TestReplyRoutes reads a reply from the pane the send recorded in the item's marker, whatever
// workspace its prompt or arrow names, and reads none for an item that records no pane.
func TestReplyRoutes(t *testing.T) {
	t.Parallel()
	const src = "# Worklog — 2026-10-18\n\n## ⏳ o/r\n\n### ⏳ What remains\n\n#### ⏳ Sent to other repos\n\n" +
		"##### ⏳ open the port → other, **sent**\n\n" +
		"Body. [▶ send to infra](obsidian://shell-commands/?vault=w&execute=abc&_date=2026-10-18&_item=port) <!-- qm pane=w5/p2 --> ^port\n\n" +
		"> [!prompt]- Prompt sent to infra\n> ```herdr-prompt id=port to=infra\n> open the port\n> ```\n\n" +
		"- ⏳ rotate the key → infra, **acked**, https://github.com/o/infra/pull/1 <!-- qm pane=w9/p2 ws=/ws --> ^key\n" +
		"- ⏳ sent before panes were recorded → infra, **sent** ^old\n"
	read := func(id, links string) string { return paneText(id, "do the thing", "⏺ "+links) }
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Done})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w5", Tab: "w5/t2", Pane: "w5/p2", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w9", Tab: "w9/t2", Pane: "w9/p2", Status: rex.Idle})
		s.Block("w5/p2").Screen = read("port", "PR: https://github.com/o/infra/pull/5")
		s.Block("w9/p2").Screen = read("key", "https://github.com/o/infra/pull/1 and https://github.com/o/infra/pull/2")
	})
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, applied, skipped, err := Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()}.Gather(t.Context(), n).Apply([]byte(src))
	if err != nil || len(applied) != 2 {
		t.Fatalf("applied %+v skipped %+v err %v", applied, skipped, err)
	}
	if want := []Skipped{{Item: "old", Reason: "no pane recorded to read a reply from"}}; !slices.Equal(skipped, want) {
		t.Errorf("skipped %+v, want %+v", skipped, want)
	}
	want := strings.NewReplacer(
		"##### ⏳ open the port → other, **sent**\n", "##### ⏳ open the port → other, **acked**, https://github.com/o/infra/pull/5\n",
		"**acked**, https://github.com/o/infra/pull/1 <!-- qm pane=w9/p2 ws=/ws --> ^key",
		"**acked**, https://github.com/o/infra/pull/1, https://github.com/o/infra/pull/2 <!-- qm pane=w9/p2 ws=/ws --> ^key",
	).Replace(src)
	if string(out) != want {
		t.Errorf("note:\n%s\nwant:\n%s", out, want)
	}
}

// TestReplyReadFails reports a screen capture that exits non-zero as why the item stays sent.
func TestReplyReadFails(t *testing.T) {
	t.Parallel()
	const src = "# Worklog — 2026-10-18\n\n## ⏳ o/r\n\n### ⏳ What remains\n\n#### ⏳ Sent to other repos\n\n" +
		"- ⏳ rotate the key → infra, **sent** <!-- qm pane=w9/p2 ws=/ws --> ^key\n"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w9", Tab: "w9/t2", Pane: "w9/p2", Status: rex.Idle})
		s.Fail = map[string]string{"capture": "Error: block gone (status=404 code=not_found)"}
	})
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, applied, skipped, err := Reconciler{Tracker: tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run), Rex: rx.Client()}.Gather(t.Context(), n).Apply([]byte(src))
	if err != nil || string(out) != src || len(applied) != 0 {
		t.Fatalf("applied %+v, err %v", applied, err)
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
	const src = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
		"- 🔄 [r#1](https://github.com/o/r/issues/1): closed ^done\n" +
		"- 🔄 [r#2](https://github.com/o/r/issues/2): gone ^gone\n" +
		"- 🔄 [r#3](https://github.com/o/r/pull/3): merged ^merged\n"
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tr := trackertest.New(t)
	tr.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, State: tracker.Closed, Reason: tracker.Completed,
		ClosedBy: "https://github.com/o/r/pull/31"})
	tr.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 3}, State: tracker.Merged, PullRequest: true,
		URL: "https://github.com/o/r/pull/3"})
	_, applied, skipped, err := Reconciler{Tracker: tr, Rex: rextest.New(t).Client()}.Gather(t.Context(), n).Apply([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []Applied{
		{Item: "done", Ref: "o/r#1", From: "IN_PROGRESS", To: "DONE", Summary: "closed by https://github.com/o/r/pull/31"},
		{Item: "merged", Ref: "o/r#3", From: "IN_PROGRESS", To: "DONE", Summary: "merged https://github.com/o/r/pull/3"},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || skipped[0].Reason != "o/r#2: not found" {
		t.Errorf("skipped %+v", skipped)
	}
}

// linearNote is a note with one work item per Linear ref, ids lin1... in the order of titles.
const linearNote = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
	"- 🔄 [ENG-1](https://linear.app/acme/issue/ENG-1): shipped ^lin1\n" +
	"- 🔄 [ENG-2](https://linear.app/acme/issue/ENG-2): canceled ^lin2\n" +
	"- 🔄 [ENG-3](https://linear.app/acme/issue/ENG-3): started ^lin3\n" +
	"- 🔄 [ENG-4](https://linear.app/acme/issue/ENG-4): gone ^lin4\n" +
	"- 🔄 [r#9](https://github.com/o/r/issues/9): github ^gh9\n"

// TestGatherReconcilesLinearRefs routes a Linear ref to the Linear tracker and a GitHub ref to
// GitHub: completed is DONE, canceled DROPPED, each naming the Linear state; others prove nothing.
func TestGatherReconcilesLinearRefs(t *testing.T) {
	t.Parallel()
	n, err := note.Parse([]byte(linearNote))
	if err != nil {
		t.Fatal(err)
	}
	lref := func(k int) tracker.Ref { return tracker.Ref{Workspace: "acme", Team: "ENG", N: k} }
	gh, lin := trackertest.New(t), trackertest.New(t)
	gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, State: tracker.Closed, Reason: tracker.NotPlanned, URL: "https://github.com/o/r/issues/9"})
	lin.Add(tracker.Issue{Ref: lref(1), State: tracker.Closed, Reason: tracker.Completed, URL: "https://linear.app/acme/issue/ENG-1"})
	lin.Add(tracker.Issue{Ref: lref(2), State: tracker.Closed, Reason: tracker.NotPlanned, URL: "https://linear.app/acme/issue/ENG-2"})
	lin.Add(tracker.Issue{Ref: lref(3)})
	rec := Reconciler{Tracker: tracker.Router{GitHub: gh, Linear: lin}, Rex: rextest.New(t).Client()}
	_, applied, skipped, err := rec.Gather(t.Context(), n).Apply([]byte(linearNote))
	if err != nil {
		t.Fatal(err)
	}
	want := []Applied{
		{Item: "lin1", Ref: "acme/ENG-1", From: "IN_PROGRESS", To: "DONE", Summary: "Linear state completed: https://linear.app/acme/issue/ENG-1"},
		{Item: "lin2", Ref: "acme/ENG-2", From: "IN_PROGRESS", To: "DROPPED", Summary: "Linear state canceled: https://linear.app/acme/issue/ENG-2"},
		{Item: "gh9", Ref: "o/r#9", From: "IN_PROGRESS", To: "DROPPED", Summary: "closed as not planned: https://github.com/o/r/issues/9"},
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

// TestGatherSkipsLinearFailures leaves a Linear item alone, with why, when its workspace has no
// key or the API fails, and still reconciles the GitHub item beside it.
func TestGatherSkipsLinearFailures(t *testing.T) {
	t.Parallel()
	n, err := note.Parse([]byte(linearNote))
	if err != nil {
		t.Fatal(err)
	}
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
			gh := trackertest.New(t)
			gh.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 9}, State: tracker.Closed, Reason: tracker.Completed, ClosedBy: "https://github.com/o/r/pull/9"})
			lin := tracker.NewLinear(api.Client(), api.URL, keys)
			rec := Reconciler{Tracker: tracker.Router{GitHub: gh, Linear: lin}, Rex: rextest.New(t).Client()}
			_, applied, skipped, err := rec.Gather(t.Context(), n).Apply([]byte(linearNote))
			if err != nil {
				t.Fatal(err)
			}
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
	n, err := note.Parse([]byte(linearNote))
	if err != nil {
		t.Fatal(err)
	}
	rec := Reconciler{Tracker: tracker.Router{GitHub: trackertest.New(t)}, Rex: rextest.New(t).Client()}
	_, _, skipped, err := rec.Gather(t.Context(), n).Apply([]byte(linearNote))
	if err != nil || len(skipped) == 0 || !strings.Contains(skipped[0].Reason, "linear: not available") {
		t.Errorf("skipped %+v, err %v", skipped, err)
	}
}

// TestInReviewClosesIdleTab closes the tab of an IN_REVIEW item's idle worker and drops its pane,
// keeping ws= (so the checkout stays, and a later DONE removes it as before); a working worker is left alone.
func TestInReviewClosesIdleTab(t *testing.T) {
	t.Parallel()
	const head = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n"
	const ws = "/ws/o/r/issue-"
	line := func(icon string, n int, marker string) string {
		return fmt.Sprintf("- %s [r#%d](https://github.com/o/r/issues/%d): fix it <!-- qm %s --> ^i%d\n", icon, n, n, marker, n)
	}
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Working})
	})
	src := head + line("🔍", 1, "pane=w1/p1 ws="+ws+"1") + line("🔍", 2, "pane=w2/p1 ws="+ws+"2")
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("OPEN", "", "")}, "o/r#2": {out: issue("OPEN", "", "")}}}
	plan := Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()}.Gather(t.Context(), n)
	if w := rx.Writes(); w != "close w1/t1\n" {
		t.Errorf("rex writes %q, want only the idle worker's tab closed", w)
	}
	out, applied, _, err := plan.Apply([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 1 || applied[0].Item != "i1" || applied[0].To != "IN_REVIEW" || applied[0].Pane != "w1/p1" || applied[0].Tab != "w1/t1" {
		t.Errorf("applied %+v", applied)
	}
	want := head + line("🔍", 1, "ws="+ws+"1") + line("🔍", 2, "pane=w2/p1 ws="+ws+"2")
	if string(out) != want {
		t.Errorf("note:\n%s\nwant:\n%s", out, want)
	}
}

// TestInProgressStalledWorker moves an IN_PROGRESS item to WAITING `stalled:` when its fresh
// worker is idle or done and still bears its dispatch name. A working worker, a renamed one and
// a session's agent (no ws=) leave the item alone.
func TestInProgressStalledWorker(t *testing.T) {
	t.Parallel()
	const head = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n"
	const ws = "/ws/o/r/issue-"
	line := func(n int, marker string) string {
		return fmt.Sprintf("- 🔄 [r#%d](https://github.com/o/r/issues/%d): fix it <!-- qm %s --> ^i%d\n", n, n, marker, n)
	}
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-2", Workspace: "w2", Tab: "w2/t1", Pane: "w2/p1", Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "mine", Workspace: "w3", Tab: "w3/t1", Pane: "w3/p1", Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-4", Workspace: "w4", Tab: "w4/t1", Pane: "w4/p1", Status: rex.Done})
		s.Agent(rex.Agent{Kind: "claude", Name: "r-5", Workspace: "w5", Tab: "w5/t1", Pane: "w5/p1", Status: rex.Idle})
	})
	src := head + line(1, "pane=w1/p1 ws="+ws+"1") + line(2, "pane=w2/p1 ws="+ws+"2") +
		line(3, "pane=w3/p1 ws="+ws+"3") + line(4, "pane=w4/p1 ws="+ws+"4") + line(5, "pane=w5/p1")
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	replies := map[string]reply{}
	for i := 1; i <= 5; i++ {
		replies[fmt.Sprintf("o/r#%d", i)] = reply{out: issue("OPEN", "", "")}
	}
	gh := &fake{t: t, keyOf: ghKey(t), replies: replies}
	plan := Reconciler{Tracker: tracker.NewGitHub(gh.run), Rex: rx.Client()}.Gather(t.Context(), n)
	if w := rx.Writes(); w != "" {
		t.Errorf("rex writes %q, want none", w)
	}
	_, applied, _, err := plan.Apply([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []Applied{
		{Item: "i1", Ref: "o/r#1", From: "IN_PROGRESS", To: "WAITING", Summary: "stalled: worker idle in pane w1/p1"},
		{Item: "i4", Ref: "o/r#4", From: "IN_PROGRESS", To: "WAITING", Summary: "stalled: worker idle in pane w4/p1"},
	}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied:\n%+v\nwant:\n%+v", applied, want)
	}
}
