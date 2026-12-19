package note

import (
	"strings"
	"testing"
)

func TestEscape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"plain", `projects."<owner>/*"`, `projects."\<owner>/*"`},
		{"none", "no angle", "no angle"},
		{"already", `a \<owner> b`, `a \<owner> b`},
		{"even backslashes", `a \\<owner>`, `a \\\<owner>`},
		{"code span", "see `<owner>` and <id>", "see `<owner>` and \\<id>"},
		{"link destination", "[x](<a b>) <c>", "[x](<a b>) \\<c>"},
		{"link label", "[<x>](http://e)", `[\<x>](http://e)`},
		{"autolink", "<https://e.com> and <b>", `<https://e.com> and \<b>`},
		{"mailto autolink", "<mailto:a@e.com> <b>", `<mailto:a@e.com> \<b>`},
		{"email autolink", "<a@e.com> <b>", `<a@e.com> \<b>`},
		{"marker", "t <!-- qm pane=1 ws=/a -->", "t <!-- qm pane=1 ws=/a -->"},
		{"other comment", "t <!-- hi -->", `t \<!-- hi -->`},
		{"leading", "<div> x", `\<div> x`},
		{"two", "a < b <c>", `a \< b \<c>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Escape(tc.in); got != tc.want {
				t.Errorf("Escape(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got := Escape(tc.want); got != tc.want {
				t.Errorf("Escape not idempotent: Escape(%q) = %q", tc.want, got)
			}
			if tc.name != "already" && tc.name != "even backslashes" {
				if got := Unescape(Escape(tc.in)); got != tc.in {
					t.Errorf("Unescape(Escape(%q)) = %q", tc.in, got)
				}
			}
		})
	}
}

func TestEscapeBlock(t *testing.T) {
	t.Parallel()
	in := "<div>\n<b>x</b>\n\nfoo <id> `<c>`\n\n```\n<k>\n```\n\n    <indented>\n"
	want := "\\<div>\n\\<b>x\\</b>\n\nfoo \\<id> `<c>`\n\n```\n<k>\n```\n\n    <indented>\n"
	got := EscapeBlock(in)
	if got != want {
		t.Errorf("EscapeBlock = %q, want %q", got, want)
	}
	if again := EscapeBlock(got); again != got {
		t.Errorf("not idempotent: %q", again)
	}
	if back := UnescapeBlock(got); back != in {
		t.Errorf("UnescapeBlock = %q, want %q", back, in)
	}
}

func TestUnescape(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`a \<b>`:        "a <b>",
		"`\\<b>` \\<c>": "`\\<b>` <c>",
		`a \\<b>`:       `a \\<b>`,
	} {
		if got := Unescape(in); got != want {
			t.Errorf("Unescape(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAngleBracketsRoundTrip: a `<owner>` written in free text is escaped in the file and read
// back as written, and writing what was read leaves the file byte-identical.
func TestAngleBracketsRoundTrip(t *testing.T) {
	t.Parallel()
	const ph = `projects."<owner>/*"`
	day := Day{
		Date:       "2026-10-18",
		Status:     StatusUnit{Time: "09:30", Text: "see " + ph},
		Objectives: []ObjectiveUnit{{Objective: ph, DoneWhen: "<id> done", Icon: IconTodo, Progress: "<n>"}},
		Next:       []NextUnit{{Action: ph, Cost: "5 min <x>", Ref: "a-1"}},
		Projects: []ProjectUnit{{
			Icon: IconTodo, Repo: "o/r",
			Parts:   []PartUnit{{Icon: IconTodo, N: 1, Kind: "Human session", Title: "t <p>", Body: "body <owner> and `<code>`\n\n```\n<fenced>\n```"}},
			Remains: IconTodo,
			Buckets: []BucketUnit{{Icon: IconTodo, Name: "Agent queue", Items: []ItemUnit{
				{ID: "a-1", Icon: IconTodo, Title: ph, Summary: "so <owner>", Heading: true, Body: "prose <id>", Dispatch: &Dispatch{Pane: "p1"}, Prompt: &PromptUnit{To: "o/r", Body: "run <owner> [x](<a b>)"}},
				{ID: "l-1", Icon: IconTodo, Title: ph, Summary: "so <owner>"},
			}}},
		}},
		Process: []string{"stderr: <path> missing"},
	}
	got, err := testRenderer.Note(day)
	if err != nil {
		t.Fatal(err)
	}
	src := string(got)
	for _, want := range []string{
		`**09:30 UTC:** see projects."\<owner>/*"`, `| projects."\<owner>/*" | \<id> done |`, `5 min \<x>`,
		`### ⬜ Part 1 — Human session: t \<p>`, "body \\<owner> and `<code>`", "```\n<fenced>\n```",
		`prose \<id>`, `so \<owner>`, `- ⬜ projects."\<owner>/*" — so \<owner>`, `- stderr: \<path> missing`,
		"> run <owner> [x](<a b>)", "<!-- qm pane=p1 -->",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("note lacks %q:\n%s", want, src)
		}
	}
	n, err := Parse(got)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	items := n.Projects[0].Remains.Buckets[0].Items
	if it := items[0]; it.Dispatch == nil || it.Dispatch.Pane != "p1" || it.Bare != ph || it.Title != ph+SummarySep+"so <owner>" {
		t.Errorf("item 0 = %+v", it)
	}
	if _, sum := SplitSummary(items[1].Title); sum != "so <owner>" {
		t.Errorf("list item summary = %q", sum)
	}
	if r := n.Objectives.Rows[0]; r.Objective != ph || r.DoneWhen != "<id> done" || r.Progress != string(IconTodo)+" <n>" {
		t.Errorf("objective = %+v", r)
	}
	if pt := n.Projects[0].Parts[0]; pt.Title != "t <p>" {
		t.Errorf("part title = %q", pt.Title)
	}
	if e := n.Process.Entries[0].Text; e != "stderr: <path> missing" {
		t.Errorf("process entry = %q", e)
	}
	// Write what was read: the item's title line and the objective row come back as they were.
	line, err := testRenderer.ItemTitle(items[1].TitleUnit())
	if err != nil || !strings.Contains(src, strings.TrimSuffix(string(line), "\n")) {
		t.Errorf("rewritten title line %q (%v) not in the note", line, err)
	}
}
