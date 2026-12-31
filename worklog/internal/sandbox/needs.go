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

	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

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
// variables; "" for any other.
func execed(script string) string {
	commands := simpleCommands(script)
	if len(commands) == 0 {
		return ""
	}
	words := commands[len(commands)-1]
	if words[0] != (word{text: "exec"}) || slices.ContainsFunc(commands[:len(commands)-1], func(c []word) bool { return !sets(c) }) {
		return ""
	}
	for i := 1; i < len(words); i++ {
		w := words[i]
		switch {
		case w.text == "--" && i+1 < len(words):
			w = words[i+1]
		case strings.HasPrefix(w.text, "-") && !w.expands:
			if strings.HasSuffix(w.text, "a") {
				i++ // the name the program is given
			}
			continue
		}
		if w.expands {
			return ""
		}
		return w.text
	}
	return ""
}

// word is a word of a shell's command, its quotes removed. expands is set when the shell makes something else of it, by
// a variable, a pattern or a redirection.
type word struct {
	text    string
	expands bool
}

// sets reports whether a command only sets variables or options of the shell.
func sets(command []word) bool {
	if slices.Contains([]string{"export", "unset", "set"}, command[0].text) {
		return true
	}
	return !slices.ContainsFunc(command, func(w word) bool { return strings.Index(w.text, "=") <= 0 })
}

// simpleCommands is the words of each command of a script that has one a line, lines that a backslash or a quote continues
// being one; none for a script with a list, a pipeline, a subshell or an open quote.
func simpleCommands(script string) [][]word {
	var all [][]word
	var line []word
	var w *word
	in := func() *word {
		if w == nil {
			w = &word{}
		}
		return w
	}
	endWord := func() {
		if w != nil {
			line = append(line, *w)
		}
		w = nil
	}
	endLine := func() {
		endWord()
		if len(line) > 0 {
			all = append(all, line)
		}
		line = nil
	}
	quote := byte(0)
	for i := 0; i < len(script); i++ {
		c := script[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				in().text += string(c)
			}
		case c == '\\' && i+1 < len(script):
			i++
			switch next := script[i]; {
			case next == '\n':
			case quote == '"' && !strings.ContainsRune("$`\"\\", rune(next)):
				in().text += `\` + string(next)
			default:
				in().text += string(next)
			}
		case c == '"' && quote == '"':
			quote = 0
		case c == '$' || c == '`':
			in().expands = true
		case quote == '"':
			in().text += string(c)
		case c == '"' || c == '\'':
			in()
			quote = c
		case c == '\n':
			endLine()
		case c == ' ' || c == '\t':
			endWord()
		case c == '#' && w == nil:
			for i+1 < len(script) && script[i+1] != '\n' {
				i++
			}
		case strings.IndexByte(";&|()", c) >= 0:
			return nil
		case strings.IndexByte("*?[~<>{", c) >= 0:
			in().expands = true
		default:
			in().text += string(c)
		}
	}
	if quote != 0 {
		return nil
	}
	endLine()
	return all
}
