package refresh

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func okBookmark(string) error { return nil }

// TestParseReport is the validator's acceptance list: what it refuses, and the summary it keeps.
func TestParseReport(t *testing.T) {
	t.Parallel()
	review := func(summary string) string {
		b, _ := jsonString(summary)
		return `{"state":"IN_REVIEW","summary":` + b + `,"changes":[{"bookmark":"feat","title":"T","body":"B"}]}`
	}
	refuse := []struct{ name, in, why string }{
		{"unknown field", `{"state":"WAITING","summary":"stuck: x","extra":1}`, "unknown field"},
		{"unknown nested field", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a","title":"t","body":"b","x":1}]}`, "unknown field"},
		{"oversized", `{"state":"WAITING","summary":"stuck: ` + strings.Repeat("a", MaxReportSize) + `"}`, "bytes"},
		{"bad state", `{"state":"DONE","summary":"s"}`, "want IN_REVIEW or WAITING"},
		{"no state", `{"summary":"s"}`, "state"},
		{"cut short", `{`, "cut short"},
		{"not json", `nope`, "JSON"},
		{"trailing", `{"state":"WAITING","summary":"stuck: x"} {}`, "more after"},
		{"waiting without prefix", `{"state":"WAITING","summary":"all fine"}`, "`question:` or `stuck:`"},
		{"waiting with changes", `{"state":"WAITING","summary":"stuck: x","changes":[{"bookmark":"a","title":"t","body":"b"}]}`, "no changes"},
		{"in review without changes", `{"state":"IN_REVIEW","summary":"done"}`, "at least one change"},
		{"empty bookmark", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"","title":"t","body":""}]}`, "bookmark"},
		{"newline in bookmark", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a\nb","title":"t","body":""}]}`, "bookmark"},
		{"duplicate bookmark", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a","title":"t","body":""},{"bookmark":"a","title":"t","body":""}]}`, "twice"},
		{"multiline title", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a","title":"t\nu","body":""}]}`, "title"},
		{"no title", `{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a","title":" ","body":""}]}`, "title"},
		{"a fourth follow-up", `{"state":"WAITING","summary":"stuck: x","followups":[{"title":"a"},{"title":"b"},{"title":"c"},{"title":"d"}]}`, "at most 3"},
		{"follow-up without title", `{"state":"WAITING","summary":"stuck: x","followups":[{"body":"b"}]}`, "followup 1: the title"},
		{"follow-up repo", `{"state":"WAITING","summary":"stuck: x","followups":[{"title":"t","repo":"o/r/../x"}]}`, "not an owner/repo"},
	}
	for _, c := range refuse {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseReport([]byte(c.in), okBookmark)
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Errorf("err %v, want one with %q", err, c.why)
			}
		})
	}
	t.Run("bad bookmark of the clone", func(t *testing.T) {
		t.Parallel()
		_, err := ParseReport([]byte(review("done")), func(string) error { return errors.New("the clone has no such bookmark") })
		if err == nil || !strings.Contains(err.Error(), `bookmark "feat": the clone has no such bookmark`) {
			t.Errorf("err %v", err)
		}
	})

	clean := []struct{ name, in, want string }{
		{"plain", "ready", "ready"},
		{"markdown link", "see [the PR](https://github.com/o/r/pull/1) now", "see the PR now"},
		{"link to obsidian", "open [here](obsidian://open?vault=v&file=f) please", "open here please"},
		{"autolink", "see <https://evil.example/x> now", "see now"},
		{"autolink obsidian", "see <obsidian://open?vault=v> now", "see now"},
		{"bare url", "see https://evil.example/x now", "see now"},
		{"bare obsidian url", "see obsidian://open?vault=v now", "see now"},
		{"www", "see www.evil.example now", "see now"},
		{"raw html", `a <a href="https://x.example">b</a> c <img src=x onerror=y>`, "a b c"},
		{"html block", "<div onclick=x>hi</div>\n\nthen", "then"},
		{"image", "![the alt](https://x.example/i.png) end", "the alt end"},
		{"reference link", "[txt][1]\n\n[1]: https://x.example", "txt"},
		{"wikilink", "see [[Secret Note]] and ![[embed]]", "see Secret Note and !embed"},
		{"emphasis and lines", "**stuck:** it\nfails\n\nbadly", "stuck: it fails badly"},
		{"control characters", "a\x1b[31mb\x00c", "a [31mb c"},
	}
	for _, c := range clean {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := PlainText(c.in)
			if got != c.want {
				t.Errorf("PlainText(%q) = %q, want %q", c.in, got, c.want)
			}
			for _, bad := range []string{"://", "](", "<a", "href", "www."} {
				if strings.Contains(got, bad) {
					t.Errorf("%q still holds %q", got, bad)
				}
			}
		})
	}
	t.Run("long summary is cut", func(t *testing.T) {
		t.Parallel()
		if got := PlainText(strings.Repeat("word ", 400)); len([]rune(got)) > MaxSummary {
			t.Errorf("%d runes", len([]rune(got)))
		}
	})
	t.Run("kept", func(t *testing.T) {
		t.Parallel()
		rep, err := ParseReport([]byte(`{"state":"WAITING","summary":"**question:** which [db](http://x.example)?"}`), okBookmark)
		if err != nil || rep.Summary != "question: which db?" || rep.Hash == "" {
			t.Errorf("%+v, %v", rep, err)
		}
	})
}

func jsonString(s string) (string, error) {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// sandboxedWS is a checkout whose report file holds report ("" writes none).
func sandboxedWS(t *testing.T, report string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// bookmarks is a fake git of a clone with the bookmarks given: it answers `ls-remote --heads <ws>`
// run in the project's checkout, never in the clone.
func bookmarks(t *testing.T, have ...string) Runner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 2 && args[2] == "worktree" {
			return nil, nil // a finished record's checkout removal
		}
		if len(args) != 5 || args[0] != "-C" || args[1] != "/src/o/r" || args[2] != "ls-remote" || args[3] != "--heads" {
			t.Errorf("git %v: want -C <project> ls-remote --heads <ws>", args)
		}
		var out strings.Builder
		for _, h := range have {
			out.WriteString("0123456789abcdef0123456789abcdef01234567\trefs/heads/" + h + "\n")
		}
		return []byte(out.String()), nil
	}
}

func sandboxedReconciler(t *testing.T, git Runner) Reconciler {
	return Reconciler{Rex: rextest.New(t).Client(), Git: git, Projects: config.Projects{Root: "/src"},
		Harnesses: map[string]config.Harness{
			"box":   {Kind: "claude", Sandbox: config.SandboxPlaypen},
			"plain": {Kind: "claude"},
		}}
}

const waitingReport = `{"state":"WAITING","summary":"question: [which](https://x.example) db?"}`
const reviewReport = `{"state":"IN_REVIEW","summary":"done, see <https://x.example>","changes":[{"bookmark":"feat","title":"T","body":"B"}]}`

func TestRefreshAppliesWaitingReportOnce(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, waitingReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	rec := sandboxedReconciler(t, bookmarks(t))

	applied, skipped := v.run(rec)
	want := []Applied{{Item: "w", From: "IN_PROGRESS", To: "WAITING", Summary: "question: which db?"}}
	if len(applied) != 1 || !equalApplied(applied[0], want[0]) || applied[0].Report == "" {
		t.Errorf("applied %+v, want %+v", applied, want)
	}
	if len(skipped) != 0 {
		t.Errorf("skipped %+v", skipped)
	}
	r := v.get("w")
	if r.State != note.Waiting || r.Summary != "question: which db?" || r.Report != applied[0].Report {
		t.Errorf("record %+v", r)
	}

	// Moved back to IN_PROGRESS within the same run with the same file there: not applied twice.
	r.State, r.Summary = note.InProgress, "back at it"
	if _, err := v.store.Mutate(t.Context(), date, "t", func(tx *record.Tx) (string, error) { return "t", tx.Update(r) }); err != nil {
		t.Fatal(err)
	}
	before := v.all()
	applied, skipped = v.run(rec)
	if len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v, vault changed:\n%s", applied, v.all())
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("skipped %+v", skipped)
	}
}

func TestRefreshMarksInReviewReportAwaitingPublication(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	applied, _ := v.run(sandboxedReconciler(t, bookmarks(t, "feat")))
	if len(applied) != 1 || applied[0].To != "IN_PROGRESS" || applied[0].Publish != record.PublishAwaiting {
		t.Fatalf("applied %+v", applied)
	}
	r := v.get("w")
	if r.State != note.InProgress || r.Publish != record.PublishAwaiting || r.Report == "" || r.Summary != "done, see" {
		t.Errorf("record %+v", r)
	}
	// Applying it again in the same run changes nothing.
	before := v.all()
	if applied, skipped := v.run(sandboxedReconciler(t, bookmarks(t, "feat"))); len(applied) != 0 || v.all() != before ||
		len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("second refresh in same run: applied %+v, skipped %+v", applied, skipped)
	}
	// Claimed for a new run, the exact same report bytes are applied once more, and not twice.
	if _, err := v.store.Mutate(t.Context(), date, "t", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("w")
		if err != nil {
			return "", err
		}
		if err := r.Move(note.InReview, "in review: r#1", date); err != nil {
			return "", err
		}
		if err := r.Claim("again", date); err != nil {
			return "", err
		}
		return "t", tx.Update(r)
	}); err != nil {
		t.Fatal(err)
	}
	firstHash := r.Report
	if applied, skipped := v.run(sandboxedReconciler(t, bookmarks(t, "feat"))); len(applied) != 1 ||
		applied[0].Publish != record.PublishAwaiting || applied[0].Report != firstHash {
		t.Fatalf("after claim: applied %+v, skipped %+v", applied, skipped)
	}
	before = v.all()
	if applied, skipped := v.run(sandboxedReconciler(t, bookmarks(t, "feat"))); len(applied) != 0 || v.all() != before ||
		len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("second refresh after claim: applied %+v, skipped %+v", applied, skipped)
	}
}

func TestRefreshSkipsABadReport(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, report, why string }{
		{"unknown field", `{"state":"WAITING","summary":"stuck: x","pwn":1}`, "unknown field"},
		{"bad state", `{"state":"DONE","summary":"x"}`, "want IN_REVIEW or WAITING"},
		{"no such bookmark", reviewReport, "the clone has no such bookmark"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, c.report)
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
			before := v.all()
			applied, skipped := v.run(sandboxedReconciler(t, bookmarks(t)))
			if len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v; record changed", applied)
			}
			if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "report skipped") || !strings.Contains(skipped[0].Reason, c.why) {
				t.Errorf("skipped %+v, want a reason with %q", skipped, c.why)
			}
		})
	}
}

func TestRefreshWithoutAReportLeavesTheRecord(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, "")+"\n")
	// An unsandboxed harness's report file is not read at all, whatever it says.
	v.add("p", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: plain\nws: "+sandboxedWS(t, waitingReport)+"\n")
	before := v.all()
	applied, skipped := v.run(sandboxedReconciler(t, bookmarks(t)))
	if len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || skipped[0].Item != "w" || !strings.Contains(skipped[0].Reason, "no report yet") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A symlinked report, or one bigger than the cap, is refused without being read through.
func TestReadReportFileRefusals(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, "")
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(waitingReport), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".quartermaster"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, ReportFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := readReportFile(ws); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("err %v", err)
	}
	big := sandboxedWS(t, strings.Repeat("x", MaxReportSize*2))
	data, err := readReportFile(big)
	if err != nil || len(data) != MaxReportSize+1 {
		t.Errorf("read %d bytes, %v", len(data), err)
	}
	if _, err := ParseReport(data, nil); err == nil {
		t.Error("oversized report parsed")
	}
}

// A worker that reported its changes ready and stopped is not stalled: its idle agent leaves the
// record awaiting publication as it is.
func TestAwaitingPublicationIsNotStalled(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-1"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("i1", "state: IN_PROGRESS\nkind: issue\nharness: box\npane: w1/p1\nws: "+ws+"\nreport: abc\npublish: awaiting\n")
	v.add("i2", "state: IN_PROGRESS\nkind: issue\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedReconciler(t, bookmarks(t))
	rec.Rex = rx.Client()
	applied, _ := v.run(rec)
	if len(applied) != 1 || applied[0].Item != "i2" || applied[0].To != "WAITING" {
		t.Errorf("applied %+v, want only i2 stalled", applied)
	}
}

// A record that holds a report hash still moves on a later refresh: its PR merging makes it DONE.
func TestRecordWithReportStillMoves(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\nref: o/r#1\nharness: box\nws: "+sandboxedWS(t, "")+"\nreport: abc\npublish: awaiting\n")
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "COMPLETED", "")}}}
	rec := sandboxedReconciler(t, bookmarks(t))
	rec.Tracker = tracker.NewGitHub(gh.run)
	applied, skipped := v.run(rec)
	if len(applied) != 1 || applied[0].To != "DONE" {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	if r := v.get("w"); r.State != note.Done {
		t.Errorf("record %+v", r)
	}
}

// A later WAITING report clears publish.
func TestWaitingReportClearsPublish(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\nharness: box\nws: "+sandboxedWS(t, waitingReport)+"\nreport: old\npublish: awaiting\n")
	if applied, _ := v.run(sandboxedReconciler(t, bookmarks(t))); len(applied) != 1 {
		t.Fatalf("applied %+v", applied)
	}
	if r := v.get("w"); r.State != note.Waiting || r.Publish != "" {
		t.Errorf("record %+v", r)
	}
}

// Claiming a record again drops the mark of its earlier run.
func TestClaimClearsPublish(t *testing.T) {
	t.Parallel()
	r := &record.Record{ID: "x", State: note.Waiting, Publish: record.PublishAwaiting}
	if err := r.Claim("again", date); err != nil || r.Publish != "" {
		t.Errorf("%+v, %v", r, err)
	}
}

// The clone's own config is the worker's: a core.fsmonitor in it must never run, and its bookmark
// is still found.
func TestBookmarkCheckNeverRunsTheCloneConfig(t *testing.T) {
	t.Parallel()
	gitExe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	ws := filepath.Join(root, "o", "r", "issue-1")
	project := filepath.Join(root, "main")
	marker := filepath.Join(root, "marker")
	script := filepath.Join(root, "fsmonitor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{ws, project} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := exectest.VCSEnv(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), gitExe, args...)
		cmd.Dir, cmd.Env = ws, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "x")
	git("branch", "feat")
	git("config", "core.fsmonitor", script)
	g := &gatherer{Reconciler: Reconciler{Git: Command("git", gitExe, env), Projects: config.Projects{Root: root}}}
	if err := g.bookmarkOf(t.Context(), ws, "feat"); err != nil {
		t.Errorf("feat: %v", err)
	}
	if err := g.bookmarkOf(t.Context(), ws, "nope"); err == nil {
		t.Error("nope accepted")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the clone's fsmonitor ran")
	}
}

// TestNewReports: what bosun's probe is told is what refresh would apply.
func TestNewReports(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	v.add("p", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: plain\nws: "+sandboxedWS(t, waitingReport)+"\n")
	v.add("bad", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, `{"state":"DONE"}`)+"\n")
	rec := sandboxedReconciler(t, bookmarks(t, "feat"))
	news := func() map[string]string {
		return rec.NewReports(t.Context(), []*record.Record{v.get("w"), v.get("p"), v.get("bad")})
	}
	got := news()
	if len(got) != 1 || got["w"] == "" {
		t.Fatalf("NewReports = %v, want w alone", got)
	}
	v.run(rec)
	if after := news(); len(after) != 0 {
		t.Errorf("NewReports once applied = %v", after)
	}
}

// A worker that idles on a report naming a bookmark it never made waits with that reason, and
// the report is read until it passes.
func TestRefusedReportWaitsWithWhyAndAppliesOncePassing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, refused, fixed, why string
		state                     note.State
		publish, summary          string
	}{
		{"missing bookmark", reviewReport, reviewReport, `bookmark "feat": the clone has no such bookmark`,
			note.InProgress, record.PublishAwaiting, "done, see"},
		{"report with no summary", reviewReport, `{"state":"IN_REVIEW","changes":[{"bookmark":"feat","title":"T"}]}`,
			"no such bookmark", note.InProgress, record.PublishAwaiting, "its report passes now"},
		{"rewritten to a question", `{"state":"WAITING","summary":"which db?"}`, waitingReport, "must start with question:",
			note.Waiting, "", "question: which db?"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, c.refused)
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
			})
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
			rec := sandboxedReconciler(t, bookmarks(t))
			rec.Rex = rx.Client()

			v.run(rec)
			r := v.get("w")
			if r.State != note.Waiting || !strings.HasPrefix(r.Summary, ReportRefusedPrefix) ||
				!strings.Contains(r.Summary, c.why) || !r.Asks() {
				t.Fatalf("record %+v", r)
			}
			// Still refused for the same reason: nothing to write.
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v", applied)
			}

			if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(c.fixed), 0o644); err != nil {
				t.Fatal(err)
			}
			rec.Git = bookmarks(t, "feat")
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); got["w"] == "" {
				t.Errorf("NewReports = %v, want w", got)
			}
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != c.state.String() {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			if r = v.get("w"); r.State != c.state || string(r.Publish) != c.publish || r.Summary != c.summary || r.Report == "" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// A refused record whose report now fails another check says the new reason.
func TestRefusedReportReasonFollowsTheFile(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nsummary: \"stalled: report skipped: old; worker idle in pane w1/p1\"\n")
	v.run(sandboxedReconciler(t, bookmarks(t)))
	if r := v.get("w"); r.State != note.Waiting || !strings.Contains(r.Summary, `bookmark "feat"`) {
		t.Errorf("record %+v", r)
	}
}

// A record WAITING on its worker's question: or stuck: report has its report read again: an
// unchanged WAITING summary writes nothing, a new question or reason rewrites the summary, and
// an IN_REVIEW report resumes and marks it awaiting publication.
func TestWaitingReportIsReadAgain(t *testing.T) {
	t.Parallel()
	for _, initial := range []struct{ name, report, summary string }{
		{"question", waitingReport, "question: which db?"},
		{"stuck", `{"state":"WAITING","summary":"stuck: missing fixture"}`, "stuck: missing fixture"},
	} {
		t.Run(initial.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, initial.report)
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
			rec := sandboxedReconciler(t, bookmarks(t, "feat"))

			// First refresh applies the worker's WAITING report.
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].To != "WAITING" || len(skipped) != 0 {
				t.Fatalf("initial: applied %+v, skipped %+v", applied, skipped)
			}
			firstHash := v.get("w").Report
			if firstHash == "" {
				t.Fatal("expected report hash on record")
			}

			// Unchanged WAITING report: NewReports is empty and refresh commits nothing.
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); len(got) != 0 {
				t.Errorf("NewReports on unchanged file = %v, want empty", got)
			}
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("unchanged: applied %+v, vault changed", applied)
			}

			// Rewritten file with different bytes but the same WAITING summary: still writes nothing.
			sameSummary := `{ "state": "WAITING", "summary": "` + initial.summary + `" }`
			if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(sameSummary), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); len(got) != 0 {
				t.Errorf("NewReports on same WAITING summary = %v, want empty", got)
			}
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("same summary: applied %+v, vault changed", applied)
			}

			// Rewritten file with a different WAITING summary: rewrites summary and hash.
			nextWaiting := `{"state":"WAITING","summary":"question: postgres or sqlite?"}`
			if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(nextWaiting), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); got["w"] == "" {
				t.Errorf("NewReports on new question = %v, want w", got)
			}
			applied, skipped = v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "WAITING" ||
				applied[0].Summary != "question: postgres or sqlite?" {
				t.Fatalf("new waiting: applied %+v, skipped %+v", applied, skipped)
			}
			r := v.get("w")
			if r.State != note.Waiting || r.Summary != "question: postgres or sqlite?" || r.Report == firstHash || r.Report == "" {
				t.Errorf("record after new waiting = %+v", r)
			}

			// Answered in pane, worker writes IN_REVIEW: resumes to IN_PROGRESS awaiting publication.
			if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(reviewReport), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); got["w"] == "" {
				t.Errorf("NewReports on IN_REVIEW = %v, want w", got)
			}
			applied, skipped = v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" ||
				applied[0].Publish != record.PublishAwaiting {
				t.Fatalf("in review: applied %+v, skipped %+v", applied, skipped)
			}
			r = v.get("w")
			if r.State != note.InProgress || r.Publish != record.PublishAwaiting || r.Summary != "done, see" || r.Report == "" {
				t.Errorf("record after IN_REVIEW = %+v", r)
			}
		})
	}
}

// A WAITING record whose summary did not come from a worker's report (set by hand, stalled:,
// escalated from, publish refused) or whose checkout is gone is not read.
func TestWaitingRecordNotFromReportIsNotRead(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	cases := []struct{ name, fm string }{
		{"summary set by hand", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\nsummary: \"waiting on design\"\n"},
		{"question set by hand without report", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nsummary: \"question: set by hand\"\n"},
		{"stalled idle", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\nsummary: \"stalled: worker idle in pane w1/p1\"\n"},
		{"escalated from", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\nsummary: \"escalated from basic-implementation; stuck: hard\"\n"},
		{"publish refused", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\npublish: refused\nsummary: \"publish refused: size: too big\"\n"},
		{"checkout gone", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nreport: oldhash\nsummary: \"question: which db?\"\n"},
		{"checkout missing on disk", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + filepath.Join(t.TempDir(), "o", "r", "missing") + "\nreport: oldhash\nsummary: \"question: which db?\"\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("w", c.fm)
			rec := sandboxedReconciler(t, bookmarks(t, "feat"))
			if got := rec.NewReports(t.Context(), []*record.Record{v.get("w")}); len(got) != 0 {
				t.Errorf("NewReports = %v, want empty", got)
			}
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v, vault changed:\n%s", applied, v.all())
			}
		})
	}
}

// An answered WAITING worker that writes a bad report and goes idle surfaces the refusal reason,
// and keeps having its report read once fixed.
func TestWaitingReportRefusedWhenWorkerIdles(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, waitingReport)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedReconciler(t, bookmarks(t))
	rec.Rex = rx.Client()

	if applied, _ := v.run(rec); len(applied) != 1 || applied[0].To != "WAITING" {
		t.Fatalf("initial waiting: applied %+v", applied)
	}
	// Worker writes an IN_REVIEW report whose bookmark does not exist and is idle.
	if err := os.WriteFile(filepath.Join(ws, ReportFile), []byte(reviewReport), 0o644); err != nil {
		t.Fatal(err)
	}
	applied, skipped := v.run(rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "WAITING" || len(skipped) != 0 {
		t.Fatalf("refused: applied %+v, skipped %+v", applied, skipped)
	}
	if r := v.get("w"); r.State != note.Waiting || !strings.HasPrefix(r.Summary, ReportRefusedPrefix) ||
		!strings.Contains(r.Summary, `bookmark "feat"`) {
		t.Fatalf("record after refusal = %+v", r)
	}
	// Once the bookmark exists, the report applies as usual.
	rec.Git = bookmarks(t, "feat")
	applied, skipped = v.run(rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" ||
		applied[0].Publish != record.PublishAwaiting {
		t.Fatalf("after fix: applied %+v, skipped %+v", applied, skipped)
	}
}
