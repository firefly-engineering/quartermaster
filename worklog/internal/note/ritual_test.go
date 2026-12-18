package note

import (
	"strings"
	"testing"
)

const ritualNote = `# Worklog — 2026-05-01

**09:00 UTC:** go

## Next

1. nothing

## Rituals

- ⬜ gcloud (project:acme/infra): ` + "`gcloud auth login`" + ` — check failed: expired ^ritual-gcloud
- ✅ claude (harness:claude): Sign in. — check passed ^ritual-claude

## Process

- —
`

func TestRituals(t *testing.T) {
	t.Parallel()
	n, err := Parse([]byte(ritualNote))
	if err != nil {
		t.Fatal(err)
	}
	if n.Rituals == nil || n.Rituals.List == nil || len(n.Rituals.Items) != 2 {
		t.Fatalf("rituals = %+v", n.Rituals)
	}
	g := n.Item(RitualID("gcloud"))
	if g != n.Rituals.Items[0] || g.Icon != Todo.Icon() {
		t.Errorf("gcloud = %+v", g)
	}
	if _, sum := SplitSummary(g.Title); sum != "check failed: expired" {
		t.Errorf("summary = %q", sum)
	}
	if c := n.Item("ritual-claude"); c == nil || c.Icon != Done.Icon() {
		t.Errorf("claude = %+v", c)
	}
	if n.Process == nil || n.Rituals.End > n.Process.Start {
		t.Errorf("sections overlap: %+v %+v", n.Rituals.Span, n.Process)
	}
}

func TestRitualsRoundTrip(t *testing.T) {
	t.Parallel()
	r := Renderer{}
	line, err := r.RitualItem(RitualUnit{Name: "gcloud", Scope: "global", Action: "`gcloud auth login`", Icon: Todo.Icon(), Summary: "check failed"})
	if err != nil {
		t.Fatal(err)
	}
	src := "# Worklog — 2026-05-01\n\n" + string(r.RitualsSection(line))
	n, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	it := n.Item("ritual-gcloud")
	if it == nil || it.Title != "gcloud (global): `gcloud auth login` — check failed" {
		t.Errorf("item = %+v\n%s", it, src)
	}
	again, err := r.RitualItem(RitualUnit{Name: "gcloud", Scope: "global", Action: "`gcloud auth login`", Icon: Todo.Icon(), Summary: "check failed"})
	if err != nil || string(again) != string(line) {
		t.Errorf("not stable: %q %v", again, err)
	}
}

func TestRitualsErrors(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, src, want string }{
		{"repeated section", ritualNote + "\n## Rituals\n\n- —\n", "repeated section"},
		{"duplicate id", strings.Replace(ritualNote, "ritual-claude", "ritual-gcloud", 1), "duplicate item id"},
		{"two lists", strings.Replace(ritualNote, "\n- ✅", "\n\ntext\n\n- ✅", 1), "holds one list"},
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
