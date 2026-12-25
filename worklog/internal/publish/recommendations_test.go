package publish

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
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
	got := RecommendationsFormat()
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

// Every item is listed in the PR's body, under the publisher's text rules.
func TestWithRecommendations(t *testing.T) {
	t.Parallel()
	if got := WithRecommendations("body\n", nil); got != "body\n" {
		t.Errorf("empty: %q", got)
	}
	got := WithRecommendations("body\n", []Recommendation{
		{Class: Blocking, File: "a.go", Line: 2, Text: "ask @alice, this fixes #9"},
		{Class: Advice, File: "b/c.go", Line: 4, Text: "rename"},
	})
	for _, want := range []string{"body\n\n", "## Review recommendations", "- **blocking** `a.go:2`: ask `@alice`, this fixes `#9`\n",
		"- **advice** `b/c.go:4`: rename\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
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
