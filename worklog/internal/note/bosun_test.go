package note

import (
	"strings"
	"testing"
)

const bosunNote = `# Worklog — 2026-05-01

## Next

1. something

## Rituals

- ⬜ gcloud (global): ` + "`gcloud auth login`" + ` — check failed: expired ^ritual-gcloud

## Bosun

- ⬜ bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes ^bosun-budget
- ✅ bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 14:00 UTC); nothing to do, the first tick after the reset resumes — cleared: GitHub's rate-limit budget recovered ^bosun-budget--2

## 🔄 o/r

### 🔄 What remains

#### 🔄 Decisions for you

- 🔄 [o/r#1](https://github.com/o/r/issues/1): a project's own decision ^o-r-1
`

func TestBosun(t *testing.T) {
	t.Parallel()
	n, err := Parse([]byte(bosunNote))
	if err != nil {
		t.Fatal(err)
	}
	if n.Bosun == nil || n.Bosun.List == nil || len(n.Bosun.Items) != 2 {
		t.Fatalf("bosun = %+v", n.Bosun)
	}
	it := n.Item("bosun-budget")
	if it != n.Bosun.Items[0] || it.Icon != Todo.Icon() || it.Bare !=
		"bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes" {
		t.Errorf("budget = %+v", it)
	}
	if c := n.Item("bosun-budget--2"); c == nil || c.Icon != Done.Icon() {
		t.Errorf("second occurrence = %+v", c)
	}
	if p := n.Item("o-r-1"); p == nil || within(p.Span, n.Bosun.Span) {
		t.Errorf("a project item reached the section: %+v", p)
	}
	if n.Rituals == nil || n.Rituals.End > n.Bosun.Start || n.Bosun.End > n.Projects[0].Start {
		t.Errorf("sections overlap: rituals %+v bosun %+v project %+v", n.Rituals.Span, n.Bosun.Span, n.Projects[0].Span)
	}
}

func TestBosunRoundTrip(t *testing.T) {
	t.Parallel()
	r := Renderer{}
	line, err := r.Item(ItemUnit{
		ID: "bosun-budget", Icon: Todo.Icon(),
		Title: "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes",
	})
	if err != nil {
		t.Fatal(err)
	}
	src := "# Worklog — 2026-05-01\n\n" + string(r.BosunSection(line))
	n, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	const title = "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes"
	if it := n.Item("bosun-budget"); it == nil || it.Bare != title {
		t.Errorf("item = %+v\n%s", it, src)
	}
	if again, err := r.Item(ItemUnit{
		ID: "bosun-budget", Icon: Todo.Icon(),
		Title: "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes",
	}); err != nil || string(again) != string(line) {
		t.Errorf("not stable: %q %v", again, err)
	}
}

func TestBosunErrors(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, src, want string }{
		{"repeated section", bosunNote + "\n## Bosun\n\n- —\n", "repeated section"},
		{"duplicate id", strings.Replace(bosunNote, "^bosun-budget\n", "^bosun-budget--2\n", 1), "duplicate item id"},
		{"two lists", strings.Replace(bosunNote, "\n- ✅", "\n\ntext\n\n- ✅", 1), "holds one list"},
		{"an item without an icon", strings.Replace(bosunNote, "- ⬜ bosun holds", "- bosun holds", 1), "must start with a status icon"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tt.src))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
