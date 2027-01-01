// Package rextest is a fake rex for the tests of the packages that drive it: sessions of
// blocks, answered through rex's CLI as package rex calls it. One fake answers both in process,
// as a rex.Runner, and on disk, as the executable a test hands where a path to rex goes. With a
// Home, its `run` and `cp` act for real, on this disk.
//
// The executable is a shell script that hands each call to the test process through a FIFO in
// the fake's directory, and prints the answer it gets back: a test binary started per call
// would cost a second under -race on macOS.
package rextest

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// script is the executable's body: it opens a FIFO of its own for the answer's exit status, sends its
// FIFO's path, its argument count and its arguments, each NUL-terminated, down the fake's
// request FIFO, then prints the answer the fake wrote beside its FIFO.
const script = `d=%s
r="$d/answer.$$"
mkfifo "$r" || exit 3
exec 3<>"$r"
printf '%%s\0' "$r" "$#" "$@" > "$d/requests"
read -r code <&3
exec 3<&-
cat "$r.out"
cat "$r.err" >&2
rm -f "$r" "$r.out" "$r.err"
exit "$code"
`

// quit is the request that stops a fake's server.
const quit = "quit"

// State is everything the fake knows: the sessions, and how the test steers it.
type State struct {
	Sessions []Session
	// Fail makes a call fail, keyed by its name as Calls logs it, as session.list or window new,
	// or by start or prompt for a paste that starts an agent in a shell or prompts one. The value
	// is what the call writes to standard error; "" is "<key> failed".
	Fail map[string]string
	// Execs maps a program word typed into a shell to the process that then holds its foreground,
	// for a wrapper that execs another: `agy` to `antigravity`. A word it lacks runs as itself.
	Execs map[string]string
	// Apps maps a program word typed into a shell to the app its program_status record carries,
	// for a sandbox supervisor whose foreground is not the agent it runs: `playpen` to
	// `claude-code`. A word it lacks reports no app.
	Apps map[string]string
	// Exits maps a word of a command line typed into a shell, its program or a flag, to the screen
	// the program leaves as it exits at once, as a refused launch does: the pane keeps its shell. Set before a start's Fail, as rex sees one.
	Exits map[string]string
	// StartReports maps a program word typed into a shell to the statuses its program_status calls
	// report in order once started, each as a new report; the last one stays once the list ends.
	// A program it lacks reports idle at once.
	StartReports map[string][]string
	// PromptReports maps a foreground process name to the statuses its program_status calls report
	// in order after a prompt paste, each as a new report (an empty list emits no new report).
	// A program it lacks reports done at once.
	PromptReports map[string][]string
	// OnStart is written when a paste starts an agent: a change the test makes while it starts.
	OnStart *File
	// OnPrompt copies a file when a paste prompts an agent, as it is at that moment: how a test
	// sees what a tool had written before rex was told to type.
	OnPrompt *Copy
	// Next numbers the next session `new` makes, as w<Next>, and the next window and block
	// `window new` makes, as t<Next> and p<Next>. Zero is 9.
	Next int
	// Focused is the pane with focus, and History the panes it had before, the latest last: a
	// focus call pushes the one it leaves, and focus_history.reverse pops. Both start empty.
	Focused string
	History []string
	// Home is the home directory of the server's machine, which stands in for it: `run` runs its
	// command for real, with Home as HOME and Path as PATH, and `cp` copies to and from it.
	// "" is a server that does neither.
	Home, Path string
}

// File is a file's path and its text.
type File struct{ Path, Text string }

// Copy is a file copied to another path: From, as it is, to To.
type Copy struct{ From, To string }

// Session is one rex session: a workspace.
type Session struct {
	ID, Label    string
	Blocks       []Block
	WindowLabels map[string]string // window_id -> label; updated by window new/run and tab-label
}

// Block is one block of a session, a pane, in its window, a tab.
type Block struct {
	ID, Window string
	Label      string // the agent's name; "" for none
	Cwd        string
	Kind       string   // the program in its foreground; "" for its shell
	App        string   // the app in program_status, as "claude-code"; "" omits it
	Status     string   // what Kind last reported; "" for nothing
	Reports    int      // how many reports rex recorded: a paste into an agent is one more by default; with StartReports or PromptReports set, each non-empty scripted status adds one when program_status is next called
	Screen     string   // its screen and scrollback, as `capture` prints them
	pending    []string // scripted statuses popped by successive program_status calls
}

// Agent adds a, its pane and tab ids as the fake's (Pane), to its workspace's session, which is
// added unlabelled when there is none.
func (s *State) Agent(a rex.Agent) {
	s.Pane(rex.Pane{ID: a.Pane, Workspace: a.Workspace, Tab: a.Tab, Cwd: a.Cwd, Kind: a.Kind, Status: a.Status})
	sess, b := s.find(a.Pane)
	s.Sessions[sess].Blocks[b].Label = a.Name
}

// Pane adds block p, of id `<session>/<block>` in tab `<session>/<window>`, to its workspace's
// session, which is added unlabelled when there is none. A Kind with no Status is a program that
// reports nothing.
func (s *State) Pane(p rex.Pane) {
	_, blk, _ := strings.Cut(p.ID, "/")
	_, win, _ := strings.Cut(p.Tab, "/")
	b := Block{ID: blk, Window: win, Cwd: p.Cwd, Kind: p.Kind, Status: p.Status}
	if p.Status != "" {
		b.Reports = 1
	}
	i := s.session(p.Workspace)
	if i < 0 {
		s.Sessions = append(s.Sessions, Session{ID: p.Workspace})
		i = len(s.Sessions) - 1
	}
	s.Sessions[i].Blocks = append(s.Sessions[i].Blocks, b)
}

// Workspace adds a session of id, labelled label, or labels the one there is.
func (s *State) Workspace(id, label string) {
	if i := s.session(id); i >= 0 {
		s.Sessions[i].Label = label
		return
	}
	s.Sessions = append(s.Sessions, Session{ID: id, Label: label})
}

// Block is the block of pane id, nil when there is none.
func (s *State) Block(id string) *Block {
	sess, b := s.find(id)
	if b < 0 {
		return nil
	}
	return &s.Sessions[sess].Blocks[b]
}

// TabLabel is the label of tab id (`<session>/<window>`), "" when there is none.
func (s *State) TabLabel(id string) string {
	sid, wid, _ := strings.Cut(id, "/")
	if i := s.session(sid); i >= 0 {
		return s.Sessions[i].WindowLabels[wid]
	}
	return ""
}

func setWindowLabel(sess *Session, win, label string) {
	if sess.WindowLabels == nil {
		sess.WindowLabels = map[string]string{}
	}
	sess.WindowLabels[win] = label
}

func (s *State) session(id string) int {
	return slices.IndexFunc(s.Sessions, func(x Session) bool { return x.ID == id })
}

// find is the session and the block of pane id, -1 for each not found.
func (s *State) find(id string) (sess, blk int) {
	sid, bid, _ := strings.Cut(id, "/")
	if sess = s.session(sid); sess < 0 {
		return -1, -1
	}
	return sess, slices.IndexFunc(s.Sessions[sess].Blocks, func(b Block) bool { return b.ID == bid })
}

// Fake is a fake rex.
type Fake struct {
	Bin string // its executable, for where a path to rex goes

	mu      sync.Mutex
	state   State
	calls   []string
	running map[string]*exec.Cmd // what `run` runs, by its pane id, which closing the pane or its tab ends
}

// New is a fake with no session, its executable written in a directory of its own and served
// until t ends.
func New(t *testing.T) *Fake {
	t.Helper()
	dir := t.TempDir()
	f := &Fake{Bin: filepath.Join(dir, "rex")}
	requests := filepath.Join(dir, "requests")
	if err := syscall.Mkfifo(requests, 0o600); err != nil {
		t.Fatal(err)
	}
	// Read and write, so opening it never blocks, and its reads never end while it is open.
	req, err := os.OpenFile(requests, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.serve(req)
	}()
	t.Cleanup(func() {
		_, _ = req.WriteString(quit + "\x00")
		<-done
		_ = req.Close()
	})
	if err := exectest.WriteScript(f.Bin, fmt.Sprintf(script, quote(dir))); err != nil {
		t.Fatal(err)
	}
	return f
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// serve answers the executable's requests from req until it reads quit or req fails.
func (f *Fake) serve(req *os.File) {
	r := bufio.NewReader(req)
	token := func() (string, error) {
		s, err := r.ReadString(0)
		return strings.TrimSuffix(s, "\x00"), err
	}
	for {
		answer, err := token()
		if err != nil || answer == quit {
			return
		}
		count, err := token()
		if err != nil {
			return
		}
		n, _ := strconv.Atoi(count)
		args := make([]string, n)
		for i := range args {
			if args[i], err = token(); err != nil {
				return
			}
		}
		out, err := f.call(context.Background(), args)
		code, stderr := 0, []byte(nil)
		if exit := (*rex.ExitError)(nil); errors.As(err, &exit) {
			out, code, stderr = exit.Stdout, cmp.Or(exit.Code, 1), exit.Stderr
		} else if err != nil {
			code, stderr = 3, []byte(err.Error()+"\n")
		}
		_ = os.WriteFile(answer+".out", out, 0o600)
		_ = os.WriteFile(answer+".err", stderr, 0o600)
		// Not blocking: a script that is gone has no reader, and its answer is dropped.
		if w, err := os.OpenFile(answer, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_, _ = fmt.Fprintln(w, code)
			_ = w.Close()
		}
	}
}

// Client is a rex client on f in process, which looks at a block every millisecond and settles
// after a millisecond.
func (f *Fake) Client() rex.Client {
	return rex.Client{Run: f.Run, Tick: time.Millisecond, Settle: time.Millisecond}
}

// Run answers one rex call, as a rex.Runner.
func (f *Fake) Run(ctx context.Context, args ...string) ([]byte, error) { return f.call(ctx, args) }

// Edit changes f's state through edit.
func (f *Fake) Edit(edit func(*State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(&f.state)
}

// Calls are the calls made so far, in order, one line each but for a paste's text:
//
//	session.list
//	session.list_blocks <session>
//	session.create <label>
//	process <pane>, program_status <pane>
//	label <pane> <name>
//	tab-label <tab> <label>
//	paste <pane> <text>
//	send-key <pane> <key>
//	capture <pane>
//	close <tab>
//	close-pane <pane>
//	focus <pane>
//	focus-back
//	new <label> <cwd>
//	window new <session> <label> <cwd>
//	window run <session> <label> <cwd> <argv, space-joined>
//	window once <the same>, for a tab that closes when argv exits
//	run <the pane it is beside> <argv, space-joined>
//	cp <source> <destination>
//
// One made on a server by name, with -S, starts with `-S <server> `.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Writes are Calls but the ones that only read, as one string, a newline after each.
func (f *Fake) Writes() string {
	var w strings.Builder
	for _, c := range f.Calls() {
		words := strings.Fields(c)
		if words[0] == "-S" {
			words = words[2:]
		}
		if name := words[0]; !slices.Contains(reads, name) {
			w.WriteString(c + "\n")
		}
	}
	return w.String()
}

// ClearCalls forgets the calls made so far.
func (f *Fake) ClearCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// reads are the calls that change nothing.
var reads = []string{"session.list", "session.list_blocks", "process", "program_status", "capture"}

// call answers args as rex would: its standard output, or a *rex.ExitError whose standard
// error ends as rex's CLI ends one, `(status=<n> code=<code>)`. Any other error is a call the
// fake does not know.
func (f *Fake) call(ctx context.Context, args []string) ([]byte, error) {
	c, err := parse(args)
	if err != nil {
		return nil, err
	}
	out, err := f.answer(c, args)
	if err != nil || c.name != "run" {
		return out, err
	}
	return f.wait(ctx, c, args, out)
}

// answer acts out c, whose arguments are args, and starts what a run runs.
func (f *Fake) answer(c call, args []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &f.state
	if c.name == "window run" && c.session == "" {
		// No -s: rex's selected session, the focused pane's, else the only one.
		if sid, _, ok := strings.Cut(s.Focused, "/"); ok {
			c.session = sid
		} else if len(s.Sessions) == 1 {
			c.session = s.Sessions[0].ID
		}
	}
	f.calls = append(f.calls, c.String())
	fail := func(key string) error {
		msg, ok := s.Fail[key]
		if !ok {
			return nil
		}
		if msg == "" {
			msg = key + " failed"
		}
		return &rex.ExitError{Args: args, Stderr: []byte(msg + "\n")}
	}
	if err := fail(c.name); err != nil {
		return nil, err
	}
	gone := func(code string) error {
		return &rex.ExitError{Args: args, Stderr: []byte("Error: " + c.name + " failed (status=404 code=" + code + ")\n")}
	}
	switch c.name {
	case "cp":
		return nil, f.copy(c, args)
	case "run":
		return f.start(c, args)
	}
	out, err := answer(s, c, gone, fail)
	if err == nil && (c.name == "close" || c.name == "close-pane") {
		for pane, cmd := range f.running { // what runs in a pane that is no more
			if s.Block(pane) == nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	}
	return out, err
}

// copy is `rex cp`, whose rules are cp's.
func (f *Fake) copy(c call, args []string) error {
	home := f.state.Home
	if home == "" {
		return errors.New("rextest: cp on a server with no Home")
	}
	there := func(path string) string {
		p, ok := strings.CutPrefix(path, ":")
		if ok && !filepath.IsAbs(p) {
			return filepath.Join(home, p)
		}
		return p
	}
	flags := "-fpH"
	if c.recursive {
		flags = "-fRpH"
	}
	if out, err := exec.Command("cp", flags, there(c.text), there(c.target)).CombinedOutput(); err != nil {
		return &rex.ExitError{Args: args, Code: 1, Stderr: out}
	}
	return nil
}

// start starts what c, a run, runs, in a process group and a pane of its own beside c's target, and is the answer rex
// gives before it waits.
func (f *Fake) start(c call, args []string) ([]byte, error) {
	s := &f.state
	beside := s.Block(c.session + "/" + c.target)
	if beside == nil {
		return nil, &rex.ExitError{Args: args, Code: 1, Stderr: []byte("Error: no block " + c.target + "\n")}
	}
	if s.Home == "" {
		return nil, errors.New("rextest: run on a server with no Home")
	}
	n := s.next()
	cmd := exec.Command(c.argv[0], c.argv[1:]...)
	cmd.Env, cmd.Dir = []string{"HOME=" + s.Home, "PATH=" + s.Path}, s.Home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	win, sess := beside.Window, &s.Sessions[s.session(c.session)]
	sess.Blocks = append(sess.Blocks, Block{ID: "p" + n, Window: win})
	if f.running == nil {
		f.running = map[string]*exec.Cmd{}
	}
	f.running[c.session+"/p"+n] = cmd
	return []byte(`{"window_id":"` + win + `","block_ids":["p` + n + `"]}`), nil
}

// wait waits for what c, a run whose answer is made, runs, whose pane then closes. When ctx ends
// first, rex is what ends: the pane stays, with what runs in it.
func (f *Fake) wait(ctx context.Context, c call, args []string, made []byte) ([]byte, error) {
	var in struct {
		Blocks []string `json:"block_ids"`
	}
	if err := json.Unmarshal(made, &in); err != nil {
		return nil, err
	}
	pane := c.session + "/" + in.Blocks[0]
	f.mu.Lock()
	cmd := f.running[pane]
	f.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.running, pane)
		if i := f.state.session(c.session); i >= 0 {
			sess := &f.state.Sessions[i]
			sess.Blocks = slices.DeleteFunc(sess.Blocks, func(b Block) bool { return b.ID == in.Blocks[0] })
		}
		done <- err
	}()
	select {
	case <-ctx.Done():
		return nil, &rex.ExitError{Args: args, Code: 137, Stdout: made}
	case err := <-done:
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			return nil, &rex.ExitError{Args: args, Code: max(exit.ExitCode(), 1), Stdout: made}
		}
		return made, err
	}
}

// next numbers the next session, window or block.
func (s *State) next() string {
	if s.Next == 0 {
		s.Next = 9
	}
	s.Next++
	return strconv.Itoa(s.Next - 1)
}

// answer acts out c on s.
func answer(s *State, c call, gone func(string) error, fail func(string) error) ([]byte, error) {
	switch c.name {
	case "session.list":
		type session struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		}
		r := struct {
			Sessions []session `json:"sessions"`
		}{Sessions: []session{}}
		for _, x := range s.Sessions {
			r.Sessions = append(r.Sessions, session{x.ID, x.Label})
		}
		return json.Marshal(r)
	case "focus-back":
		if len(s.History) == 0 {
			return []byte(`{"reversed":false}`), nil
		}
		last := s.History[len(s.History)-1]
		s.History, s.Focused = s.History[:len(s.History)-1], last
		sid, blk, _ := strings.Cut(last, "/")
		return json.Marshal(map[string]any{"reversed": true, "session_id": sid, "block_id": blk})
	case "session.create":
		id := "w" + s.next()
		s.Sessions = append(s.Sessions, Session{ID: id, Label: c.label})
		return json.Marshal(map[string]string{"session_id": id, "label": c.label})
	case "new":
		id := "w" + s.next()
		s.Sessions = append(s.Sessions, Session{ID: id, Label: c.label, Blocks: []Block{{ID: "p1", Window: "t1", Cwd: cmp.Or(c.cwd, s.Home)}}})
		return []byte(`{"session_id":"` + id + `","initial_windows":[{"window_id":"t1","block_ids":["p1"]}]}`), nil
	}
	i := s.session(c.session)
	if i < 0 {
		return nil, gone("session_not_found")
	}
	sess := &s.Sessions[i]
	switch c.name {
	case "session.list_blocks":
		type block struct {
			ID     string `json:"block_id"`
			Label  string `json:"label"`
			Window string `json:"window_id"`
		}
		r := struct {
			Blocks []block `json:"blocks"`
		}{Blocks: []block{}}
		for _, b := range sess.Blocks {
			r.Blocks = append(r.Blocks, block{b.ID, b.Label, b.Window})
		}
		return json.Marshal(r)
	case "window run":
		n := s.next()
		sess.Blocks = append(sess.Blocks, Block{ID: "p" + n, Window: "t" + n, Cwd: c.cwd, Label: c.label})
		setWindowLabel(sess, "t"+n, c.label)
		return []byte(`{"session_id":"` + sess.ID + `","block_ids":["p` + n + `"]}`), nil
	case "window new":
		n := s.next()
		sess.Blocks = append(sess.Blocks, Block{ID: "p" + n, Window: "t" + n, Cwd: c.cwd})
		setWindowLabel(sess, "t"+n, c.label)
		return []byte(`{"block_ids":["p` + n + `"]}`), nil
	case "tab-label":
		if !slices.ContainsFunc(sess.Blocks, func(b Block) bool { return b.Window == c.target }) {
			return nil, gone("not_found")
		}
		setWindowLabel(sess, c.target, c.text)
		return []byte(`{}`), nil
	case "close":
		kept := slices.DeleteFunc(slices.Clone(sess.Blocks), func(b Block) bool { return b.Window == c.target })
		if len(kept) == len(sess.Blocks) {
			return nil, gone("not_found")
		}
		sess.Blocks = kept
		delete(sess.WindowLabels, c.target)
		return []byte(`{}`), nil
	}
	j := slices.IndexFunc(sess.Blocks, func(b Block) bool { return b.ID == c.target })
	if j < 0 {
		return nil, gone("not_found")
	}
	b := &sess.Blocks[j]
	switch c.name {
	case "process":
		if b.Kind == "" {
			return json.Marshal(map[string]any{"child": proc{10, "login", ""}, "foreground": proc{11, "sh", b.Cwd},
				"ancestors": []proc{{10, "login", ""}}})
		}
		return json.Marshal(map[string]any{"child": proc{20, "login", ""}, "foreground": proc{22, b.Kind, b.Cwd},
			"ancestors": []proc{{21, "sh", ""}, {20, "login", ""}}})
	case "program_status":
		if len(b.pending) > 0 {
			b.Status, b.pending = b.pending[0], b.pending[1:]
			if b.Status != "" {
				b.Reports++
			}
		}
		if b.Status == "" {
			return []byte(`{"records":[]}`), nil
		}
		rec := map[string]any{"id": "", "state": b.Status,
			"owner": proc{22, b.Kind, ""}, "updated_at": "report " + strconv.Itoa(b.Reports)}
		if b.App != "" {
			rec["app"] = b.App
		}
		return json.Marshal(map[string]any{"records": []map[string]any{rec}})
	case "label":
		b.Label = c.text
	case "close-pane":
		sess.Blocks = slices.Delete(sess.Blocks, j, j+1)
	case "focus":
		if s.Focused != "" {
			s.History = append(s.History, s.Focused)
		}
		s.Focused = c.session + "/" + c.target
		return []byte(`{"revision":1}`), nil
	case "paste":
		if b.Kind == "" {
			for _, word := range strings.Fields(c.text) {
				if screen, ok := s.Exits[word]; ok {
					b.Screen += screen
					return nil, fail("start")
				}
			}
			if err := fail("start"); err != nil {
				return nil, err
			}
			if fields := strings.Fields(c.text); len(fields) > 0 {
				b.Kind, b.App = cmp.Or(s.Execs[fields[0]], fields[0]), s.Apps[fields[0]]
				if seq, ok := s.StartReports[fields[0]]; ok {
					b.Status, b.pending = "", slices.Clone(seq)
				} else {
					b.Status, b.Reports, b.pending = rex.Idle, b.Reports+1, nil
				}
			}
			if s.OnStart != nil {
				if err := os.WriteFile(s.OnStart.Path, []byte(s.OnStart.Text), 0o644); err != nil {
					return nil, err
				}
			}
		} else {
			if err := fail("prompt"); err != nil {
				return nil, err
			}
			if s.OnPrompt != nil {
				src, err := os.ReadFile(s.OnPrompt.From)
				if err != nil {
					return nil, err
				}
				if err := os.WriteFile(s.OnPrompt.To, src, 0o644); err != nil {
					return nil, err
				}
			}
			if seq, ok := s.PromptReports[b.Kind]; ok {
				b.pending = slices.Clone(seq)
			} else {
				b.Status, b.Reports, b.pending = rex.Done, b.Reports+1, nil
			}
		}
	case "capture":
		return []byte(b.Screen), nil
	}
	return []byte(`{}`), nil
}

type proc struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Cwd  string `json:"cwd,omitempty"`
}

// call is one rex call, as Calls logs it.
type call struct {
	name             string
	session, target  string // a block's or window's id, in session
	label, cwd, text string
	server           string // the one -S names
	recursive        bool
	keepOpen         bool     // of a tab with a program: it outlives it
	argv             []string // what run runs
}

func (c call) String() string {
	if c.server != "" {
		on := "-S " + c.server + " "
		c.server = ""
		return on + c.String()
	}
	pane := c.session + "/" + c.target
	switch c.name {
	case "session.list", "focus-back":
		return c.name
	case "session.list_blocks":
		return c.name + " " + c.session
	case "label", "tab-label", "paste":
		return c.name + " " + pane + " " + c.text
	case "send-key":
		return c.name + " " + pane + " " + c.text
	case "session.create":
		return "session.create " + c.label
	case "new":
		return "new " + c.label + " " + c.cwd
	case "window new":
		return "window new " + c.session + " " + c.label + " " + c.cwd
	case "run":
		return "run " + pane + " " + strings.Join(c.argv, " ")
	case "cp":
		return "cp " + c.text + " " + c.target
	case "window run":
		name := "window once "
		if c.keepOpen {
			name = "window run "
		}
		return name + c.session + " " + c.label + " " + c.cwd + " " + c.text
	}
	return c.name + " " + pane
}

// parse reads args as one of the calls package rex makes.
func parse(args []string) (call, error) {
	if len(args) > 2 && args[0] == "-S" {
		c, err := parse(args[2:])
		c.server = args[1]
		return c, err
	}
	bad := fmt.Errorf("rextest: unexpected rex %q", args)
	if len(args) == 0 {
		return call{}, bad
	}
	if args[0] == "api" {
		if len(args) != 4 || args[1] != "call" {
			return call{}, bad
		}
		var in struct {
			Session string `json:"session_id"`
			Block   string `json:"block_id"`
			Window  string `json:"window_id"`
			Method  string `json:"method"`
			Label   string `json:"label"`
			Event   struct {
				Type    string `json:"type"`
				Payload struct {
					Text string `json:"text"`
				} `json:"payload"`
			} `json:"event"`
		}
		if err := json.Unmarshal([]byte(args[3]), &in); err != nil {
			return call{}, fmt.Errorf("%w: %w", bad, err)
		}
		c := call{session: in.Session, target: in.Block}
		switch args[2] {
		case "session.list", "session.list_blocks":
			c.name = args[2]
		case "session.create":
			c.name, c.label = "session.create", in.Label
		case "block.method":
			if in.Method != "process" && in.Method != "program_status" {
				return call{}, bad
			}
			c.name = in.Method
		case "session.set_block_label":
			c.name, c.text = "label", in.Label
		case "session.set_window_label":
			c.name, c.target, c.text = "tab-label", in.Window, in.Label
		case "block.event":
			if in.Event.Type != "paste" {
				return call{}, bad
			}
			c.name, c.text = "paste", in.Event.Payload.Text
		case "block.close":
			c.name = "close-pane"
		case "session.focus_block":
			c.name = "focus"
		case "focus_history.reverse":
			c.name = "focus-back"
		case "session.close_window":
			c.name, c.target = "close", in.Window
		default:
			return call{}, bad
		}
		return c, nil
	}
	c := call{name: args[0]}
	rest := args[1:]
	if args[0] == "window" {
		if len(args) < 2 || args[1] != "new" {
			return call{}, bad
		}
		c.name, rest = "window new", args[2:]
	}
	var words []string
	waits, splits := false, false
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--" && c.name == "run" {
			c.argv = rest[i+1:]
			break
		}
		if rest[i] == "--" && c.name == "window new" {
			// A tab running a program: everything after -- is its argv, as the one text.
			c.name, c.text = "window run", strings.Join(rest[i+1:], " ")
			break
		}
		switch a := rest[i]; a {
		case "-s", "-b", "-c", "--ratio":
			if i+1 == len(rest) {
				return call{}, bad
			}
			i++
			switch a {
			case "-s":
				c.session = rest[i]
			case "-b":
				c.target = rest[i]
			case "-c":
				c.cwd = rest[i]
			}
		case "-r":
			c.recursive = true
		case "--wait":
			waits = true
		case "--split=below":
			splits = true
		case "--keep-open":
			c.keepOpen = true
		case "--json", "--focus=false", "--trim", "--unwrap":
		default:
			words = append(words, a)
		}
	}
	switch c.name {
	case "new", "window new", "window run":
		if len(words) != 1 {
			return call{}, bad
		}
		c.label = words[0]
	case "send-key":
		if len(words) != 1 {
			return call{}, bad
		}
		c.text = words[0]
	case "cp":
		if len(words) != 2 || strings.HasPrefix(words[0], ":") == strings.HasPrefix(words[1], ":") {
			return call{}, bad
		}
		c.text, c.target = words[0], words[1]
	case "run":
		if len(words) != 0 || len(c.argv) == 0 || !waits || !splits || c.target == "" {
			return call{}, bad
		}
	case "capture":
		if len(words) != 0 {
			return call{}, bad
		}
	default:
		return call{}, bad
	}
	return c, nil
}
