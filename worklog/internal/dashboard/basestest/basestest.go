// Package basestest evaluates the expressions the dashboard generates for Obsidian's Bases (a
// tokenizer and a parser), so that a test can check the generated base's views and formulas
// against viewtest's table and say what Obsidian would show. It knows the part of the language
// the generator emits and refuses anything else, wherever it stands in an expression, so that no
// formula passes unread. For tests only.
//
// The semantics are those of https://obsidian.md/help/bases/syntax and
// https://obsidian.md/help/bases/functions. Where these are silent it takes JavaScript's, which the
// latter says functions follow: the operators' precedence, `&&`, `||` and `if()` evaluating no more
// than they need, and an absent property being equal to nothing but another. What neither settles
// is refused when it is met: a function of an absent value (but isEmpty), an operand that is not of
// the operator's type, an escape in a string.
package basestest

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// A value is nil for an absent property, a bool, a float64, a string, or one of these.
type (
	// Date is a date as written, "mtime" for a file's last change.
	Date string
	// Link is what link() and asLink() give.
	Link struct{ Target, Display string }
	// Note is a file of the vault: its path from the root, and its properties.
	Note struct {
		Path  string
		Props map[string]any
	}
	object map[string]any
	list   []any
)

// Env is what an expression is evaluated in.
type Env struct {
	File     Note            // the note a row is of
	This     Note            // the note that embeds the base
	Files    map[string]Note // the notes file() finds, by path
	Formulas map[string]Expr // the base's formulas

	value *any // in map(), the element at hand
}

// Expr is a parsed expression.
type Expr struct{ eval node }

// node is a part of an expression. It fails, and so does the parser, by a panic with a refusal,
// which Eval and Parse return as an error.
type node func(Env) any

type refusal struct{ error }

func refuse(format string, args ...any) { panic(refusal{fmt.Errorf(format, args...)}) }

func catch(err *error) {
	switch r := recover().(type) {
	case nil:
	case refusal:
		*err = r.error
	default:
		panic(r)
	}
}

// Parse reads src, a filter or a formula.
func Parse(src string) (e Expr, err error) {
	defer catch(&err)
	p := &parser{toks: scan(src)}
	e.eval = p.binary(0)
	if t := p.next(); t.kind != end {
		refuse("unexpected %q in %s", t.text, src)
	}
	return e, nil
}

// Eval is the value of e in env.
func (e Expr) Eval(env Env) (v any, err error) {
	defer catch(&err)
	return e.eval(env), nil
}

// Holds is e as a filter, which must give a boolean.
func (e Expr) Holds(env Env) (yes bool, err error) {
	defer catch(&err)
	return e.eval.holds(env), nil
}

func (n node) holds(env Env) bool { return as[bool]("a condition", n(env)) }

// as is v as a T, for the operation of.
func as[T any](of string, v any) T {
	t, ok := v.(T)
	if !ok {
		refuse("%s: %#v is not a %T", of, v, t)
	}
	return t
}

type kind int

const (
	end kind = iota
	name
	number
	text
	symbol
)

type token struct {
	kind kind
	text string
}

// symbols are the operators and the punctuation, one that starts with another before it. Any other,
// such as `<`, `-` or `=`, is an unknown operator.
var symbols = []string{"==", "!=", "&&", "||", ">", "!", "+", "(", ")", "[", "]", ",", "."}

func scan(src string) (toks []token) {
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	letter := func(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	for i := 0; i < len(src); {
		start := i
		switch c := src[i]; {
		case c == ' ':
			i++
		case c == '"':
			s, _, closed := strings.Cut(src[i+1:], `"`)
			if !closed || strings.Contains(s, `\`) {
				refuse("a string with an escape or no end: %s", src[i:])
			}
			toks, i = append(toks, token{text, s}), i+len(s)+2
		case digit(c):
			for i < len(src) && digit(src[i]) {
				i++
			}
			toks = append(toks, token{number, src[start:i]})
		case letter(c):
			for i < len(src) && (letter(src[i]) || digit(src[i])) {
				i++
			}
			toks = append(toks, token{name, src[start:i]})
		default:
			at := slices.IndexFunc(symbols, func(s string) bool { return strings.HasPrefix(src[i:], s) })
			if at < 0 {
				refuse("unknown operator at %s", src[i:])
			}
			toks, i = append(toks, token{symbol, symbols[at]}), i+len(symbols[at])
		}
	}
	return toks
}

type parser struct{ toks []token }

func (p *parser) next() (t token) {
	if len(p.toks) > 0 {
		t, p.toks = p.toks[0], p.toks[1:]
	}
	return t
}

func (p *parser) at(s string) bool { return len(p.toks) > 0 && p.toks[0] == token{symbol, s} }

func (p *parser) eat(s string) bool {
	if !p.at(s) {
		return false
	}
	p.next()
	return true
}

func (p *parser) want(s string) {
	if t := p.next(); t != (token{symbol, s}) {
		refuse("want %q, have %q", s, t.text)
	}
}

// levels are the binary operators, the loosest first.
var levels = [][]string{{"||"}, {"&&"}, {"==", "!="}, {">"}, {"+"}}

func (p *parser) binary(level int) node {
	if level == len(levels) {
		return p.unary()
	}
	left := p.binary(level + 1)
	for {
		at := slices.IndexFunc(levels[level], p.at)
		if at < 0 {
			return left
		}
		p.next()
		left = operation(levels[level][at], left, p.binary(level+1))
	}
}

func operation(op string, l, r node) node {
	switch op {
	case "||":
		return func(env Env) any { return l.holds(env) || r.holds(env) }
	case "&&":
		return func(env Env) any { return l.holds(env) && r.holds(env) }
	case "==":
		return func(env Env) any { return equal(l(env), r(env)) }
	case "!=":
		return func(env Env) any { return !equal(l(env), r(env)) }
	case ">":
		return func(env Env) any { return as[float64](op, l(env)) > as[float64](op, r(env)) }
	default: // "+", the one left of levels
		return func(env Env) any { return as[string](op, l(env)) + as[string](op, r(env)) }
	}
}

func equal(l, r any) bool {
	if l == nil || r == nil {
		return l == nil && r == nil
	}
	switch l.(type) {
	case bool, float64, string, Date:
		if fmt.Sprintf("%T", l) == fmt.Sprintf("%T", r) {
			return l == r
		}
	}
	refuse("comparing %#v with %#v", l, r)
	return false
}

func (p *parser) unary() node {
	if p.eat("!") {
		of := p.unary()
		return func(env Env) any { return !of.holds(env) }
	}
	return p.postfix(p.primary())
}

func (p *parser) postfix(of node) node {
	switch {
	case p.eat("["):
		key := p.binary(0)
		p.want("]")
		return p.postfix(func(env Env) any {
			o, k := as[object]("[]", of(env)), key(env)
			if k == nil { // no property has no name
				return nil
			}
			return o[as[string]("[]", k)]
		})
	case p.eat("."):
		n := p.next().text
		if p.eat("(") {
			return p.postfix(p.call("."+n, of))
		}
		field, ok := fields[n]
		if !ok {
			refuse("unknown field .%s", n)
		}
		return p.postfix(func(env Env) any { return field(as[Note]("."+n, of(env))) })
	}
	return of
}

func (p *parser) primary() node {
	t := p.next()
	switch {
	case t == token{symbol, "("}:
		e := p.binary(0)
		p.want(")")
		return e
	case t.kind == text:
		return func(Env) any { return t.text }
	case t.kind == number:
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			refuse("%w", err)
		}
		return func(Env) any { return f }
	case t.kind != name:
		refuse("unexpected %q", t.text)
	case p.eat("("):
		return p.call(t.text)
	}
	switch t.text {
	case "true", "false":
		return func(Env) any { return t.text == "true" }
	case "null", "note":
		refuse("unknown name %s", t.text)
	case "file":
		return func(env Env) any { return env.File }
	case "this":
		n := p.property(t.text)
		return func(env Env) any { return env.This.Props[n] }
	case "formula":
		n := p.property(t.text)
		return func(env Env) any {
			f, ok := env.Formulas[n]
			if !ok {
				refuse("no formula %s", n)
			}
			return f.eval(env)
		}
	}
	return func(env Env) any {
		if t.text == "value" && env.value != nil {
			return *env.value
		}
		return env.File.Props[t.text]
	}
}

// property is the name after `of.`. What `this` has beside its note's properties is unknown.
func (p *parser) property(of string) string {
	p.want(".")
	n := p.next()
	if n.kind != name || of == "this" && n.text == "file" || p.at("(") {
		refuse("%s.%s is no property", of, n.text)
	}
	return n.text
}

// call is the function of, whose arguments follow; a method's first is what it is called on.
func (p *parser) call(of string, args ...node) node {
	for first := true; !p.eat(")"); first = false {
		if !first {
			p.want(",")
		}
		args = append(args, p.binary(0))
	}
	if of == "if" && len(args) == 3 {
		return func(env Env) any {
			if args[0].holds(env) {
				return args[1](env)
			}
			return args[2](env)
		}
	}
	if of == ".map" && len(args) == 2 {
		return func(env Env) any {
			var out list
			for _, v := range as[list]("map()", args[0](env)) {
				in := env
				in.value = &v
				out = append(out, args[1](in))
			}
			return out
		}
	}
	f, ok := functions[of]
	if !ok {
		refuse("unknown function %s() of %d arguments", of, len(args))
	}
	if len(args) < f.least || len(args) > f.most {
		refuse("%s() of %d arguments", of, len(args))
	}
	return func(env Env) any {
		in := make([]any, len(args))
		for i, a := range args {
			in[i] = a(env)
		}
		return f.call(env, in)
	}
}

var fields = map[string]func(Note) any{
	"properties": func(n Note) any { return object(n.Props) },
	"mtime":      func(Note) any { return Date("mtime") },
}

// functions are the global ones, but if(), and those of a value.
var functions = map[string]struct {
	least, most int
	call        func(env Env, args []any) any
}{
	"link": {2, 2, func(_ Env, a []any) any { return Link{as[string]("link()", a[0]), as[string]("link()", a[1])} }},
	"date": {1, 1, func(_ Env, a []any) any {
		if d, ok := a[0].(Date); ok { // a property may be one already
			return d
		}
		return Date(as[string]("date()", a[0]))
	}},
	"file": {1, 1, func(env Env, a []any) any {
		n, ok := env.Files[as[string]("file()", a[0])]
		if !ok {
			refuse("no file %s", a[0])
		}
		return n
	}},
	".isEmpty": {1, 1, func(_ Env, a []any) any {
		switch a[0].(type) {
		case nil, string:
			return a[0] == nil || a[0] == ""
		case float64, Date:
			return false
		case object:
			return len(a[0].(object)) == 0
		}
		refuse("isEmpty() of %#v", a[0])
		return nil
	}},
	".startsWith": {2, 2, func(_ Env, a []any) any {
		return strings.HasPrefix(as[string]("startsWith()", a[0]), as[string]("startsWith()", a[1]))
	}},
	".lower": {1, 1, func(_ Env, a []any) any { return strings.ToLower(as[string]("lower()", a[0])) }},
	".replace": {3, 3, func(_ Env, a []any) any {
		return strings.ReplaceAll(as[string]("replace()", a[0]), as[string]("replace()", a[1]), as[string]("replace()", a[2]))
	}},
	".toString": {1, 1, func(_ Env, a []any) any {
		return strconv.FormatFloat(as[float64]("toString()", a[0]), 'f', -1, 64)
	}},
	".join": {2, 2, func(_ Env, a []any) any {
		var out []string
		for _, v := range as[list]("join()", a[0]) {
			out = append(out, as[string]("join()", v))
		}
		return strings.Join(out, as[string]("join()", a[1]))
	}},
	".relative": {1, 1, func(_ Env, a []any) any { return "since " + string(as[Date]("relative()", a[0])) }},
	".inFolder": {2, 2, func(_ Env, a []any) any {
		return strings.HasPrefix(as[Note]("inFolder()", a[0]).Path, as[string]("inFolder()", a[1])+"/")
	}},
	".asLink": {1, 2, func(_ Env, a []any) any {
		l := Link{Target: as[Note]("asLink()", a[0]).Path}
		if len(a) == 2 {
			l.Display = as[string]("asLink()", a[1])
		}
		return l
	}},
}
