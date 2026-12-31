package basestest

import (
	"strings"
	"testing"
)

const front = "---\nstate: TODO\nnext: 2\nblocked: true\nclosed: 2026-12-20\nempty:\nblank: ''\nrepo: o/off\nlinks: [a]\npr: o/r#7\nmap: {n: 2, l: [{p: a}, {p: b}]}\n---\nbody\n"

func env(t *testing.T) Env {
	t.Helper()
	props, err := Properties(front)
	if err != nil {
		t.Fatal(err)
	}
	rank, err := Parse("if(next.isEmpty(), 0, 4)")
	if err != nil {
		t.Fatal(err)
	}
	return Env{
		File:     Note{Path: "items/a.md", Props: props},
		This:     Note{Path: "2026-12-20.md", Props: map[string]any{"date": Date("2026-12-20")}},
		Files:    map[string]Note{"Projects.md": {Props: map[string]any{"o/off": false}}},
		Formulas: map[string]Expr{"rank": rank},
	}
}

func TestEval(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]any{
		`state == "TODO"`: true, `state != "TODO"`: false, `next == 2`: true, `blocked == true`: true,
		// An absent property, one with no value and an empty string.
		`none == "x"`: false, `none != "x"`: true, `none == true`: false, `none.isEmpty()`: true,
		`empty.isEmpty()`: true, `blank.isEmpty()`: true, `next.isEmpty()`: false, `closed.isEmpty()`: false,
		// Precedence: + over >, > over ==, == over &&, && over ||, and ! over all.
		`true || true && false`: true, `(true || true) && false`: false, `!false && false`: false, `!(false && false)`: true,
		`"a" + "b" == "ab"`: true, `2 > 1 == true`: true, `state == "DONE" || blocked == true`: true,
		// What is not needed is not evaluated.
		`none.isEmpty() || none.startsWith("x")`: true, `none.isEmpty() == false && none.startsWith("x")`: false,
		`if(none.isEmpty(), "", none.startsWith("x"))`: "",
		`state.startsWith("TO")`:                       true,
		`state.lower()`:                                "todo",
		`pr.replace("#", "/pull/")`:                    "o/r/pull/7",
		`link("u" + "v", "w")`:                         Link{"uv", "w"},
		`file.asLink()`:                                Link{Target: "items/a.md"},
		`file.asLink("A")`:                             Link{"items/a.md", "A"},
		`file.inFolder("items")`:                       true, `file.inFolder("item")`: false,
		`file("Projects.md").properties[repo] != false`: false, `file("Projects.md").properties[none] != false`: true,
		`file.mtime.relative()`: "since mtime", `date("2026-12-20").relative()`: "since 2026-12-20", `date(closed).relative()`: "since 2026-12-20",
		`closed == this.date`: true, `none == this.date`: false, `this.none.isEmpty()`: true,
		// A mapping, a list, and what map() binds.
		`map.isEmpty()`: false, `map["n"].toString() + "!"`: "2!", `map["none"].isEmpty()`: true,
		`map["l"].map(value["p"] + "-").join(", ")`: "a-, b-", `value.isEmpty()`: true,
		`formula.rank > 3`: true, `formula.rank > 4`: false,
	} {
		e, err := Parse(src)
		if err != nil {
			t.Error(err)
			continue
		}
		if got, err := e.Eval(env(t)); err != nil || got != want {
			t.Errorf("%s is %#v (%v), want %#v", src, got, err, want)
		}
	}
}

// What the evaluator does not know is refused before anything is evaluated, in a branch that would
// not be too.
func TestParseRefuses(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{
		`state < "a"`: "unknown operator", `next >= 2`: "unknown operator", `next - 1`: "unknown operator", `next * 2`: "unknown operator",
		`state = "TODO"`: "unknown operator", `state & true`: "unknown operator", `state == 'TODO'`: "unknown operator", `/a/`: "unknown operator",
		`now()`: "unknown function now()", `if(true, 1, now())`: "unknown function now()", `true || state.title() == "a"`: "unknown function .title()",
		`file.name`: "unknown field .name", `state.length`: "unknown field .length", `this.file.name`: "no property", `null`: "unknown name",
		`formula.a()`: "no property", `this`: "want", `"a`: "no end", `"a\"b"`: "escape", ``: "unexpected", `(state`: "want", `state state`: "unexpected",
		`if(true, 1)`: "arguments", `link("a")`: "arguments", `state.isEmpty(1)`: "arguments", `state.startsWith()`: "arguments", `link("a" "b")`: "want",
	} {
		if _, err := Parse(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", src, err, want)
		}
	}
}

// What the documentation does not settle, or a type an operation does not take, is an error.
func TestEvalRefuses(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`none.startsWith("x")`, `none.replace("a", "b")`, `next.startsWith("2")`, `none.lower()`, `"a" + none`, `"a" + next`, `state > 1`,
		`links == "a"`, `links == links`, `links.isEmpty()`, `blocked.isEmpty()`, `state == 1`, `closed == "2026-12-20"`, `state || true`, `!state`, `if(state, 1, 2)`,
		`formula.none`, `file("Other.md")`, `state.relative()`, `state.inFolder("a")`, `state.mtime`, `state["a"]`, `link(none, "a")`,
		`links.map(value + 1)`, `map["l"].join(", ")`, `state.map(value)`, `state.toString()`, `none["a"]`,
	} {
		e, err := Parse(src)
		if err != nil {
			t.Error(err)
			continue
		}
		if v, err := e.Eval(env(t)); err == nil {
			t.Errorf("%s is %#v, want an error", src, v)
		}
	}
}
