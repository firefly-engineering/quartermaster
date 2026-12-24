package record

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

func TestSplitSummary(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]struct {
		prose string
		links []string
	}{
		"merged in [#12](https://github.com/o/r/pull/12), see https://example.com/x": {
			"merged in #12, see example.com", []string{"https://github.com/o/r/pull/12", "https://example.com/x"}},
		"closed by https://github.com/o/quartermaster/pull/476": {
			"closed by quartermaster#476", []string{"https://github.com/o/quartermaster/pull/476"}},
		"Linear state completed: https://linear.app/acme/issue/ENG-4/a-title": {
			"Linear state completed: ENG-4", []string{"https://linear.app/acme/issue/ENG-4/a-title"}},
		"see (<https://github.com/o/r/issues/3>) and www.foo.com.": {
			"see (r#3) and foo.com.", []string{"https://github.com/o/r/issues/3", "http://www.foo.com"}},
		"[**bold** `code`](https://e.com/a(1) \"t)\") done, [a [b] c](https://e.com/b)": {
			"**bold** `code` done, a [b] c", []string{"https://e.com/a(1)", "https://e.com/b"}},
		"[https://github.com/o/r/pull/5](https://github.com/o/r/pull/5)": {
			"r#5", []string{"https://github.com/o/r/pull/5"}},
		"- [](https://e.com/x) ![shot](https://e.com/s.png)": {
			"- e.com shot", []string{"https://e.com/x", "https://e.com/s.png"}},
		"question: run `curl https://e.com`, or ask me@e.com about [[items/x|x]]?": {
			"question: run `curl https://e.com`, or ask me@e.com about [[items/x|x]]?", nil},
		"closed by https://github.com/o/r/commit/abc1234def": {
			"closed by r@abc1234", []string{"https://github.com/o/r/commit/abc1234def"}},
		"": {"", nil},
	} {
		prose, links := SplitSummary(in)
		if prose != want.prose || !slices.Equal(links, want.links) {
			t.Errorf("SplitSummary(%q) = %q %q, want %q %q", in, prose, links, want.prose, want.links)
		}
		if again, more := SplitSummary(prose); again != prose || more != nil {
			t.Errorf("SplitSummary(%q) is not stable: %q %q", prose, again, more)
		}
	}
}

func TestMoveWritesProseAndLinks(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "x", State: note.InProgress}
	if err := r.Move(note.InReview, "up: [#5](https://github.com/o/r/pull/5), log https://e.com/l", "2026-12-24"); err != nil {
		t.Fatal(err)
	}
	if r.PR != "https://github.com/o/r/pull/5" || r.Summary != "up: #5, log e.com" || !slices.Equal(r.Links, []string{"https://e.com/l"}) {
		t.Fatalf("pr %q summary %q links %q", r.PR, r.Summary, r.Links)
	}
	// The same prose again, and no summary, keep the links; another summary replaces them.
	for _, s := range []string{"up: #5, log e.com", ""} {
		if err := r.Move(note.InReview, s, "2026-12-24"); err != nil && s != "" {
			t.Fatal(err)
		}
		if len(r.Links) != 1 {
			t.Fatalf("after %q links %q", s, r.Links)
		}
	}
	if err := r.Move(note.Done, "merged", "2026-12-24"); err != nil || r.Links != nil {
		t.Fatalf("%v links %q", err, r.Links)
	}
}

func TestOldSummaryIsKeptUntilWritten(t *testing.T) {
	t.Parallel()
	const src = "---\nstate: WAITING\nsummary: \"see https://e.com/x\"\n---\n"
	r, err := Parse("x", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	r.Title = "t"
	out, err := r.Bytes()
	if err != nil || !strings.Contains(string(out), "https://e.com/x") || strings.Contains(string(out), "links") {
		t.Fatalf("%v\n%s", err, out)
	}
	r.SetSummary("see https://e.com/x")
	out, err = r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse("x", out)
	if err != nil || back.Summary != "see e.com" || !slices.Equal(back.Links, []string{"https://e.com/x"}) {
		t.Fatalf("%v %q %q\n%s", err, back.Summary, back.Links, out)
	}
}
