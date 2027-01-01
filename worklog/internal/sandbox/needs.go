package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// launchShell is the interpreter named by the #! line of the launch scripts quartermaster writes
// (agy-phantom and a bare-host run's token wrapper).
const launchShell = "/bin/sh"

// launchScript is a script quartermaster generates for a launch, by its name (as errors name it)
// and its interpreter (from its #! line).
type launchScript struct {
	name        string
	interpreter string
}

// playpenScripts are the generated scripts a playpen launch of harness kind runs inside the boundary.
func playpenScripts(kind string) []launchScript {
	if kind == quota.KindAntigravity {
		return []launchScript{{name: wrapperName, interpreter: launchShell}}
	}
	return nil
}

// scriptGrants is what a playpen launch grants for a generated script's interpreter whose storeNeed
// is n, and whether those grants are complete. A path under systemDirs needs no grant of its own
// (playpen's floor covers it); one in the nix store needs its whole closure, so an unknown closure
// grants nothing and is incomplete; any other resolved path is granted as itself; an unresolved path
// is incomplete.
func scriptGrants(n storeNeed) (paths []string, complete bool) {
	switch {
	case n.real == "":
		return nil, false
	case n.inStore():
		if n.unknown != nil {
			return nil, false
		}
		return n.paths, true
	case under(n.real, systemDirs):
		return nil, true
	default:
		return []string{n.real}, true
	}
}

// storeDir holds nix's store paths, each a name of its own.
const storeDir = "/nix/store/"

// storeWait bounds a question to a nix store: one that hangs is one that does not answer.
const storeWait = 30 * time.Second

// storeNeed is what a path of a launch, its program's or one of its toolchain, needs of the nix store.
type storeNeed struct {
	real    string   // the path with no link in it, "" when nothing is there
	paths   []string // the closure of the store path it leads into, that one included; none for a path in no store
	unknown error    // why the closure is not known, for one in the store
}

func (n storeNeed) inStore() bool { return strings.HasPrefix(n.real, storeDir) }

// errNoNix is a machine whose table declares no nix.
var errNoNix = errors.New("the machine declares no nix")

// storeNeeds says what a path on p's machine needs of the nix store there (storeNeed). With noNix the store is not asked, nor
// is it again once it has hung, so that a caller with many paths waits for it once.
func (p Playpen) storeNeeds(ctx context.Context, noNix bool) func(path string) (storeNeed, error) {
	var silent error
	if noNix {
		silent = errNoNix
	}
	return func(path string) (storeNeed, error) {
		n, err := p.storeNeed(ctx, path, silent)
		if errors.Is(n.unknown, context.DeadlineExceeded) {
			silent = n.unknown
		}
		return n, err
	}
}

// storeNeed is what path on p's machine needs of the nix store there, links followed. The store is asked once for each of
// its paths, whose closure never changes, and the answer is kept with the devshells' (Dir). silent is why it is not
// to be asked, nil when it is. The error is of a machine that does not answer, or of ctx.
func (p Playpen) storeNeed(ctx context.Context, path string, silent error) (storeNeed, error) {
	m := p.machine()
	real, err := machine.RealPath(ctx, m, path)
	if errors.Is(err, fs.ErrNotExist) {
		return storeNeed{}, nil // nothing is there, which is for others to say
	}
	if err != nil {
		return storeNeed{}, err
	}
	out := storeNeed{real: real}
	if !out.inStore() {
		return out, nil
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(real, storeDir), "/")
	cache := ""
	if p.Dir != "" {
		cache = filepath.Join(p.Dir, "closures", "+program", name+".json") // no owner's name has a +
		if c, err := p.kept(ctx, cache); err == nil && c.Out == storeDir+name {
			out.paths = c.Paths
			return out, nil
		}
	}
	if silent != nil {
		out.unknown = silent
		return out, nil
	}
	asking, cancel := context.WithTimeout(ctx, storeWait)
	defer cancel()
	list, err := p.run(asking, "nix", p.Nix, "", "path-info", "--quiet", "-r", storeDir+name)
	if ctx.Err() != nil || errors.Is(err, machine.ErrNotReachable) {
		return storeNeed{}, errors.Join(err, ctx.Err())
	}
	c := closureOf{Out: storeDir + name, Paths: strings.Fields(list)}
	if err == nil && !slices.Contains(c.Paths, c.Out) {
		err = errors.New("nix does not list " + c.Out + " in its own closure")
	}
	if err != nil {
		out.unknown = err
		return out, nil
	}
	out.paths = c.Paths
	if cache != "" {
		_ = p.keep(ctx, cache, c) // it is asked again
	}
	return out, nil
}

// systemDirs are where playpen's floor may lie: what a script runs there is never said to be refused.
var systemDirs = []string{"/bin", "/sbin", "/usr", "/lib", "/lib64", "/System", "/Library"}

// under reports whether path is one of dirs, or in one.
func under(path string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool {
		return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
	})
}

// shebang is what a script starts with, and scriptHead how much of a program is read to find what it runs.
const (
	shebang    = "#!"
	scriptHead = 32 << 10
)

// scriptRuns is what the program that starts with head is sure to run, by absolute path: none for one that is no script,
// else its interpreter, and what a shell's last command, `exec <path> …`, becomes, as in the wrappers nixpkgs makes. It is not
// told of a script that does anything before but set variables, which may never come to it, nor of a path that the shell expands.
func scriptRuns(head []byte) []string {
	first, body, _ := strings.Cut(string(head), "\n")
	line, ok := strings.CutPrefix(first, shebang)
	words := strings.Fields(line)
	if !ok || len(words) == 0 || !path.IsAbs(words[0]) {
		return nil
	}
	out := words[:1:1]
	shell := slices.ContainsFunc(words, func(w string) bool {
		return slices.Contains([]string{"sh", "bash", "dash", "zsh", "ksh"}, path.Base(w))
	})
	if shell && len(head) < scriptHead {
		if target := execed(body); path.IsAbs(target) {
			out = append(out, target)
		}
	}
	return out
}

// execed is the program that a shell's script becomes by a plain exec, its last command, after ones that only set
// variables; "" for any other, and for a script that is not read as bash, whose grammar holds that of sh.
func execed(script string) string {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil || len(file.Stmts) == 0 || startsOthers(file) {
		return ""
	}
	before, last := file.Stmts[:len(file.Stmts)-1], file.Stmts[len(file.Stmts)-1]
	call, ok := last.Cmd.(*syntax.CallExpr)
	if !ok || !plain(last) || len(call.Args) == 0 || call.Args[0].Lit() != "exec" ||
		slices.ContainsFunc(before, func(s *syntax.Stmt) bool { return !sets(s) }) {
		return ""
	}
	options := true
	for i := 1; i < len(call.Args); i++ {
		text, ok := literal(call.Args[i])
		switch {
		case !ok:
			return ""
		case options && text == "--":
			options = false
		case options && strings.HasPrefix(text, "-"):
			if strings.HasSuffix(text, "a") {
				i++ // the name the program is given
			}
		default:
			return text
		}
	}
	return ""
}

// startsOthers reports whether the script runs a command inside a word, which may fail and end it.
func startsOthers(file *syntax.File) (found bool) {
	syntax.Walk(file, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			found = true
		}
		return !found
	})
	return found
}

// plain reports whether the shell runs s itself and waits for it, its result as it is.
func plain(s *syntax.Stmt) bool {
	return !s.Negated && !s.Background && !s.Coprocess && !s.Disown
}

// sets reports whether s only sets variables or options of the shell.
func sets(s *syntax.Stmt) bool {
	if !plain(s) || len(s.Redirs) > 0 {
		return false
	}
	switch c := s.Cmd.(type) {
	case *syntax.DeclClause: // export and its like
		return true
	case *syntax.CallExpr:
		return len(c.Args) == 0 || slices.Contains([]string{"set", "unset"}, c.Args[0].Lit())
	}
	return false
}

// literal is the text of w, its quotes removed; false when the shell makes something else of it, by a variable or a pattern.
func literal(w *syntax.Word) (string, bool) {
	for _, part := range w.Parts {
		switch part := part.(type) {
		case *syntax.SglQuoted:
		case *syntax.Lit:
			if strings.ContainsAny(part.Value, "*?[{~") {
				return "", false
			}
		case *syntax.DblQuoted:
			if slices.ContainsFunc(part.Parts, func(in syntax.WordPart) bool { _, ok := in.(*syntax.Lit); return !ok }) {
				return "", false
			}
		default:
			return "", false
		}
	}
	text, err := expand.Literal(nil, w)
	return text, err == nil
}
