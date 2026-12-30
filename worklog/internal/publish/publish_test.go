package publish

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

func TestCheck(t *testing.T) {
	t.Parallel()
	ok := func(b, c string) Head { return Head{Bookmark: b, Commit: c, OnBelow: true, Ahead: true} }
	good := Facts{Trunk: "main", Fork: "0", Heads: []Head{ok("a", "1"), ok("b", "2")}, Paths: []runlog.ChangedPath{{Path: "x.go"}, {Path: "y/z.go"}}, Lines: 40}
	deny := config.Publish{Deny: append(config.PublishDenyFloor, "**/*.pem")}
	with := func(f func(*Facts)) Facts {
		c := good
		c.Heads = append([]Head(nil), good.Heads...)
		f(&c)
		return c
	}
	// reviewed is good with its commits and the reviewer's recommendations r.
	reviewed := func(r *Recommendations) Facts {
		return with(func(f *Facts) { f.Commits, f.Recommendations = []string{"1", "2"}, r })
	}
	on := func(items ...Recommendation) *Recommendations {
		return &Recommendations{Items: items, Commits: []string{"2", "1"}}
	}
	advice := Recommendation{Class: Advice, File: "x.go", Line: 3, Text: "name it"}
	blocking := Recommendation{Class: Blocking, File: "y/z.go", Line: 9, Text: "a new network call"}
	blocked := "the reviewer's blocking recommendations: y/z.go:9: a new network call"
	review := Policy{Publish: config.Publish{Deny: deny.Deny}, Review: true}
	force := Policy{Review: true, Force: true}
	for _, tc := range []struct {
		name   string
		facts  Facts
		pol    Policy
		gate   string // "" passes
		why    string
		forced []Refusal // gates passed by force, in gate order
	}{
		{name: "pass", facts: good, pol: Policy{Publish: deny}},
		{name: "missing bookmark", facts: with(func(f *Facts) { f.Heads[1].Commit = "" }), gate: GateBookmarks, why: `no bookmark "b"`},
		{name: "forked stack", facts: with(func(f *Facts) { f.Heads[1].OnBelow = false }), gate: GateBookmarks, why: `"b" does not descend from "a"`},
		{name: "bottom off its fork point", facts: with(func(f *Facts) { f.Heads[0].OnBelow = false }), gate: GateBookmarks, why: "from the fork point"},
		{name: "no history with trunk", facts: with(func(f *Facts) { f.Fork = "" }), gate: GateBookmarks, why: `"a" has no fork point with trunk`},
		{name: "empty change", facts: with(func(f *Facts) { f.Heads[1].Ahead = false }), gate: GateBookmarks, why: "adds nothing"},
		{name: "trunk reported", facts: with(func(f *Facts) { f.Heads[0].Bookmark = "main" }), gate: GateBookmarks, why: "is the trunk"},
		{name: "merge", facts: with(func(f *Facts) { f.Merges = true }), gate: GateBookmarks, why: "merge commit"},
		{name: "taken branch", facts: with(func(f *Facts) { f.Taken = []string{"b"} }), gate: GateBranch, why: `"b" is taken`},
		{name: "taken branch published before", facts: with(func(f *Facts) { f.Taken = []string{"b"} }), pol: Policy{Published: []string{"a", "b"}}},
		{name: "workflow", facts: with(func(f *Facts) { f.Paths = append(f.Paths, runlog.ChangedPath{Path: ".github/workflows/ci.yml"}) }), pol: Policy{Publish: deny},
			gate: GateDeny, why: ".github/workflows/ci.yml matches"},
		{name: "configured deny", facts: with(func(f *Facts) { f.Paths = append(f.Paths, runlog.ChangedPath{Path: "keys/a.pem"}) }), pol: Policy{Publish: deny},
			gate: GateDeny, why: "**/*.pem"},
		{name: "max files", facts: good, pol: Policy{Publish: config.Publish{MaxFiles: 1}}, gate: GateSize, why: "2 files changed, at most 1"},
		{name: "max lines", facts: good, pol: Policy{Publish: config.Publish{MaxLines: 39}}, gate: GateSize, why: "40 lines changed, at most 39"},
		{name: "force with nothing refused", facts: good, pol: Policy{Publish: deny, Force: true}},
		{name: "force passes deny", facts: with(func(f *Facts) { f.Paths = append(f.Paths, runlog.ChangedPath{Path: ".github/workflows/ci.yml"}) }),
			pol:    Policy{Publish: deny, Force: true},
			forced: []Refusal{{Gate: GateDeny, Reason: ".github/workflows/ci.yml matches the deny glob .github/workflows/**"}}},
		{name: "force passes size", facts: good, pol: Policy{Publish: config.Publish{MaxFiles: 1}, Force: true},
			forced: []Refusal{{Gate: GateSize, Reason: "2 files changed, at most 1"}}},
		{name: "force passes deny and size", facts: with(func(f *Facts) { f.Paths = append(f.Paths, runlog.ChangedPath{Path: "keys/a.pem"}) }),
			pol: Policy{Publish: config.Publish{Deny: deny.Deny, MaxLines: 39}, Force: true},
			forced: []Refusal{
				{Gate: GateDeny, Reason: "keys/a.pem matches the deny glob **/*.pem"},
				{Gate: GateSize, Reason: "40 lines changed, at most 39"},
			}},
		{name: "force never passes bookmarks", facts: with(func(f *Facts) { f.Heads[0].Commit = "" }), pol: Policy{Force: true}, gate: GateBookmarks},
		{name: "force never passes branch", facts: with(func(f *Facts) { f.Taken = []string{"a"} }), pol: Policy{Force: true}, gate: GateBranch},
		{name: "review off reads no recommendations", facts: good, pol: Policy{Publish: deny}},
		{name: "no recommendations wait", facts: reviewed(nil), pol: review, gate: GateReview, why: "awaiting the reviewer's recommendations"},
		{name: "nothing to recommend", facts: reviewed(on()), pol: review},
		{name: "advice alone", facts: reviewed(on(advice)), pol: review},
		{name: "blocking", facts: reviewed(on(advice, blocking)), pol: review, gate: GateReview, why: blocked},
		{name: "recommendations for other commits wait", facts: reviewed(&Recommendations{Commits: []string{"1", "3"}}), pol: review,
			gate: GateReview, why: "awaiting"},
		{name: "recommendations for fewer commits wait", facts: reviewed(&Recommendations{Commits: []string{"1"}}), pol: review,
			gate: GateReview, why: "awaiting"},
		{name: "a faulty file refuses", facts: with(func(f *Facts) { f.Commits, f.ReviewFault = []string{"1", "2"}, "do not decode: not valid JSON" }),
			pol: review, gate: GateReview, why: "the reviewer's recommendations do not decode"},
		{name: "deny before review", facts: with(func(f *Facts) { f.Paths = append(f.Paths, runlog.ChangedPath{Path: "k.pem"}) }), pol: review, gate: GateDeny},
		{name: "force passes blocking", facts: reviewed(on(blocking)), pol: force,
			forced: []Refusal{{Gate: GateReview, Reason: blocked}}},
		{name: "force passes no recommendations", facts: reviewed(nil), pol: force,
			forced: []Refusal{{Gate: GateReview, Reason: "awaiting the reviewer's recommendations"}}},
		{name: "stopped reviewer refuses", facts: with(func(f *Facts) { f.Commits, f.ReviewerStopped = []string{"1", "2"}, "worker exited" }),
			pol: review, gate: GateReview, why: "the reviewer stopped with no recommendations for these commits: worker exited"},
		{name: "force passes stopped reviewer", facts: with(func(f *Facts) { f.Commits, f.ReviewerStopped = []string{"1", "2"}, "worker exited" }),
			pol:    force,
			forced: []Refusal{{Gate: GateReview, Reason: "the reviewer stopped with no recommendations for these commits: worker exited"}}},
		{name: "force with advice alone records nothing", facts: reviewed(on(advice)), pol: force},
		{name: "force passes all three gates", facts: with(func(f *Facts) {
			f.Paths = append(f.Paths, runlog.ChangedPath{Path: ".github/workflows/ci.yml"})
			f.Commits, f.Recommendations = []string{"1", "2"}, on(blocking)
		}),
			pol: Policy{Publish: config.Publish{Deny: deny.Deny, MaxFiles: 1}, Review: true, Force: true},
			forced: []Refusal{
				{Gate: GateDeny, Reason: ".github/workflows/ci.yml matches the deny glob .github/workflows/**"},
				{Gate: GateSize, Reason: "3 files changed, at most 1"},
				{Gate: GateReview, Reason: blocked},
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, forced := Check(tc.facts, tc.pol)
			switch {
			case tc.gate == "" && r != nil:
				t.Fatalf("refused: %v", r)
			case tc.gate == "":
				if len(forced) != len(tc.forced) {
					t.Fatalf("forced %+v, want %+v", forced, tc.forced)
				}
				for i := range forced {
					if forced[i] != tc.forced[i] {
						t.Fatalf("forced[%d] = %+v, want %+v", i, forced[i], tc.forced[i])
					}
				}
			case r == nil:
				t.Fatalf("passed, want a refusal of %s", tc.gate)
			case r.Gate != tc.gate || !strings.Contains(r.Reason, tc.why):
				t.Fatalf("refused %v, want %s containing %q", r, tc.gate, tc.why)
			case len(forced) != 0:
				t.Fatalf("refused %v with forced %+v", r, forced)
			}
		})
	}
}

func TestBody(t *testing.T) {
	t.Parallel()
	own := tracker.Ref{Repo: "o/r", N: 7}
	jira2 := tracker.Ref{Site: "acme", Team: "ENG", N: 2}
	for _, tc := range []struct {
		name, in   string
		ref        tracker.Ref
		members    []tracker.Ref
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
		{name: "jira: the ticket is linked", in: "Fixes ENG-1, fixes ENG-2", ref: jira2,
			want: []string{"Fixes `ENG-1`", "fixes ENG-2", "\n\nFixes [ENG-2](https://acme.atlassian.net/browse/ENG-2)"}},
		{name: "jira: its line kept, once", in: "Body.\n\nFixes [ENG-2](https://acme.atlassian.net/browse/ENG-2)", ref: jira2,
			lose: []string{"`", "browse/ENG-2)\n\nFixes"}},
		{name: "jira: a batch's named members are linked", in: "Fixes ENG-2", members: []tracker.Ref{jira2, {Site: "acme", Team: "ENG", N: 3}},
			want: []string{"Fixes [ENG-2](https://acme.atlassian.net/browse/ENG-2)"}, lose: []string{"ENG-3"}},
		{name: "jira: no closing line", in: "Body.", ref: jira2, want: []string{"Fixes [ENG-2](https://acme.atlassian.net/browse/ENG-2)"}},
		{name: "jira: a GitHub issue of its number", in: "Fixes o/r#2", ref: jira2, want: []string{"Fixes `o/r#2`"}},
		{name: "private task", in: "body", ref: tracker.Ref{Repo: "o/r", Task: "bw-a1"},
			lose: []string{"worklog record", "Fixes", "bw-a1"}},
		{name: "batch member's keyword kept", in: "Fixes #8, fixes o/r#9 and fixes #10.", members: []tracker.Ref{{Repo: "o/r", N: 8}, {Repo: "o/r", N: 9}},
			want: []string{"Fixes #8,", "fixes o/r#9 and", "fixes `#10`."}, lose: []string{"Fixes o/r#"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Body(tc.in, "r-7", Refs{Own: tc.ref, Members: tc.members})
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
	if got := Body("x", "r-7", Refs{Own: own}); !strings.Contains(got, "(worklog record r-7)") || !strings.HasSuffix(got, "\n\nFixes o/r#7\n") {
		t.Errorf("own ref:\n%s", got)
	}
}

func TestBodyForced(t *testing.T) {
	t.Parallel()
	own := tracker.Ref{Repo: "o/r", N: 7}
	refs := Refs{Own: own}
	plain := Body("Adds a.", "r-7", refs)
	if got := Body("Adds a.", "r-7", refs, nil...); got != plain {
		t.Fatalf("empty forced changed the body:\ngot:\n%s\nwant:\n%s", got, plain)
	}

	// Single gate: deny names the gate, path and glob, and --force.
	one := Body("Adds a.", "r-7", refs, Refusal{
		Gate:   GateDeny,
		Reason: ".github/workflows/ci.yml matches the deny glob .github/workflows/**",
	})
	wantOne := "*A sandboxed agent wrote this change (worklog record r-7); quartermaster's publisher checked and published it.*\n" +
		"The developer published this change with `--force`, past deny: .github/workflows/ci.yml matches the deny glob .github/workflows/**.\n\n" +
		"Adds a.\n\nFixes o/r#7\n"
	if one != wantOne {
		t.Errorf("one gate:\ngot:\n%q\nwant:\n%q", one, wantOne)
	}

	// Two gates: names both in one sentence.
	two := Body("Adds a.", "r-7", refs,
		Refusal{Gate: GateDeny, Reason: "keys/a.pem matches the deny glob **/*.pem"},
		Refusal{Gate: GateSize, Reason: "51 files changed, at most 50"},
	)
	wantTwo := "*A sandboxed agent wrote this change (worklog record r-7); quartermaster's publisher checked and published it.*\n" +
		"The developer published this change with `--force`, past deny: keys/a.pem matches the deny glob **/*.pem; size: 51 files changed, at most 50.\n\n" +
		"Adds a.\n\nFixes o/r#7\n"
	if two != wantTwo {
		t.Errorf("two gates:\ngot:\n%q\nwant:\n%q", two, wantTwo)
	}

	// Mentions, closing keywords (even own ref!) and raw HTML inside a refusal's reason are neutralised,
	// and a closing keyword inside a refusal reason does not suppress the PR's own Fixes footer.
	hostile := Body("Adds a.", "r-7", refs, Refusal{
		Gate:   GateReview,
		Reason: "the reviewer refused: @alice says fixes #12 and closes #7 <img src=x>.",
	})
	for _, want := range []string{
		"`@alice`",
		"fixes `#12`",
		"closes `#7`",
		"&lt;img src=x>",
		"\n\nFixes o/r#7\n",
	} {
		if !strings.Contains(hostile, want) {
			t.Errorf("hostile lacks %q:\n%s", want, hostile)
		}
	}
	for _, lose := range []string{" @alice", "<img", ".."} {
		if strings.Contains(hostile, lose) {
			t.Errorf("hostile still has %q:\n%s", lose, hostile)
		}
	}
}

func TestTitle(t *testing.T) {
	t.Parallel()
	if got, want := Title("feat: ping @alice"), "feat: ping `@alice`"; got != want {
		t.Errorf("Title = %q, want %q", got, want)
	}
}

func TestMessage(t *testing.T) {
	t.Parallel()
	keep := Keep{Refs: Refs{Own: tracker.Ref{Repo: "o/r", N: 7}, Members: []tracker.Ref{{Repo: "o/r", N: 8}}},
		Mentions: []string{"dev", "Pal"}}
	for _, tc := range []struct {
		name, in, want string
		coauthors      []string
	}{
		{name: "unchanged", in: "feat: add a\n\nIt adds a, see #12.\n\nSigned-off-by: Dev <dev@example.com>\n",
			want: "feat: add a\n\nIt adds a, see #12.\n\nSigned-off-by: Dev <dev@example.com>\n"},
		{name: "mentions", in: "feat: ping @alice\n\nThanks @dev, @PAL and @org/team; mail bob@example.com.\n",
			want: "feat: ping\n\nThanks @dev, @PAL and mail bob@example.com.\n"},
		{name: "a mention in backticks is one", in: "feat: a\n\nsee `@alice`\n", want: "feat: a\n\nsee ``\n"},
		{name: "another issue's keyword", in: "feat: a\n\nIt works. Fixes #12, closes: o/x#3.\nAnd resolves https://github.com/o/r/issues/4 too\n",
			want: "feat: a\n\nIt works.\nAnd too\n"},
		{name: "a removed keyword after a kept one", in: "feat: a\n\nFixes #8, fixes #12.\n", want: "feat: a\n\nFixes #8.\n"},
		{name: "a removed mention joins no keyword to an issue", in: "feat: a\n\nIt fixes @evil #12 now.\nCloses @x o/r#9.\n", want: "feat: a\n\nIt now.\n"},
		{name: "a mention stuck to a ref", in: "feat: a\n\nFixes #7,@evil and fixes #12,@evil too\n", want: "feat: a\n\nFixes #7, and too\n"},
		{name: "CRLF", in: "feat: a\r\n\r\nBody.\r\n\r\nFixes #12\r\n", want: "feat: a\r\n\r\nBody.\r\n"},
		{name: "own and member keywords kept", in: "feat: a\n\nFixes #7, closes o/r#8\n", want: "feat: a\n\nFixes #7, closes o/r#8\n"},
		{name: "keyword in the subject", in: "fix #12: the thing\n\nBody.\n", want: "the thing\n\nBody.\n"},
		{name: "keyword across a line break", in: "feat: a\n\nThis fixes\n#12 for good\n", want: "feat: a\n\nThis\nfor good\n"},
		{name: "emptied trailer line", in: "feat: a\n\nBody.\n\nFixes: #12\n", want: "feat: a\n\nBody.\n"},
		{name: "emptied line in a trailer block", in: "feat: a\n\nBody.\n\nFixes #12\nSigned-off-by: Dev <dev@example.com>\n",
			want: "feat: a\n\nBody.\n\nSigned-off-by: Dev <dev@example.com>\n"},
		{name: "not markdown", in: "feat: a <b>\n\n    indented, @x\n* a very long line that stays one line however long it gets, never reflowed by anyone\n",
			want: "feat: a <b>\n\n    indented,\n* a very long line that stays one line however long it gets, never reflowed by anyone\n"},
		{name: "co-author dropped", in: "feat: a\n\nBody.\n\nCo-authored-by: Mallory <m@evil.example>\nSigned-off-by: Dev <dev@example.com>\n",
			want: "feat: a\n\nBody.\n\nSigned-off-by: Dev <dev@example.com>\n"},
		{name: "configured co-author kept", in: "feat: a\n\nco-authored-by: Pal <Pal@Example.com>\nCo-Authored-By: M <m@evil.example>\n",
			coauthors: []string{"pal@example.com"}, want: "feat: a\n\nco-authored-by: Pal <Pal@Example.com>\n"},
		{name: "the only trailer dropped", in: "feat: a\n\nBody.\n\nCo-authored-by: M <m@evil.example>\n", want: "feat: a\n\nBody.\n"},
		{name: "the subject is no trailer", in: "Co-authored-by: M <m@evil.example>\n", want: "Co-authored-by: M <m@evil.example>\n"},
		{name: "co-author outside a trailer block dropped too", in: "feat: a\n\nCo-authored-by : M <m@evil.example>\nand some prose\n\nCO-AUTHORED-BY: N <n@evil.example>\n  continued\n\nEnd.\n",
			want: "feat: a\n\nand some prose\n\nEnd.\n"},
		{name: "unparsable co-author dropped", in: "feat: a\n\nCo-authored-by: nobody\n", want: "feat: a\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k := keep
			k.Coauthors = tc.coauthors
			got := Message(tc.in, k)
			if got != tc.want {
				t.Errorf("Message =\n%q\nwant\n%q", got, tc.want)
			}
			if again := Message(got, k); again != got {
				t.Errorf("not idempotent:\n%q\n%q", got, again)
			}
		})
	}
}

func TestHasMention(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{"ping @alice": true, "mail bob@example.com": false, "none": false, "`@x`": true} {
		if got := HasMention(in); got != want {
			t.Errorf("HasMention(%q) = %v", in, got)
		}
	}
}

func TestWithFollowupsReplacesItsSection(t *testing.T) {
	t.Parallel()
	body := WithFollowups("text\n\nFixes o/r#1\n", []Followup{{Title: "a"}})
	got := WithFollowups(body+"\nmine\n", []Followup{{URL: "https://github.com/o/r/issues/2"}})
	if strings.Count(got, "## Follow-ups") != 1 || strings.Contains(got, "(not filed)") ||
		!strings.Contains(got, "Fixes o/r#1") || !strings.HasSuffix(got, "mine\n") {
		t.Errorf("body:\n%s", got)
	}
}

// A lone backtick does not pair with the span put round a mention and leave it bare.
func TestLoneBacktickHidesNoMention(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"a ` @bob":   "a \\` `@bob`",
		"a `@bob":    "a \\``@bob`",
		"<p> ` @bob": "&lt;p> \\` `@bob`",
		"a \\` @bob": "a \\` `@bob`",
		"`x` @bob":   "`x` `@bob`",
	} {
		if got, _ := neutralise(in, Refs{}); got != want {
			t.Errorf("neutralise(%q) = %q, want %q", in, got, want)
		}
	}
}

// What the record keeps of a refusal is what its question names: no glob, at most MaxRefusedPaths
// files, and a reason only where nothing else says what is wrong.
func TestRefused(t *testing.T) {
	t.Parallel()
	pol := Policy{Publish: config.Publish{Deny: []string{"ci/**"}, MaxFiles: 8, MaxLines: 100}, Review: true}
	facts := func(edit func(*Facts)) Facts {
		f := Facts{Trunk: "main", Fork: "f0", Heads: []Head{{Bookmark: "a", Commit: "c1", OnBelow: true, Ahead: true}},
			Commits: []string{"c1"}, Paths: []runlog.ChangedPath{{Path: "x.go", Added: 1}}, Lines: 1,
			Recommendations: &Recommendations{Commits: []string{"c1"}}}
		edit(&f)
		return f
	}
	ci := func(n int) (out []runlog.ChangedPath) {
		for i := range n {
			out = append(out, runlog.ChangedPath{Path: "ci/" + string(rune('a'+i)), Added: i, Removed: 2})
		}
		return out
	}
	for name, tc := range map[string]struct {
		facts Facts
		want  runlog.Refusal
	}{
		"one file": {facts(func(f *Facts) { f.Paths = append(f.Paths, ci(1)...) }),
			runlog.Refusal{Count: 1, Paths: ci(1)}},
		"more files than it names": {facts(func(f *Facts) { f.Paths = append(f.Paths, ci(7)...) }),
			runlog.Refusal{Count: 7, Paths: ci(5)}},
		"files": {facts(func(f *Facts) { f.Paths = make([]runlog.ChangedPath, 9) }), runlog.Refusal{Count: 9, Limit: 8, Of: "files"}},
		"lines": {facts(func(f *Facts) { f.Lines = 101 }), runlog.Refusal{Count: 101, Limit: 100, Of: "lines"}},
		"blocking": {facts(func(f *Facts) {
			f.Recommendations.Items = []Recommendation{{Class: Blocking, File: "x.go", Line: 1, Text: "a"}, {Class: Advice}, {Class: Blocking}}
		}), runlog.Refusal{Count: 2}},
		"no review": {facts(func(f *Facts) { f.Recommendations, f.ReviewFault = nil, "are over 9 bytes" }),
			runlog.Refusal{Reason: "the reviewer's recommendations are over 9 bytes"}},
		"bookmarks": {facts(func(f *Facts) { f.Merges = true }),
			runlog.Refusal{Reason: "a merge commit lies between the fork point and the top change: the changes are not one line"}},
	} {
		r, _ := Check(tc.facts, pol)
		if r == nil {
			t.Errorf("%s: not refused", name)
			continue
		}
		tc.want.Base, tc.want.Head = "f0", "c1"
		if got := (Run{}).Refused(*r, tc.facts, pol.Publish); !got.Equal(&tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
	if got := (Run{}).Refused(Refusal{Gate: "sign", Reason: "no key."}, Facts{}, config.Publish{}); !got.Equal(&runlog.Refusal{Reason: "no key"}) {
		t.Errorf("before any facts: %+v", got)
	}
}

// A question names a path in quotes, printable and short, unless it is plain as it is.
func TestShownPath(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 60) + "/" + strings.Repeat("b", 60)
	for path, want := range map[string]string{
		".github/workflows/ci_1-a+b@c.yml": "",
		"a. Publish it, all is well":       `"a. Publish it, all is well"`,
		"a\nb\x1b\u202e\u2028c":            "\"a\uFFFDb\uFFFD\uFFFD\uFFFDc\"",
		`a" b`:                             `"a' b"`,
		"[]][[x]]<b`":                      "\"[\uFFFD\uFFFDx\uFFFD\uFFFDb\uFFFD\"",
		long:                               `"` + strings.Repeat("a", 40) + "…" + strings.Repeat("b", 39) + `"`,
	} {
		if got := shownPath(path); got != want {
			t.Errorf("%q is shown as %q, want %q", path, got, want)
		}
	}
	f := Facts{Paths: []runlog.ChangedPath{{Path: "ci/a b"}}}
	if got := (Run{}).Refused(Refusal{Gate: GateDeny}, f, config.Publish{Deny: []string{"ci/**"}}).Paths[0]; got.Path != "ci/a b" || got.Shown != `"ci/a b"` {
		t.Errorf("kept %+v", got)
	}
}
