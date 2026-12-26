package publish

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	recC1 = "0123456789abcdef0123456789abcdef01234567"
	recC2 = "89abcdef0123456789abcdef0123456789abcdef"
)

// TestParseRecommendations is the file's acceptance list: what refuses it whole, and what it keeps.
func TestParseRecommendations(t *testing.T) {
	t.Parallel()
	item := func(class, file string, line int, text string) string {
		b, err := json.Marshal(Recommendation{Class: Class(class), File: file, Line: line, Text: text})
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	file := func(items ...string) string {
		return `{"items":[` + strings.Join(items, ",") + `],"commits":["` + recC1 + `"]}`
	}
	ok := item("advice", "a.go", 1, "t")
	long := strings.Repeat("a", MaxRecommendationText+1)
	many := make([]string, MaxRecommendations+1)
	for i := range many {
		many[i] = ok
	}
	refuse := []struct{ name, in, why string }{
		{"unknown field", `{"items":[],"commits":["` + recC1 + `"],"verdict":"approve"}`, "unknown field"},
		{"unknown item field", file(`{"class":"advice","file":"a.go","line":1,"text":"t","run":"x"}`), "unknown field"},
		{"oversized", `{"items":[],"commits":["` + strings.Repeat("a", MaxRecommendationsSize) + `"]}`, "bytes"},
		{"too many items", file(many...), "at most 20"},
		{"long text", file(item("advice", "a.go", 1, long)), "over 500 characters"},
		{"long path", file(item("advice", strings.Repeat("p", MaxRecommendationPath+1), 1, "t")), "inside the checkout"},
		{"bad class", file(item("nit", "a.go", 1, "t")), "class"},
		{"absolute path", file(item("advice", "/etc/passwd", 1, "t")), "inside the checkout"},
		{"parent path", file(item("advice", "../x", 1, "t")), "inside the checkout"},
		{"sneaky parent", file(item("advice", "a/../../x", 1, "t")), "inside the checkout"},
		{"no file", file(item("advice", "", 1, "t")), "inside the checkout"},
		{"the root", file(item("advice", ".", 1, "t")), "inside the checkout"},
		{"a marker for a path", file(item("advice", "<!-- quartermaster-followups -->", 1, "t")), "inside the checkout"},
		{"backtick path", file(item("advice", "a`b", 1, "t")), "inside the checkout"},
		{"newline path", file(item("advice", "a\nb", 1, "t")), "inside the checkout"},
		{"no line", file(item("advice", "a.go", 0, "t")), "line"},
		{"no text", file(item("advice", "a.go", 1, "https://evil.example")), "no text"},
		{"no items", `{"commits":["` + recC1 + `"]}`, "no list of items"},
		{"not json", `advice`, "JSON"},
		{"cut short", `{"items":`, "cut short"},
		{"trailing", file(ok) + " {}", "more after"},
		{"no commits", `{"items":[],"commits":[]}`, "commits"},
		{"short commit", `{"items":[],"commits":["0123abc"]}`, "not a full commit id"},
		{"revset for a commit", `{"items":[],"commits":["main..@"]}`, "not a full commit id"},
	}
	for _, c := range refuse {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseRecommendations([]byte(c.in))
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("err %v, want one with %q", err, c.why)
			}
			if strings.Contains(err.Error(), strings.Repeat("a", 50)) {
				t.Error("the error echoes the content")
			}
			if got.Items != nil || got.Commits != nil {
				t.Errorf("kept %+v of a refused file", got)
			}
		})
	}
	r, err := ParseRecommendations([]byte(`{"items":[` + item("blocking", "docs/x.md", 7, "reads **~/.ssh**, see [here](https://evil.example) <b>x</b>") +
		`],"commits":["` + recC2 + `","` + recC1 + `"]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := Recommendation{Class: Blocking, File: "docs/x.md", Line: 7, Text: "reads ~/.ssh, see here x"}
	if !slices.Equal(r.Items, []Recommendation{want}) || !slices.Equal(r.Blocking(), r.Items) || !slices.Equal(r.Commits, []string{recC2, recC1}) {
		t.Errorf("recommendations %+v", r)
	}
}

// The example RecommendationsFormat shows parses, for both classes.
func TestRecommendationsFormat(t *testing.T) {
	t.Parallel()
	got := RecommendationsFormat(false)
	_, obj, ok := strings.Cut(got, "renamed into place: ")
	obj, _, ok2 := strings.Cut(obj, ". A blocking item")
	if !ok || !ok2 || !strings.Contains(got, "`"+RecommendationsFile+"`") || !strings.Contains(got, strconv.Itoa(MaxRecommendations)+" items") {
		t.Fatalf("format %q", got)
	}
	choices := `"blocking" or "advice"`
	for _, class := range []Class{Blocking, Advice} {
		raw := strings.NewReplacer(choices, `"`+string(class)+`"`, "<path relative to the checkout's root>", "a.go",
			"<line, from 1>", "3", "<each commit id above, in full>", recC1).Replace(obj)
		r, err := ParseRecommendations([]byte(raw))
		if err != nil || len(r.Items) != 1 || r.Items[0].Class != class {
			t.Fatalf("ParseRecommendations(%s) = %+v, %v", raw, r, err)
		}
	}
}

// A final reviewer is offered the blocking class alone, and told to use no other: one that
// ParseRecommendations does not know refuses the whole file.
func TestRecommendationsFormatFinal(t *testing.T) {
	t.Parallel()
	got := RecommendationsFormat(true)
	if !strings.Contains(got, `"class": "blocking", `) || !strings.Contains(got, "use no other class") || strings.Contains(got, string(Advice)) || strings.Contains(got, "%!") {
		t.Errorf("format %q", got)
	}
}

// The advice a final review gave is counted in one line after the items, and not mentioned when
// there was none.
func TestWithRecommendationsNotKept(t *testing.T) {
	t.Parallel()
	items := []ReviewItem{{Round: 1, Recommendation: advise, Answer: AnswerDone}}
	if got := WithRecommendations("body", nil, items, 3); !strings.Contains(got, "  - done\n\nfinal review: 3 advice not kept\n"+recommendationsEnd) {
		t.Errorf("body:\n%s", got)
	}
	if got := WithRecommendations("body", nil, items, 0); strings.Contains(got, "final review") {
		t.Errorf("body:\n%s", got)
	}
}

// Every item is listed in the PR's body, with its round and its response, under the publisher's
// text rules.
func TestWithRecommendations(t *testing.T) {
	t.Parallel()
	if got := WithRecommendations("body\n", nil, nil, 0); got != "body\n" {
		t.Errorf("empty: %q", got)
	}
	got := WithRecommendations("body\n", nil, []ReviewItem{
		{Round: 1, Recommendation: Recommendation{Class: Blocking, File: "a.go", Line: 2, Text: "ask @alice, this fixes #9"}, Answer: AnswerDone},
		{Round: 1, Recommendation: Recommendation{Class: Advice, File: "b/c.go", Line: 4, Text: "rename"}, Answer: AnswerDeclined, Reason: "cc @bob"},
		{Round: 2, Recommendation: Recommendation{Class: Advice, File: "b/c.go", Line: 5, Text: "shorter"}},
	}, 0)
	for _, want := range []string{"body\n\n", "## Review recommendations",
		"- **blocking** `a.go:2` (round 1): ask `@alice`, this fixes `#9`\n  - done\n",
		"- **advice** `b/c.go:4` (round 1): rename\n  - declined: cc `@bob`\n",
		"- **advice** `b/c.go:5` (round 2): shorter\n  - open\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
}

// The earlier runs' items come first, marked, under the same text rules.
func TestWithRecommendationsOfEarlierRuns(t *testing.T) {
	t.Parallel()
	earlier := []ReviewItem{{Round: 2, Answer: AnswerDeclined, Reason: "cc @bob",
		Recommendation: Recommendation{Class: Advice, File: "a.go", Line: 2, Text: "fixes #9"}}}
	const old = "- **advice** `a.go:2` (earlier run, round 2): fixes `#9`\n  - declined: cc `@bob`\n"
	if got := WithRecommendations("body", earlier, nil, 0); !strings.Contains(got, old) {
		t.Errorf("no %q in:\n%s", old, got)
	}
	own := []ReviewItem{{Round: 1, Recommendation: Recommendation{Class: Advice, File: "b.go", Line: 1, Text: "rename"}}}
	want := old + "- **advice** `b.go:1` (round 1): rename\n  - open\n"
	if got := WithRecommendations("body", earlier, own, 0); !strings.Contains(got, want) {
		t.Errorf("no %q in:\n%s", want, got)
	}
}

// Past GitHub's limit the earlier runs' items are cut, then left out and counted, oldest first,
// before any of the run's own is touched.
func TestWithRecommendationsShortensEarlierRunsFirst(t *testing.T) {
	t.Parallel()
	list := func(file string, n int) []ReviewItem {
		out := make([]ReviewItem, n)
		for i := range out {
			out[i] = ReviewItem{Round: 1, Answer: AnswerDeclined, Reason: strings.Repeat("é", MaxReason),
				Recommendation: Recommendation{Class: Advice, File: file, Line: i + 1, Text: strings.Repeat("é", MaxRecommendationText)}}
		}
		return out
	}
	full := strings.Repeat("é", MaxRecommendationText) + "\n"
	for _, c := range []struct {
		name            string
		body            string
		earlier, own    int
		left, fullTexts int // how many are left out (-1: some), and how many texts and reasons are whole
	}{
		{"cut", "short", 100, 20, 0, 40},
		{"left out", strings.Repeat("b", 40000), 100, 20, -1, 40},
		{"own cut too", strings.Repeat("b", 50000), 100, 20, 100, 0},
	} {
		got := WithRecommendations(c.body, list("old.go", c.earlier), list("new.go", c.own), 0)
		if n := utf8.RuneCountInString(got); n > maxBody-followupsRoom {
			t.Errorf("%s: %d characters", c.name, n)
		}
		shown := strings.Count(got, "`old.go:")
		if c.left >= 0 && shown != c.earlier-c.left || c.left < 0 && (shown == 0 || shown == c.earlier) {
			t.Errorf("%s: %d earlier items shown", c.name, shown)
		}
		if shown > 0 && !strings.Contains(got, "`old.go:"+strconv.Itoa(c.earlier)+"`") {
			t.Errorf("%s: the newest earlier item is gone", c.name)
		}
		if left := c.earlier - shown; left > 0 && !strings.Contains(got, strconv.Itoa(left)+" earlier recommendations do not fit here") {
			t.Errorf("%s: %d left out, not counted", c.name, left)
		}
		if own, whole := strings.Count(got, "`new.go:"), strings.Count(got, full); own != c.own || whole != c.fullTexts {
			t.Errorf("%s: %d own items, %d whole texts", c.name, own, whole)
		}
	}
}

// The body stays under GitHub's limit: the texts are cut, then the oldest items left out.
func TestWithRecommendationsFitsGitHub(t *testing.T) {
	t.Parallel()
	list := func(n int) []ReviewItem {
		out := make([]ReviewItem, n)
		for i := range out {
			out[i] = ReviewItem{Round: i/MaxRecommendations + 1, Answer: AnswerDeclined, Reason: strings.Repeat("é", MaxReason),
				Recommendation: Recommendation{Class: Advice, File: "a.go", Line: i + 1, Text: strings.Repeat("é", MaxRecommendationText)}}
		}
		return out
	}
	report := strings.Repeat("b", MaxChangeBody)
	for _, c := range []struct {
		body    string
		items   int
		dropped bool
	}{
		{"short", 40, false},
		{report, 40, false},
		{report, 1000, true},
	} {
		got := WithRecommendations(c.body, nil, list(c.items), 0)
		last := "`a.go:" + strconv.Itoa(c.items) + "`"
		if n := utf8.RuneCountInString(got); n > maxBody-followupsRoom || !strings.Contains(got, last) {
			t.Errorf("%d items: %d characters, or the last is gone", c.items, n)
		}
		if strings.Contains(got, "do not fit here") != c.dropped || !c.dropped && !strings.Contains(got, "`a.go:1`") {
			t.Errorf("%d items: dropped %v wanted %v", c.items, !c.dropped, c.dropped)
		}
	}
}

// A code span holds no link, image or HTML once its backticks are gone, in a recommendation's
// text or a summary.
func TestPlainTextTakesLinksOutOfCodeSpans(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"see `[click](//evil.example/x)`",
		"see `![i](//evil.example/p.png)`",
		"see `` `[click](//evil.example/x)` ``",
		"see `[click](javascript:alert(1))`",
		"see `<img src=//evil.example/p.png>`",
	} {
		if got := PlainText(in); strings.Contains(got, "evil") || strings.Contains(got, "javascript") {
			t.Errorf("PlainText(%q) = %q", in, got)
		}
	}
	if got, want := PlainText("index `a[0]` of `foo_bar`"), "index a[0] of foo_bar"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
