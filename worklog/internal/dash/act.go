package dash

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// kind is what a dialog asks for.
type kind int

const (
	menu    kind = iota // one of a row's actions
	confirm             // a yes to an action that Confirms
	input               // the text of an action that NeedsText
)

// dialog is what is asked about one record, in place of the view. It is of the row it was opened
// on, whatever the sections show by then.
type dialog struct {
	kind   kind
	row    viewmodel.Row
	chosen int              // a menu's, in row.Actions
	action viewmodel.Action // of a confirm and an input
	say    string           // why it is still open, "" for nothing

	before, after string // an input's text, on each side of the cursor
	editDir       string // the directory of the file the editor has, "" for none
}

// run is a command invoked from the dashboard.
type run struct {
	action  viewmodel.Action
	summary string // the record's, as it was invoked
	text    string
	at      time.Time

	done chan struct{} // closed once out and err are what it ended with
	out  string
	err  error

	left    bool // the developer waits for it no more: it runs on, and holds up nothing
	ended   bool // the dashboard knows it ended
	settled bool // and has read the records since
}

// draft is an answer whose command failed, and the summary it was written for.
type draft struct{ summary, text string }

// The messages: a command ended, and the editor that had d's text did.
type (
	endMsg    struct{ run *run }
	editedMsg struct {
		d   *dialog
		err error
	}
)

// current is the row of the record the developer is on, ok false when there is none.
func (m *program) current() (row viewmodel.Row, ok bool) {
	if m.opened != nil {
		return m.rowOf(m.opened.record.ID), true
	}
	if m.chosen < len(m.page.rows) {
		return m.page.rows[m.chosen].row, true
	}
	return row, false
}

// abandon stops waiting for the command of the record the developer is on, one that hangs say, or for
// the profile's when that record has none. It is not killed, which could leave half of what it does: how it ends is still shown.
func (m *program) abandon() {
	row, ok := m.current()
	for _, id := range []string{row.ID, viewmodel.ProfileID} {
		for _, r := range m.runs {
			if r.action.ID == id && !r.ended && !r.left {
				r.left = true
				return
			}
		}
	}
	if ok {
		m.said = "nothing of " + row.ID + " is waited for"
	}
}

// act opens the actions of the row the developer is on; one alone is invoked.
func (m *program) act() tea.Cmd {
	row, ok := m.current()
	if !ok {
		return nil
	}
	if len(row.Actions) == 0 {
		m.said = row.ID + " offers no action"
		return nil
	}
	if m.said = m.busy(row.ID); m.said != "" {
		return nil
	}
	if len(row.Actions) == 1 {
		return m.invoke(row, row.Actions[0])
	}
	m.dialog = &dialog{kind: menu, row: row}
	return nil
}

// chooseProfile asks what bosun is to work on, from the choice in force.
func (m *program) chooseProfile() {
	row := m.rowOf(viewmodel.ProfileID)
	if m.said = m.busy(row.ID); m.said != "" {
		return
	}
	at := slices.Index(m.view.Profile.Choices, m.view.Profile.InForce)
	m.dialog = &dialog{kind: menu, row: row, chosen: max(at, 0)}
}

// invoke starts a of row, once it is confirmed or has its text when it needs that.
func (m *program) invoke(row viewmodel.Row, a viewmodel.Action) tea.Cmd {
	d := &dialog{row: row, action: a}
	switch {
	case a.Confirms():
		d.kind = confirm
	case a.NeedsText():
		d.kind = input
		if kept, ok := m.drafts[a.ID]; ok {
			d.before, d.say = kept.text, "this text was not sent: its command failed"
			if kept.summary != row.Summary {
				d.say = "this text was not sent, and was written when the record said: " + clean(kept.summary)
			}
		}
	default:
		cmd, why := m.start(a, "")
		m.dialog, m.said = nil, why
		return cmd
	}
	m.dialog = d
	return nil
}

// submit starts the action of d, which stays open and says why when it cannot be: when its record
// is not the one the developer was asked about any more, or offers it no longer.
func (m *program) submit(d *dialog) tea.Cmd {
	if m.offers(d.action) && m.changed(d) {
		return nil
	}
	cmd, why := m.start(d.action, d.before+d.after)
	if d.say = why; why == "" {
		m.dialog = nil
	}
	return cmd
}

// changed reports whether d's record says something else than d shows, which d then shows: what the
// developer chose was for the other.
func (m *program) changed(d *dialog) bool {
	now := m.rowOf(d.row.ID)
	if now.Summary == d.row.Summary && now.Question == d.row.Question || len(now.Actions) == 0 {
		return false
	}
	d.row, d.chosen = now, min(d.chosen, len(now.Actions)-1)
	d.say = "the record changed meanwhile: this is what it says now"
	return true
}

// pick invokes action n of the menu d.
func (m *program) pick(d *dialog, n int) tea.Cmd {
	if m.changed(d) {
		return nil
	}
	return m.invoke(d.row, d.row.Actions[n])
}

// start runs the command of a beside the dashboard; why is why it does not, "" when it does.
func (m *program) start(a viewmodel.Action, text string) (cmd tea.Cmd, why string) {
	if !m.offers(a) {
		return nil, fmt.Sprintf("%s offers no %s now", a.ID, a.Verb.Label())
	}
	if why := m.busy(a.ID); why != "" {
		return nil, why
	}
	args, err := a.Command(m.o.Vault, m.o.Flags, m.o.Now().Format(time.DateOnly), text)
	if err != nil {
		return nil, clean(err.Error())
	}
	// What went well is no news any more, nor is what is tried again.
	m.runs = slices.DeleteFunc(m.runs, func(r *run) bool { return r.settled && (r.err == nil || r.action.ID == a.ID) })
	r := &run{action: a, summary: m.rowOf(a.ID).Summary, text: text, at: m.o.Now(), done: make(chan struct{})}
	m.runs = append(m.runs, r)
	// Started here, not by the library, so that Run can wait for it whenever the developer quits.
	go func() {
		defer close(r.done)
		r.out, r.err = m.o.Command(args)
	}()
	return func() tea.Msg { <-r.done; return endMsg{r} }, ""
}

// offers reports whether a's record offers it in the last view read.
func (m *program) offers(a viewmodel.Action) bool {
	return slices.ContainsFunc(m.rowOf(a.ID).Actions, func(b viewmodel.Action) bool { return a.Verb == b.Verb })
}

// busy is why no action of the record id can start, "" when one can: one at a time, and none on what
// was read before the last ended, which may offer again what was just done.
func (m *program) busy(id string) string {
	for _, r := range m.runs {
		switch {
		case r.action.ID != id || r.settled:
		case r.ended:
			return id + " is about to be read again: try once more then"
		case !r.left:
			return r.name() + " is still running: x stops waiting for it"
		}
	}
	return ""
}

// finished shows how r ended, and has the records read again.
func (m *program) finished(r *run) {
	r.ended, m.again = true, true
	if !r.action.NeedsText() {
		return
	}
	kept, ok := m.drafts[r.action.ID]
	if r.left && ok && kept.text != r.text {
		return // of an answer given since
	}
	if r.err == nil {
		delete(m.drafts, r.action.ID)
		return
	}
	m.drafts[r.action.ID] = draft{r.summary, r.text} // to send again: the developer wrote it
}

func (r *run) name() string {
	if r.action.Verb == viewmodel.VerbProfile {
		return "profile " + clean(r.action.Label)
	}
	return clean(r.action.Label) + " " + r.action.ID
}

// notice is what r did, on one line.
func (r *run) notice() line {
	switch {
	case !r.ended && r.left:
		return line{text: r.name() + ": running since " + r.at.Format(time.TimeOnly) + ", not waited for", row: -1}
	case !r.ended:
		return line{text: r.name() + ": running since " + r.at.Format(time.TimeOnly), row: -1}
	case r.err != nil:
		return line{text: "! " + r.name() + " failed: " + lastLine(r.err.Error()), style: alert, row: -1}
	case r.action.NeedsText(), r.action.Verb == viewmodel.VerbProfile: // what its command prints is for a program
		return line{text: r.name() + ": done", row: -1}
	}
	return line{text: r.name() + ": " + cmp.Or(clean(r.out), "done"), row: -1}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return clean(lines[len(lines)-1])
}

// notices are the lines that say what was invoked and what came of it, at most n: the oldest that
// went well make room first, then the oldest.
func (m *program) notices(n int) []line {
	runs := slices.Clone(m.runs)
	if m.said != "" {
		n--
	}
	for len(runs) > max(n, 0) {
		i := slices.IndexFunc(runs, func(r *run) bool { return r.ended && r.err == nil })
		runs = slices.Delete(runs, max(i, 0), max(i, 0)+1)
	}
	var out []line
	for _, r := range runs {
		out = append(out, r.notice())
	}
	if m.said != "" && n >= 0 {
		out = append(out, line{text: "! " + m.said, style: alert, row: -1})
	}
	return out
}

// dismiss forgets the commands that ended, but for one the records were not read since: busy needs it.
func (m *program) dismiss() {
	m.runs = slices.DeleteFunc(m.runs, func(r *run) bool { return r.settled })
}

// leave ends what the developer quit in the middle of: it removes the file an editor had, and waits
// for each command that still runs, but for those the developer waits for no more, telling w how it
// ends and the texts that did not get through.
func (m *program) leave(w io.Writer) {
	if m.dialog != nil && m.dialog.editDir != "" {
		_ = os.RemoveAll(m.dialog.editDir)
	}
	for _, r := range m.runs {
		if r.ended {
			continue
		}
		if r.left {
			_, _ = fmt.Fprintf(w, "left running: %s\n", r.name())
			if r.action.NeedsText() {
				_, _ = fmt.Fprintf(w, "perhaps not sent, for %s: %s\n", r.action.ID, printable(r.text))
			}
			continue
		}
		_, _ = fmt.Fprintf(w, "waiting for %s to end (ctrl+c leaves it running)\n", r.name())
		<-r.done
		m.finished(r)
		_, _ = fmt.Fprintln(w, r.notice().text)
	}
	for _, id := range slices.Sorted(maps.Keys(m.drafts)) {
		_, _ = fmt.Fprintf(w, "not sent, for %s: %s\n", id, printable(m.drafts[id].text))
	}
}

// keyIn is a key while d is open.
func (m *program) keyIn(d *dialog, msg tea.KeyPressMsg) tea.Cmd {
	k := msg.String()
	switch {
	case d.editDir != "": // typed before the editor had the terminal
		return nil
	case k == "esc":
		m.dialog = nil
		return nil
	case d.kind == input:
		return m.keyInText(d, k, msg.Text)
	case k == "q":
		return tea.Quit
	case d.kind == confirm:
		switch k {
		case "n", "N":
			m.dialog = nil
		case "y", "Y":
			if _, fits := m.dialogLines(d); fits {
				return m.submit(d)
			}
		}
		return nil
	}
	n := len(d.row.Actions)
	switch k {
	case "down", "j":
		d.chosen = min(d.chosen+1, n-1)
	case "up", "k":
		d.chosen = max(d.chosen-1, 0)
	case "enter":
		return m.pick(d, d.chosen)
	default:
		if len(k) == 1 && k[0] >= '1' && int(k[0]-'1') < n {
			return m.pick(d, int(k[0]-'1'))
		}
	}
	return nil
}

func (m *program) keyInText(d *dialog, k, text string) tea.Cmd {
	switch k {
	case "enter":
		if strings.TrimSpace(d.before+d.after) == "" {
			m.cancel(d)
			return nil
		}
		return m.submit(d)
	case "ctrl+o":
		return m.edit(d)
	case "left":
		s := lastCluster(d.before)
		d.before, d.after = strings.TrimSuffix(d.before, s), s+d.after
	case "right":
		s := firstCluster(d.after)
		d.before, d.after = d.before+s, strings.TrimPrefix(d.after, s)
	case "home", "ctrl+a":
		d.before, d.after = "", d.before+d.after
	case "end", "ctrl+e":
		d.before, d.after = d.before+d.after, ""
	case "backspace":
		d.before = strings.TrimSuffix(d.before, lastCluster(d.before))
	case "delete":
		d.after = strings.TrimPrefix(d.after, firstCluster(d.after))
	case "ctrl+u":
		d.before = ""
	default:
		d.before += text
	}
	return nil
}

// cancel closes an input left empty.
func (m *program) cancel(d *dialog) {
	delete(m.drafts, d.action.ID)
	m.dialog, m.said = nil, clean(d.action.Label)+" "+d.action.ID+": the text is empty, nothing sent"
}

// paste puts s in the input that is open, on one line.
func (m *program) paste(s string) {
	d := m.dialog
	if d == nil || d.kind != input || d.editDir != "" {
		return
	}
	s, n := oneLine(s)
	d.before += s
	if d.say = ""; n > 1 {
		d.say = fmt.Sprintf("the text is one line: the %d pasted are joined", n)
	}
}

// oneLine is s with its n lines joined, blank ones left out, as an action's text is one line.
func oneLine(s string) (joined string, n int) {
	lines := strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("\r\n\v\f\u0085\u2028\u2029", r) })
	lines = slices.DeleteFunc(lines, func(l string) bool { return len(lines) > 1 && strings.TrimSpace(l) == "" })
	return strings.ReplaceAll(strings.Join(lines, " "), "\t", " "), len(lines)
}

// edit hands d's text to the developer's editor, in this terminal, which it has until it exits.
func (m *program) edit(d *dialog) tea.Cmd {
	if m.o.Editor == nil {
		d.say = "no editor is set: set $VISUAL or $EDITOR, then start worklog dash again"
		return nil
	}
	dir, err := "", errors.New("no directory for temporary files")
	if m.o.TempDir != "" { // os.MkdirTemp would ask the environment for one
		// A directory, for what the editor leaves beside the file.
		dir, err = os.MkdirTemp(m.o.TempDir, "worklog-dash-*")
	}
	if err == nil {
		err = os.WriteFile(textFile(dir), []byte(d.before+d.after+"\n"), 0o600)
	}
	if err != nil {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		d.say = clean(err.Error())
		return nil
	}
	d.editDir, d.say = dir, ""
	return tea.ExecProcess(m.o.Editor(textFile(dir)), func(err error) tea.Msg { return editedMsg{d, err} })
}

// textFile is the file in dir that the editor has.
func textFile(dir string) string { return filepath.Join(dir, "text.md") }

// edited takes what the editor left as d's text, and submits it. What cannot be sent as it was
// written stays in the input, as does a text the editor did not change: one that returns at once,
// its window still open, is no yes.
func (m *program) edited(d *dialog, failed error) tea.Cmd {
	b, err := os.ReadFile(textFile(d.editDir))
	_ = os.RemoveAll(d.editDir)
	d.editDir = ""
	was := strings.TrimSpace(d.before + d.after)
	text, n := oneLine(strings.TrimSpace(string(b)))
	if text != "" {
		d.before, d.after = text, ""
	}
	switch {
	case failed != nil:
		d.say = "nothing is sent, the editor failed: " + clean(failed.Error())
	case err != nil:
		d.say = "nothing is sent, the editor's file is not read: " + clean(err.Error())
	case text == "":
		m.cancel(d)
	case n > 1:
		d.say = fmt.Sprintf("the text is one line: the %d you wrote are joined, enter sends them", n)
	case text == was:
		d.say = "the editor changed nothing: enter sends this"
	default:
		// Nothing was read while the editor had the terminal.
		now := m.read(stamp(m.o.Sources))
		if m.took(now); now.err != nil {
			d.say = "nothing is sent, the records are not read: " + clean(now.err.Error())
			return nil
		}
		return m.submit(d)
	}
	return nil
}

// firstCluster and lastCluster are the character at each end of s, as the terminal shows one.
func firstCluster(s string) string {
	c, _ := ansi.FirstGraphemeCluster(s, ansi.GraphemeWidth)
	return c
}

func lastCluster(s string) (last string) {
	for s != "" {
		last = firstCluster(s)
		s = s[len(last):]
	}
	return last
}

// prompt is what an input's text comes after.
const prompt = "> "

// dialogLines are d's lines, and whether the terminal has room for them all.
func (m *program) dialogLines(d *dialog) (lines []line, fits bool) {
	add := func(st style, s string) {
		for _, l := range strings.Split(wrap(s, m.width), "\n") {
			lines = append(lines, line{text: l, style: st, row: -1})
		}
	}
	title := cmp.Or(clean(d.row.Title), d.row.ID)
	switch d.kind {
	case menu:
		add(heading, fit(d.row.ID+": "+title, m.width))
		add(plain, clean(cmp.Or(d.row.Question, d.row.Summary)))
		if d.say != "" {
			add(alert, "! "+d.say)
		}
		for i, a := range d.row.Actions {
			st, at := plain, gutter
			if i == d.chosen {
				st, at = chosen, cursor
			}
			lines = append(lines, line{text: fmt.Sprintf("%s%d %s", at, i+1, clean(a.Label)), style: st, row: -1})
		}
	case confirm:
		add(heading, clean(d.action.Label)+" "+d.row.ID+"? y: yes, n: no")
		add(plain, title)
		add(plain, clean(cmp.Or(d.row.Question, d.row.Summary)))
		add(plain, d.action.Consequence())
	case input:
		add(heading, fit(clean(d.action.Label)+" "+d.row.ID+": "+title, m.width))
		add(plain, clean(cmp.Or(d.row.Question, d.row.Summary)))
	}
	if d.say != "" && d.kind != menu {
		add(alert, "! "+d.say)
	}
	if d.kind == input {
		shown, _ := d.shown(m.width)
		lines = append(lines, line{text: prompt + shown, row: -1})
	}
	return lines, len(lines) <= m.room() && m.width > 0
}

// shown is the part of an input's text around the cursor that width has room for, and the
// cursor's column in it.
func (d *dialog) shown(width int) (s string, at int) {
	room := max(width-ansi.StringWidth(prompt)-1, 0) // 1 for the cursor after the last
	// Drawn as clean draws, but every space the developer typed.
	before, after := printable(d.before), printable(d.after)
	if over := ansi.StringWidth(before) - room; over > 0 {
		before = ansi.TruncateLeft(before, over, "")
	}
	at = ansi.StringWidth(before)
	return before + ansi.Truncate(after, max(room+1-at, 0), ""), at
}

// dialogView is the lines of d that are shown, the last of them when there are more, and where the
// cursor of an input is, nil for none.
func (m *program) dialogView(d *dialog) ([]line, *tea.Cursor) {
	lines, fits := m.dialogLines(d)
	if d.kind == confirm && !fits {
		return []line{{text: "too small to ask: enlarge the terminal, or n", style: alert, row: -1}}, nil
	}
	from := max(len(lines)-m.room(), 0)
	if d.kind == menu { // the action the developer is on, the last being on the last line
		from = min(from, len(lines)-len(d.row.Actions)+d.chosen)
		lines = lines[:min(from+m.room(), len(lines))]
	}
	lines = lines[from:]
	if d.kind != input {
		return lines, nil
	}
	_, at := d.shown(m.width)
	return lines, tea.NewCursor(min(ansi.StringWidth(prompt)+at, max(m.width-1, 0)), len(lines)-1)
}

// keys are what d takes.
func (d *dialog) keys() string {
	switch d.kind {
	case menu:
		return "up/down action  enter or its number invokes  esc back  q quit"
	case confirm:
		return "y yes  n no  esc back  q quit"
	}
	return "enter send  ctrl+o in your editor  esc cancel  ctrl+c quit"
}
