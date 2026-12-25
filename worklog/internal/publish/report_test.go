package publish

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func okBookmark(string) error { return nil }

// TestParseReport is the validator's acceptance list: what it refuses, and the summary it keeps.
func TestParseReport(t *testing.T) {
	t.Parallel()
	review := func(summary string) string {
		return `{"state":"IN_REVIEW","summary":` + strconv.Quote(summary) + `,"changes":[{"bookmark":"feat","title":"T","body":"B"}]}`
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
		{"too many follow-ups", `{"state":"WAITING","summary":"stuck: x","followups":[` + strings.TrimSuffix(strings.Repeat(`{"title":"a"},`, MaxFollowups+1), ",") + `]}`, fmt.Sprintf("at most %d", MaxFollowups)},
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

// TestReportFormat checks that the example report and follow-ups shown by ReportFormat parse with
// ParseReport, and that the follow-ups cap it states is the exact limit ParseReport enforces.
func TestReportFormat(t *testing.T) {
	t.Parallel()
	got := ReportFormat()

	want := "Then write your report to `.quartermaster/report.json` as one JSON object: " +
		`{"state": "IN_REVIEW" or "WAITING", "summary": "<plain text, no links>", ` +
		`"changes": [{"bookmark": "<name>", "title": "<one line>", "body": "<markdown>"}]}. ` +
		"IN_REVIEW: the work is ready to be published, with one change per bookmark of your commits, bottom of the stack first. " +
		"Create each bookmark you name on its commit before you write the report: a report naming a bookmark that does not exist is refused. " +
		"WAITING: you cannot go on, and the summary starts with `question:` or `stuck:`, with no changes. " +
		`Either report may add "followups": [{"title": "<one line>", "body": "<markdown>", "repo": "<owner/repo, optional>"}], ` +
		fmt.Sprintf("at most %d, filed for you as issues: each is something you found beside the ticket that deserves its own issue, never a part of the ticket left undone.", MaxFollowups)
	if got != want {
		t.Errorf("ReportFormat() =\n%s\nwant:\n%s", got, want)
	}

	// Extract the example JSON object from the generated text.
	_, afterObj, ok := strings.Cut(got, "as one JSON object: ")
	if !ok {
		t.Fatalf("missing object lead in %q", got)
	}
	obj, rest, ok := strings.Cut(afterObj, ". ")
	if !ok {
		t.Fatalf("missing object end in %q", afterObj)
	}

	// Extract the follow-ups field example and its stated limit.
	_, afterFU, ok := strings.Cut(rest, "Either report may add ")
	if !ok {
		t.Fatalf("missing followups lead in %q", rest)
	}
	fuField, afterCap, ok := strings.Cut(afterFU, ", at most ")
	if !ok {
		t.Fatalf("missing followups cap in %q", afterFU)
	}
	capStr, _, ok := strings.Cut(afterCap, ",")
	if !ok {
		t.Fatalf("missing cap end in %q", afterCap)
	}
	limit, err := strconv.Atoi(capStr)
	if err != nil {
		t.Fatalf("non-numeric cap %q: %v", capStr, err)
	}

	// Extract the two state choices from the object's `"A" or "B"`.
	inReview, waiting := splitOr(t, obj)
	choices := inReview + " or " + waiting

	// Parse the IN_REVIEW example (with the optional followups field, both with and without repo).
	withFU := strings.TrimSuffix(obj, "}") + ", " + fuField + "}"
	inReviewJSON := strings.Replace(withFU, choices, inReview, 1)
	for _, repo := range []string{"o/r", ""} {
		raw := strings.Replace(inReviewJSON, "<owner/repo, optional>", repo, 1)
		rep, err := ParseReport([]byte(raw), okBookmark)
		if err != nil {
			t.Fatalf("ParseReport(%s) = %v", raw, err)
		}
		if rep.State != ReportInReview || len(rep.Changes) != 1 || len(rep.Followups) != 1 || rep.Followups[0].Repo != repo {
			t.Errorf("parsed %+v from %s", rep, raw)
		}
	}

	// Parse the WAITING example with each prefix stated in the generated text, and no changes.
	_, afterStarts, ok := strings.Cut(rest, "starts with ")
	if !ok {
		t.Fatalf("missing waiting prefixes in %q", rest)
	}
	prefixClause, _, ok := strings.Cut(afterStarts, ", with no changes.")
	if !ok {
		t.Fatalf("missing waiting clause end in %q", afterStarts)
	}
	prefixes := backtickTokens(prefixClause)
	if len(prefixes) == 0 {
		t.Fatalf("no waiting prefixes in %q", prefixClause)
	}
	// Strip the changes field from the example object (as the text says: "with no changes").
	changesIdx := strings.Index(obj, `, "changes":`)
	if changesIdx < 0 {
		t.Fatalf("missing changes field in %q", obj)
	}
	waitingBase := strings.Replace(obj[:changesIdx]+"}", choices, waiting, 1)
	for _, p := range prefixes {
		raw := strings.Replace(waitingBase, "<plain text, no links>", p+" need input", 1)
		rep, err := ParseReport([]byte(raw), okBookmark)
		if err != nil {
			t.Fatalf("ParseReport(%s) = %v", raw, err)
		}
		if rep.State != ReportWaiting || !strings.HasPrefix(rep.Summary, p) {
			t.Errorf("parsed %+v from %s", rep, raw)
		}
	}

	// The follow-ups limit stated in the text is the exact limit ParseReport enforces.
	entry := `{"title":"t","body":"b"}`
	build := func(n int) string {
		items := strings.Repeat(entry+",", n)
		return strings.TrimSuffix(waitingBase, "}") + `, "followups": [` + strings.TrimSuffix(items, ",") + `]}`
	}
	okRaw := strings.Replace(build(limit), "<plain text, no links>", prefixes[0]+" x", 1)
	if _, err := ParseReport([]byte(okRaw), okBookmark); err != nil {
		t.Errorf("ParseReport with stated limit %d failed: %v", limit, err)
	}
	overRaw := strings.Replace(build(limit+1), "<plain text, no links>", prefixes[0]+" x", 1)
	if _, err := ParseReport([]byte(overRaw), okBookmark); err == nil {
		t.Errorf("ParseReport accepted %d followups, over stated limit %d", limit+1, limit)
	}
}

// splitOr finds `"A" or "B"` in s and returns `"A"` and `"B"` (quoted).
func splitOr(t *testing.T, s string) (string, string) {
	t.Helper()
	before, after, ok := strings.Cut(s, `" or "`)
	if !ok {
		t.Fatalf(`no " or " choice in %q`, s)
	}
	start := strings.LastIndexByte(before, '"')
	end := strings.IndexByte(after, '"')
	if start < 0 || end < 0 {
		t.Fatalf("unbalanced choice in %q", s)
	}
	return before[start:] + `"`, `"` + after[:end+1]
}

// backtickTokens returns each backtick-quoted span in s.
func backtickTokens(s string) []string {
	var out []string
	for {
		_, rest, ok := strings.Cut(s, "`")
		if !ok {
			return out
		}
		tok, tail, ok := strings.Cut(rest, "`")
		if !ok {
			return out
		}
		out = append(out, tok)
		s = tail
	}
}
