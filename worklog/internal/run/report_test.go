package run

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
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

const waitingReport = `{"state":"WAITING","summary":"question: [which](https://x.example) db?"}`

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
	d := Deps{Git: Command("git", hosttools.Program(gitExe, env)), Projects: config.Projects{Root: root}}
	if err := d.bookmarkOf(t.Context(), ws, "feat"); err != nil {
		t.Errorf("feat: %v", err)
	}
	if err := d.bookmarkOf(t.Context(), ws, "nope"); err == nil {
		t.Error("nope accepted")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the clone's fsmonitor ran")
	}
}
