package dash

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

// commands is a fake worklog: it keeps the arguments of each command, which ends as the test says.
type commands struct {
	began chan []string
	end   chan ended
}

type ended struct {
	out string
	err error
}

func (c *commands) run(args []string) (string, error) {
	c.began <- args
	e := <-c.end
	return e.out, e.err
}

// acting is the dashboard of a copy of the fixture vault, whose commands are c's.
func acting(t *testing.T) (m *program, c *commands, vault string) {
	t.Helper()
	o, vault := fixture(t)
	c = &commands{began: make(chan []string, 9), end: make(chan ended, 9)}
	o.Vault, o.Command, o.TempDir = vault, c.run, t.TempDir()
	return started(t, o), c, vault
}

// on moves to the first row of record id.
func on(t *testing.T, m *program, id string) {
	t.Helper()
	i := slices.IndexFunc(m.page.rows, func(p place) bool { return p.row.ID == id })
	if i < 0 {
		t.Fatalf("no row of %s", id)
	}
	m.choose(i)
}

// typed presses each key and returns what the last one made the program do.
func typed(m *program, keys ...string) (cmd tea.Cmd) {
	for _, k := range keys {
		cmd = send(m, k)
	}
	return cmd
}

func text(m *program, s string) {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// ran is the arguments of the command that cmd is of, which ends as e; the end is shown.
func (c *commands) ran(t *testing.T, m *program, cmd tea.Cmd, e ended) []string {
	t.Helper()
	if cmd == nil {
		t.Fatalf("nothing runs:\n%s", m.screenText())
	}
	args := <-c.began
	c.end <- e
	m.Update(cmd())
	return args
}

func (c *commands) none(t *testing.T) {
	t.Helper()
	select {
	case args := <-c.began:
		t.Errorf("ran %q", args)
	default:
	}
}

func shows(t *testing.T, m *program, want ...string) {
	t.Helper()
	s := m.screenText()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("%q is not shown:\n%s", w, s)
		}
	}
}

func lacks(t *testing.T, m *program, not ...string) {
	t.Helper()
	s := m.screenText()
	for _, w := range not {
		if strings.Contains(s, w) {
			t.Errorf("%q is shown:\n%s", w, s)
		}
	}
}

// Every action of every record of the view model's table runs what Action.Command gives, from the
// sections and from the record's detail, and nothing else runs. The arguments are written out here:
// they are `worklog send`'s and `note transition`'s.
func TestEveryVerbRunsItsCommand(t *testing.T) {
	t.Parallel()
	m, c, vault := acting(t)
	m.o.Flags = config.Flags{Config: "/cfg/other.toml", Vault: "/repo"}
	in := viewmodel.In{Day: viewtest.Day, Config: viewtest.Config()}
	for _, x := range viewtest.Cases {
		src, err := x.Source()
		if err != nil {
			t.Fatal(err)
		}
		r, err := record.Parse(x.ID, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		in.Records = append(in.Records, r)
	}
	reread := func() { m.took(readMsg{in: in, at: now, after: slices.Clone(m.runs)}) }
	reread()
	seen := map[viewmodel.Verb]bool{}
	for _, x := range viewtest.Cases {
		for i, verb := range x.Actions {
			want := []string{"send", "--config", "/cfg/other.toml", "--vault", "/repo", vault, "2026-12-20", x.ID}
			switch verb {
			case viewmodel.VerbSendBack:
				want[7] += "--send-back"
			case viewmodel.VerbAnswer:
				want = []string{"note", "--config", "/cfg/other.toml", "--vault", "/repo", "transition", `{"date":"2026-12-20","item":"` + x.ID + `","summary":"answer: a \"table\"","to":"WAITING"}`}
			}
			for _, detail := range []bool{false, true} {
				on(t, m, x.ID)
				if detail {
					typed(m, "enter")
				}
				cmd := typed(m, "a")
				if len(x.Actions) > 1 {
					c.none(t)
					cmd = typed(m, string(rune('1'+i)))
				}
				if verb == viewmodel.VerbAnswer {
					text(m, `a "table"`)
					cmd = typed(m, "enter")
				}
				if got := c.ran(t, m, cmd, ended{}); !slices.Equal(got, want) {
					t.Errorf("%s of %s ran %q, want %q", verb, x.ID, got, want)
				}
				reread()
				typed(m, "esc")
				if m.opened != nil || m.dialog != nil {
					t.Fatalf("%s of %s: not back at the sections", verb, x.ID)
				}
			}
			seen[verb] = true
		}
	}
	c.none(t)
	for _, v := range []viewmodel.Verb{viewmodel.VerbSend, viewmodel.VerbDiscuss, viewmodel.VerbReview, viewmodel.VerbJump,
		viewmodel.VerbRitual, viewmodel.VerbSendBack, viewmodel.VerbAnswer} {
		if !seen[v] {
			t.Errorf("no case of %s", v)
		}
	}
}

func TestMenuMovesAndCloses(t *testing.T) {
	t.Parallel()
	m, c, _ := acting(t)
	on(t, m, "web-1")
	typed(m, "a")
	shows(t, m, "web-1", "Refused by the reviewer", "> 1 review", "  2 send back")
	typed(m, "down", "down")
	shows(t, m, "  1 review", "> 2 send back")
	typed(m, "3", "x", "esc")
	lacks(t, m, "2 send back")
	cmd := typed(m, "a", "down", "enter")
	if got := c.ran(t, m, cmd, ended{}); got[3] != "web-1--send-back" {
		t.Errorf("ran %q", got)
	}
}

// The review of a run that is not published yet opens with nothing asked first.
func TestReviewOfARunAsksNothing(t *testing.T) {
	t.Parallel()
	m, c, _ := acting(t)
	on(t, m, "web-1")
	cmd := typed(m, "a", "enter")
	if m.dialog != nil {
		t.Errorf("it asks:\n%s", m.screenText())
	}
	if got := c.ran(t, m, cmd, ended{}); got[3] != "web-1" {
		t.Errorf("ran %q", got)
	}
}

func TestEmptyAnswerRunsNothing(t *testing.T) {
	t.Parallel()
	m, c, _ := acting(t)
	on(t, m, "api-4")
	typed(m, "a", "2")
	shows(t, m, "answer api-4", "a queue or a table?")
	text(m, "  ")
	if cmd := typed(m, "enter"); cmd != nil || m.dialog != nil {
		t.Error("an empty answer does not cancel")
	}
	shows(t, m, "nothing sent")
	typed(m, "a", "2")
	text(m, "no")
	if cmd := typed(m, "esc"); cmd != nil || m.dialog != nil {
		t.Error("escape does not cancel")
	}
	c.none(t)
}

// What is typed is text, the letters that are keys elsewhere too; a paste becomes one line.
func TestInputEdits(t *testing.T) {
	t.Parallel()
	m, c, _ := acting(t)
	on(t, m, "api-4")
	typed(m, "a", "2")
	text(m, "qjar 日本👩‍💻x")
	typed(m, "left", "backspace", "left", "delete", "home", "right")
	text(m, "é")
	typed(m, "end")
	m.Update(tea.PasteMsg{Content: " one\r\n\r\ntwo\tthree\n"})
	shows(t, m, "> qéjar 日x one two three", "one line")
	if got := c.ran(t, m, typed(m, "enter"), ended{}); !strings.Contains(got[2], `"answer: qéjar 日x one two three"`) {
		t.Errorf("ran %q", got)
	}
	m.Update(tea.PasteMsg{Content: "pasted on the dashboard"})
	c.none(t)
}

// The dashboard is usable while commands run; each says how it ended, whichever ends first, and
// one that fails leaves the dashboard up, with its last line.
func TestCommandsRunBesideTheDashboard(t *testing.T) {
	t.Parallel()
	m, _, vault := acting(t)
	ends := map[string]chan ended{"web-3": make(chan ended, 1), "web-2": make(chan ended, 1)}
	m.o.Command = func(args []string) (string, error) { e := <-ends[args[3]]; return e.out, e.err }
	on(t, m, "web-3")
	review := typed(m, "a")
	shows(t, m, "review web-3: running since 09:00:00")
	if cmd := typed(m, "a"); cmd != nil {
		t.Error("the same action runs twice at once")
	}
	shows(t, m, "still running")
	on(t, m, "web-2")
	jump := typed(m, "a")
	lacks(t, m, "still running")
	shows(t, m, "review web-3: running", "jump web-2: running")
	typed(m, "home", "enter")
	shows(t, m, "Which way to go?", "review web-3: running")
	typed(m, "esc")

	ends["web-2"] <- ended{err: errors.New("worklog: a note\nworklog send: \x1b[2Jno such pane\n")}
	replace(t, filepath.Join(vault, "items", "web-3.md"), "A PR to review", "QZXJ")
	m.Update(jump())
	shows(t, m, "review web-3: running", "! jump web-2 failed: worklog send: \ufffd[2Jno such pane")
	lacks(t, m, "a note", "\x1b")
	ends["web-3"] <- ended{out: "opened a review of web-3 in web (p9)\nwarning: slow\n"}
	m.Update(review())
	shows(t, m, "review web-3: opened a review of web-3 in web (p9) warning: slow", "! jump web-2 failed")

	// Until the vault is read again a row may offer what was just done.
	on(t, m, "web-3")
	if cmd := typed(m, "a"); cmd != nil {
		t.Error("runs again on what was read before it ended")
	}
	m.Update(m.look()()) // the clock stands still: it reads because a command ended
	shows(t, m, "QZXJ")
	typed(m, "esc")
	lacks(t, m, "failed", "opened a review")
	ends["web-3"] <- ended{}
	if cmd := typed(m, "a"); cmd == nil {
		t.Errorf("does not run again:\n%s", m.screenText())
	} else {
		cmd()
	}
}

// A command that hangs is given up on with x: its record takes another action, the dashboard quits
// without it, and how it ends is still told.
func TestHungCommandIsGivenUp(t *testing.T) {
	t.Parallel()
	m, _, _ := acting(t)
	ends := make(chan ended)
	m.o.Command = func(args []string) (string, error) {
		if strings.Contains(args[2], "a queue") {
			e := <-ends
			return e.out, e.err
		}
		return "", errors.New("no")
	}
	on(t, m, "api-4")
	typed(m, "x")
	shows(t, m, "nothing of api-4 is waited for")
	answer := func(s string) tea.Cmd {
		typed(m, "a", "2", "ctrl+u")
		text(m, s)
		return typed(m, "enter")
	}
	hung := answer("a queue")
	typed(m, "a")
	shows(t, m, "still running: x stops waiting for it")
	typed(m, "x")
	shows(t, m, "answer api-4: running since 09:00:00, not waited for")

	m.Update(answer("a table")())
	shows(t, m, "! answer api-4 failed: no")
	var out strings.Builder
	m.leave(&out)
	for _, want := range []string{"left running: answer api-4", "perhaps not sent, for api-4: a queue", "not sent, for api-4: a table"} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("%q is not told:\n%s", want, out.String())
		}
	}

	// The one given up on ends: the text of the one sent since stays to be sent again.
	ends <- ended{}
	m.Update(hung())
	shows(t, m, "answer api-4: done")
	m.Update(m.look()())
	typed(m, "a", "2")
	shows(t, m, "a table")
}

// A dialog is of the record it was opened on, whatever the rows do meanwhile.
func TestDialogKeepsItsRecord(t *testing.T) {
	t.Parallel()
	item := func(vault, id string) string { return filepath.Join(vault, "items", id+".md") }
	reread := func(m *program) { m.again = true; m.Update(m.look()()) }
	t.Run("a row goes above it", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		on(t, m, "web-1")
		typed(m, "a")
		if err := os.Remove(item(vault, "api-4")); err != nil {
			t.Fatal(err)
		}
		reread(m)
		shows(t, m, "Refused by the reviewer", "> 1 review")
		if got := c.ran(t, m, typed(m, "enter"), ended{}); got[3] != "web-1" {
			t.Errorf("ran %q", got)
		}
	})
	t.Run("its row goes", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		on(t, m, "web-1")
		typed(m, "a")
		if err := os.Remove(item(vault, "web-1")); err != nil {
			t.Fatal(err)
		}
		reread(m)
		shows(t, m, "> 1 review")
		if cmd := typed(m, "enter"); cmd != nil {
			t.Error("runs on a record that is gone")
		}
		c.none(t)
		shows(t, m, "web-1 offers no review now")
	})
	t.Run("its question changes", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		on(t, m, "api-4")
		typed(m, "a", "2")
		text(m, "a queue")
		replace(t, item(vault, "api-4"), "a queue or a table?", "red or blue?")
		reread(m)
		if cmd := typed(m, "enter"); cmd != nil {
			t.Error("answers a question the developer has not read")
		}
		c.none(t)
		shows(t, m, "red or blue?", "changed", "> a queue")
		if got := c.ran(t, m, typed(m, "enter"), ended{}); !strings.Contains(got[2], "answer: a queue") {
			t.Errorf("ran %q", got)
		}
	})
	t.Run("its refusal changes under the menu", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		on(t, m, "web-1")
		typed(m, "a")
		shows(t, m, "the lock is never released")
		replace(t, item(vault, "web-1"), "the lock is never released", "it does not build")
		reread(m)
		if cmd := typed(m, "1"); cmd != nil {
			t.Error("acts on a refusal the developer has not read")
		}
		c.none(t)
		shows(t, m, "it does not build", "changed", "> 1 review")
		if got := c.ran(t, m, typed(m, "2"), ended{}); got[3] != "web-1--send-back" {
			t.Errorf("ran %q", got)
		}
	})
	// Nothing is read while the editor has the terminal.
	t.Run("its question changes under the editor", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		cmd := edited(t, m, "", `echo a queue > "$1"; /usr/bin/sed 's/a queue or a table?/red or blue?/' '`+item(vault, "api-4")+
			`' > "$1.r"; /bin/mv "$1.r" '`+item(vault, "api-4")+`'`)
		if cmd != nil {
			t.Error("answers a question the developer has not read")
		}
		c.none(t)
		shows(t, m, "red or blue?", "changed", "> a queue")
	})
	t.Run("the vault goes under the editor", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		if cmd := edited(t, m, "", `echo a queue > "$1"; /bin/mv '`+vault+`' '`+vault+`.away'`); cmd != nil {
			t.Error("answers on what cannot be read")
		}
		c.none(t)
		shows(t, m, "not read", "> a queue")
	})
	t.Run("its answer is no longer wanted", func(t *testing.T) {
		t.Parallel()
		m, c, vault := acting(t)
		on(t, m, "api-4")
		typed(m, "a", "2")
		text(m, "a long answer")
		replace(t, item(vault, "api-4"), "phase: question\n", "")
		reread(m)
		typed(m, "enter")
		c.none(t)
		shows(t, m, "offers no answer now", "> a long answer")
	})
}

func TestNothingToInvoke(t *testing.T) {
	t.Parallel()
	m, c, vault := acting(t)
	on(t, m, "web-7")
	typed(m, "a")
	shows(t, m, "web-7 offers no action")
	typed(m, "down")
	lacks(t, m, "offers no action")

	// The answer that did not get through is there to send again.
	on(t, m, "api-4")
	typed(m, "a", "2")
	text(m, "yes")
	c.ran(t, m, typed(m, "enter"), ended{err: errors.New("boom")})
	shows(t, m, "! answer api-4 failed: boom")

	m.Update(m.look()())
	on(t, m, "api-4")
	typed(m, "a", "2")
	shows(t, m, "> yes", "this text was not sent: its command failed")
	lacks(t, m, "when the record said")

	// Under another question it says which one it was for.
	typed(m, "esc")
	replace(t, filepath.Join(vault, "items", "api-4.md"), "a queue or a table?", "red or blue?")
	m.again = true
	m.Update(m.look()())
	on(t, m, "api-4")
	typed(m, "a", "2")
	shows(t, m, "red or blue?", "> yes", "written when the record said", "queue or a table?")

	// Nothing is said of a text that went through.
	c.ran(t, m, typed(m, "enter"), ended{})
	m.Update(m.look()())
	on(t, m, "api-4")
	typed(m, "a", "2")
	lacks(t, m, "> yes", "not sent")
}

// The date is the one of the moment the action is invoked.
func TestDateIsTodays(t *testing.T) {
	t.Parallel()
	m, c, _ := acting(t)
	m.o.Now = func() time.Time { return now.AddDate(0, 0, 1) }
	on(t, m, "web-3")
	if got := c.ran(t, m, typed(m, "a"), ended{}); got[2] != "2026-12-21" {
		t.Errorf("ran %q", got)
	}
}

// No size makes a dialog more than the terminal, puts the cursor off it, or panics.
func TestDialogsAtAnySize(t *testing.T) {
	t.Parallel()
	m, _, _ := acting(t)
	m.o.Command = func([]string) (string, error) { return "", errors.New("it failed") }
	on(t, m, "web-3")
	m.Update(typed(m, "a")())
	for _, open := range []struct {
		id   string
		keys []string
	}{{"web-3", nil}, {"web-1", []string{"a"}}, {"web-1", []string{"a", "2"}}, {"api-4", []string{"a", "2"}}} {
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		on(t, m, open.id)
		typed(m, open.keys...)
		if m.dialog != nil && m.dialog.kind == input {
			text(m, "日本語 a long answer that passes the width of a small terminal")
		}
		for _, w := range []int{0, 1, 2, 3, 7, 20, 80} {
			for _, h := range []int{0, 1, 2, 3, 4, 5, 10, 24} {
				m.Update(tea.WindowSizeMsg{Width: w, Height: h})
				typed(m, "left", "down")
				s := m.screenText()
				lines := strings.Split(s, "\n")
				if len(lines) > max(h, 1) {
					t.Fatalf("%s %dx%d: %d lines", open.id, w, h, len(lines))
				}
				for _, l := range lines {
					if ansi.StringWidth(l) > max(w, 1) {
						t.Fatalf("%s %dx%d: %q", open.id, w, h, l)
					}
				}
				if cur := m.View().Cursor; cur != nil && (cur.X >= max(w, 1) || cur.Y >= len(lines)) {
					t.Fatalf("%s %dx%d: the cursor is at %d,%d", open.id, w, h, cur.X, cur.Y)
				}
			}
		}
		typed(m, "esc")
	}
}

// edited opens an answer's input with typed in it and the editor on it, a script whose $1 is the
// file, and returns what it left the program doing.
func edited(t *testing.T, m *program, already, script string) tea.Cmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "editor")
	if err := exectest.WriteScript(path, script); err != nil {
		t.Fatal(err)
	}
	var file string
	m.o.Editor = func(f string) *exec.Cmd { file = f; return exec.Command(path, f) }
	on(t, m, "api-4")
	typed(m, "a", "2")
	text(m, already)
	if typed(m, "ctrl+o") == nil {
		t.Fatalf("no editor runs:\n%s", m.screenText())
	}
	if filepath.Dir(filepath.Dir(file)) != m.o.TempDir {
		t.Errorf("the file is %s, not under %s", file, m.o.TempDir)
	}
	typed(m, "esc", "x") // typed ahead, before the editor has the terminal
	_, cmd := m.Update(editedMsg{m.dialog, m.o.Editor(file).Run()})
	if left, err := os.ReadDir(m.o.TempDir); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
	return cmd
}

func TestEditorWritesTheAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, already, script, want string }{
		{"one line is the answer", "a", `printf '\n  %s table \n' "$(/bin/cat "$1")" > "$1"`, "answer: a table"},
		{"none is typed, none sent", "a", `: > "$1"`, ""},
		{"it writes by renaming", "", `echo renamed > "$1.new"; /bin/mv "$1.new" "$1"; echo x > "$1~"`, "answer: renamed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, c, _ := acting(t)
			cmd := edited(t, m, tc.already, tc.script)
			if tc.want == "" {
				if cmd != nil || m.dialog != nil {
					t.Error("an empty text does not cancel")
				}
				return
			}
			if got := c.ran(t, m, cmd, ended{}); !strings.Contains(got[2], `"`+tc.want+`"`) {
				t.Errorf("ran %q", got)
			}
		})
	}
}

// What cannot be sent as it was written comes back to the input, for the developer to see.
func TestEditorLosesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script string
		want         []string
	}{
		{"several lines", `printf 'one\n\ntwo\n' > "$1"`, []string{"> one two", "one line"}},
		{"it changes nothing", `:`, []string{"> typed", "changed nothing"}},
		{"it fails", `echo half > "$1"; exit 3`, []string{"> half", "exit status 3"}},
		{"it fails with nothing", `: > "$1"; exit 3`, []string{"> typed", "exit status 3"}},
		{"it removes the file", `/bin/rm "$1"`, []string{"> typed", "file is not read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, c, _ := acting(t)
			if cmd := edited(t, m, "typed", tc.script); cmd != nil {
				t.Error("it is sent")
			}
			c.none(t)
			shows(t, m, tc.want...)
		})
	}
}

func TestNoEditor(t *testing.T) {
	t.Parallel()
	m, _, _ := acting(t)
	on(t, m, "api-4")
	typed(m, "a", "2", "x")
	if cmd := typed(m, "ctrl+o"); cmd != nil {
		t.Error("something runs")
	}
	shows(t, m, "$VISUAL", "$EDITOR", "> x")
}

// The whole program: the editor has the terminal and gives it back, and quitting while a command
// runs waits for its end, which is told on the terminal.
func TestRunEditsAndQuits(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	c := &commands{began: make(chan []string, 1), end: make(chan ended, 1)}
	o.Vault, o.Command, o.TempDir = vault, c.run, t.TempDir()
	path := filepath.Join(t.TempDir(), "editor")
	if err := exectest.WriteScript(path, "echo THE-EDITOR; echo edited > \"$1\"\n"); err != nil {
		t.Fatal(err)
	}
	o.Editor = func(f string) *exec.Cmd {
		return exec.Command(path, f)
	}
	// Files, as a terminal is: the library cannot take back an io.Pipe it was reading.
	in, keys, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = keys.Close(), in.Close() }()
	var out screen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}
	done := make(chan error, 1)
	go func() { done <- Run(o) }()
	press := func(s string) {
		t.Helper()
		if _, err := keys.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	out.wait(t, "Which way to go?")
	press("a")
	out.wait(t, "2 answer")
	press("2")
	out.wait(t, "ctrl+o")
	press("\x0f")
	out.wait(t, "THE-EDITOR")
	if got := <-c.began; !strings.Contains(got[2], "answer: edited") {
		t.Errorf("ran %q", got)
	}
	out.wait(t, "running since")
	press("q")
	out.wait(t, "waiting for answer api-4")
	select {
	case err := <-done:
		t.Fatalf("quit before the command ended: %v", err)
	default:
	}
	c.end <- ended{err: errors.New("it failed at last")}
	if err := <-done; err != nil {
		t.Error(err)
	}
	out.wait(t, "! answer api-4 failed: it failed at last")
	out.wait(t, "not sent, for api-4: edited")
}

// The profile in force is shown, and p switches it, from the sections and from a record's detail.
func TestProfileIsSwitched(t *testing.T) {
	t.Parallel()
	m, c, vault := acting(t)
	m.o.Flags = config.Flags{Vault: "/repo"}
	shows(t, m, "Profile: none, every project alike")

	typed(m, "enter", "p")
	shows(t, m, "In force: none, every project alike", "> 1 none", "2 off")
	args := c.ran(t, m, typed(m, "down", "enter"), ended{out: `{"profile": "off"}`})
	if want := []string{"note", "--vault", "/repo", "profile", `{"set":"off"}`}; !slices.Equal(args, want) {
		t.Errorf("ran %q, want %q", args, want)
	}
	shows(t, m, "profile off: done")

	projects := filepath.Join(vault, "Projects.md")
	if err := os.WriteFile(projects, []byte("---\nprofile: off\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	typed(m, "esc", "home")
	shows(t, m, "Profile: off, bosun starts nothing new")
	typed(m, "p")
	shows(t, m, "> 2 off")
	typed(m, "esc")
	c.none(t)

	// x gives up the command of the row first, though the profile's hangs since before.
	on(t, m, "api-4")
	typed(m, "p", "up", "enter")
	typed(m, "a", "2")
	text(m, "a table")
	typed(m, "enter")
	n := len(m.runs)
	profile, answer := m.runs[n-2], m.runs[n-1]
	if typed(m, "x"); !answer.left || profile.left {
		t.Errorf("x left the answer %v, the profile %v", answer.left, profile.left)
	}
	if typed(m, "x"); !profile.left {
		t.Error("x did not leave the profile's next")
	}

	// With no row to be on, a command that hangs can still be given up.
	m.view.Sections = nil
	typed(m, "p", "up", "enter")
	typed(m, "x")
	if last := m.runs[len(m.runs)-1]; !last.left {
		t.Errorf("x left %+v waited for", last)
	}
}

// The view filter in force is shown with what it hides, v switches it, and the rows follow.
func TestViewIsSwitched(t *testing.T) {
	t.Parallel()
	m, c, vault := acting(t)
	typed(m, "v")
	shows(t, m, "no [profile.<name>]")

	read := m.o.Read
	m.o.Read = func() (viewmodel.In, []error, error) {
		in, warnings, err := read()
		in.Config.Profile = map[string]config.Profile{"api": {Projects: []string{"acme/api"}}}
		return in, warnings, err
	}
	choose := func(props string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(vault, "Projects.md"), []byte("---\n"+props+"---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		m.Update(m.look()())
		typed(m, "home")
	}
	choose("profile: off\n")
	shows(t, m, "View: none, every project shown", "== Waiting on you: 3 ==")
	typed(m, "v")
	shows(t, m, "In force: none, every project shown", "1 api", "> 2 none")
	args := c.ran(t, m, typed(m, "1"), ended{})
	if want := []string{"view", `{"set":"api"}`}; !slices.Equal(args[len(args)-2:], want) {
		t.Errorf("ran %q, want %q", args, want)
	}
	shows(t, m, "view api: done")

	choose("profile: off\nview: api\n")
	shows(t, m, "Profile: off", "View: api, only its projects shown, 2 waiting on you hidden", "== Waiting on you: 1 ==")
}
