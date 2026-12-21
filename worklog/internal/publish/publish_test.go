package publish

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

func TestCheck(t *testing.T) {
	t.Parallel()
	ok := func(b, c string) Head { return Head{Bookmark: b, Commit: c, OnBelow: true, Ahead: true} }
	good := Facts{Trunk: "main", Heads: []Head{ok("a", "1"), ok("b", "2")}, Paths: []string{"x.go", "y/z.go"}, Lines: 40}
	deny := config.Publish{Deny: append(config.PublishDenyFloor, "**/*.pem")}
	with := func(f func(*Facts)) Facts {
		c := good
		c.Heads = append([]Head(nil), good.Heads...)
		f(&c)
		return c
	}
	for _, tc := range []struct {
		name  string
		facts Facts
		pol   Policy
		gate  string // "" passes
		why   string
	}{
		{name: "pass", facts: good, pol: Policy{Publish: deny}},
		{name: "missing bookmark", facts: with(func(f *Facts) { f.Heads[1].Commit = "" }), gate: GateBookmarks, why: `no bookmark "b"`},
		{name: "forked stack", facts: with(func(f *Facts) { f.Heads[1].OnBelow = false }), gate: GateBookmarks, why: `"b" does not descend from "a"`},
		{name: "bottom off trunk", facts: with(func(f *Facts) { f.Heads[0].OnBelow = false }), gate: GateBookmarks, why: "from trunk"},
		{name: "empty change", facts: with(func(f *Facts) { f.Heads[1].Ahead = false }), gate: GateBookmarks, why: "adds nothing"},
		{name: "trunk reported", facts: with(func(f *Facts) { f.Heads[0].Bookmark = "main" }), gate: GateBookmarks, why: "is the trunk"},
		{name: "merge", facts: with(func(f *Facts) { f.Merges = true }), gate: GateBookmarks, why: "merge commit"},
		{name: "taken branch", facts: with(func(f *Facts) { f.Taken = []string{"b"} }), gate: GateBranch, why: `"b" is taken`},
		{name: "taken branch published before", facts: with(func(f *Facts) { f.Taken = []string{"b"} }), pol: Policy{Published: []string{"a", "b"}}},
		{name: "workflow", facts: with(func(f *Facts) { f.Paths = append(f.Paths, ".github/workflows/ci.yml") }), pol: Policy{Publish: deny},
			gate: GateDeny, why: ".github/workflows/ci.yml matches"},
		{name: "configured deny", facts: with(func(f *Facts) { f.Paths = append(f.Paths, "keys/a.pem") }), pol: Policy{Publish: deny},
			gate: GateDeny, why: "**/*.pem"},
		{name: "max files", facts: good, pol: Policy{Publish: config.Publish{MaxFiles: 1}}, gate: GateSize, why: "2 files changed, at most 1"},
		{name: "max lines", facts: good, pol: Policy{Publish: config.Publish{MaxLines: 39}}, gate: GateSize, why: "40 lines changed, at most 39"},
		{name: "force passes deny", facts: with(func(f *Facts) { f.Paths = append(f.Paths, ".github/workflows/ci.yml") }),
			pol: Policy{Publish: deny, Force: true}},
		{name: "force passes size", facts: good, pol: Policy{Publish: config.Publish{MaxFiles: 1}, Force: true}},
		{name: "force never passes bookmarks", facts: with(func(f *Facts) { f.Heads[0].Commit = "" }), pol: Policy{Force: true}, gate: GateBookmarks},
		{name: "force never passes branch", facts: with(func(f *Facts) { f.Taken = []string{"a"} }), pol: Policy{Force: true}, gate: GateBranch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := Check(tc.facts, tc.pol)
			switch {
			case tc.gate == "" && r != nil:
				t.Fatalf("refused: %v", r)
			case tc.gate == "":
			case r == nil:
				t.Fatalf("passed, want a refusal of %s", tc.gate)
			case r.Gate != tc.gate || !strings.Contains(r.Reason, tc.why):
				t.Fatalf("refused %v, want %s containing %q", r, tc.gate, tc.why)
			}
		})
	}
}

func TestBody(t *testing.T) {
	t.Parallel()
	own := tracker.Ref{Repo: "o/r", N: 7}
	for _, tc := range []struct {
		name, in   string
		ref        tracker.Ref
		want, lose []string
	}{
		{name: "mention", in: "Thanks @alice and @org/team, mail bob@example.com.", ref: own,
			want: []string{"`@alice`", "`@org/team`", "bob@example.com"}, lose: []string{" @alice"}},
		{name: "mention in code stays", in: "see `@alice`\n\n```\n@bob\n```\n", ref: own,
			want: []string{"`@alice`", "\n@bob\n"}, lose: []string{"``@alice``", "`@bob`"}},
		{name: "another issue's keyword", in: "Fixes #12 and closes: o/x#3, resolves https://github.com/o/r/issues/4.", ref: own,
			want: []string{"Fixes `#12`", "closes: `o/x#3`", "resolves `https://github.com/o/r/issues/4`.", "Fixes o/r#7"}},
		{name: "own keyword kept", in: "Fixes #7.", ref: own, want: []string{"Fixes #7."}, lose: []string{"Fixes o/r#7", "`#7`"}},
		{name: "own by URL", in: "Closes https://github.com/o/r/issues/7", ref: own, lose: []string{"Fixes o/r#7"}},
		{name: "keyword across a soft break", in: "This fixes\n#12", ref: own, want: []string{"`#12`"}},
		{name: "a reference is no keyword", in: "See #12.", ref: own, want: []string{"See #12."}},
		{name: "raw HTML", in: "a <img src=x onerror=y> b\n\n<div>\n@carol fixes #9\n</div>\n<!-- fixes #10 -->\n", ref: own,
			want: []string{"a &lt;img src=x onerror=y> b", "&lt;div>", "`@carol`", "fixes `#9`", "&lt;/div>", "&lt;!-- fixes `#10` -->"},
			lose: []string{"<img", "<div>", "<!--"}},
		{name: "linear", in: "Fixes ENG-1, fixes ENG-2", ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 2},
			want: []string{"Fixes `ENG-1`", "fixes ENG-2"}, lose: []string{"Fixes ENG-2\n"}},
		{name: "private task", in: "body", ref: tracker.Ref{Repo: "o/r", Task: "bw-a1"},
			lose: []string{"worklog record", "Fixes", "bw-a1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Body(tc.in, "r-7", tc.ref)
			if !strings.HasPrefix(got, "*A sandboxed agent wrote this change") {
				t.Errorf("no first line:\n%s", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("no %q in:\n%s", w, got)
				}
			}
			for _, l := range tc.lose {
				if strings.Contains(got, l) {
					t.Errorf("%q in:\n%s", l, got)
				}
			}
		})
	}
	if got := Body("x", "r-7", own); !strings.Contains(got, "(worklog record r-7)") || !strings.HasSuffix(got, "\n\nFixes o/r#7\n") {
		t.Errorf("own ref:\n%s", got)
	}
}

func TestTitle(t *testing.T) {
	t.Parallel()
	if got, want := Title("feat: ping @alice"), "feat: ping `@alice`"; got != want {
		t.Errorf("Title = %q, want %q", got, want)
	}
}
