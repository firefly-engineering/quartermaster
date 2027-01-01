package dash

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// program is the terminal's state: the last view read, where the developer is in it, and the record
// they opened, what they are asked and what they invoked.
type program struct {
	o             Options
	width, height int

	view    viewmodel.Model
	records map[string]*record.Record
	at      time.Time  // when view was read
	problem string     // what is wrong with the last read, "" for nothing
	watch   watchState // config reload error and stale-binary state

	stamp string // the sources as the last read found them, "" to read again
	again bool   // to read whatever the sources look like: the developer asked, or a command ended

	page   page
	chosen int // the index in page.rows
	top    int // the first line shown

	opened *opened // nil on the dashboard

	dialog *dialog          // nil when nothing is asked
	runs   []*run           // the commands invoked, the oldest first; dismiss and start forget those of no use
	drafts map[string]draft // by record
	diffs  diffs
	said   string // why the last key did nothing, "" when it did
}

// opened is the record whose detail is shown, kept as last read when the vault has it no more or it
// cannot be read.
type opened struct {
	record *record.Record
	row    viewmodel.Row
	diff   *diff  // nil for none
	stale  string // why record is not what the vault has now, "" when it is
	lines  []line
	top    int
}

// watchState is what the periodic watch found besides the vault files.
type watchState struct {
	configErr      string   // why the changed config did not load, "" when current
	configWarnings []string // non-fatal findings of the active config (e.g. disabled private trackers)
	staleExe       bool     // the binary on its path is no longer the one started
}

func (w watchState) equal(other watchState) bool {
	return w.configErr == other.configErr && w.staleExe == other.staleExe && slices.Equal(w.configWarnings, other.configWarnings)
}

func cleanAll(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = clean(s)
	}
	return out
}

// The messages: it is time to look at the sources, a look that found nothing to read, a status
// change with no vault read needed, and a read.
type (
	lookMsg  struct{}
	sameMsg  struct{}
	watchMsg struct{ watch watchState }
	readMsg  struct {
		in       viewmodel.In
		warnings []error
		err      error
		stamp    string
		at       time.Time
		after    []*run    // the commands that had ended before it
		reloaded *Reloaded // non-nil when the configuration was reloaded before this read
		watch    watchState
	}
)

func newModel(o Options) *program {
	m := &program{
		o: o, width: o.Width, height: o.Height, drafts: map[string]draft{},
		watch: watchState{configWarnings: cleanAll(o.ConfigWarnings)},
	}
	m.diffs.ctx, m.diffs.stop = context.WithCancel(context.Background())
	return m
}

// Init implements tea.Model.
func (m *program) Init() tea.Cmd { return m.next() }

// next looks at the sources after a while. One look or read is under way at a time.
func (m *program) next() tea.Cmd {
	return tea.Tick(m.o.watch(), func(time.Time) tea.Msg { return lookMsg{} })
}

// look reads when the sources or configuration changed, the developer asked or the last read is old.
func (m *program) look() tea.Cmd {
	was, due := m.stamp, m.again || m.o.Now().Sub(m.at) >= PollEvery
	m.again = false
	sources, readFn, nowFn := m.o.Sources, m.o.Read, m.o.Now
	reloadFn, staleFn := m.o.Reload, m.o.StaleProgram
	wasWatch := m.watch
	var after []*run
	for _, r := range m.runs {
		if r.ended {
			after = append(after, r)
		}
	}
	return func() tea.Msg {
		var reloaded *Reloaded
		ws := watchState{configWarnings: wasWatch.configWarnings}
		if reloadFn != nil {
			next, changed, err := reloadFn()
			if err != nil {
				ws.configErr = clean(err.Error())
			} else if changed {
				reloaded = &next
				sources, readFn = next.Sources, next.Read
				ws.configWarnings = cleanAll(next.Warnings)
			}
		}
		ws.staleExe = staleFn != nil && staleFn()
		is := stamp(sources)
		if reloaded == nil && is == was && !due {
			if ws.equal(wasWatch) {
				return sameMsg{}
			}
			return watchMsg{watch: ws}
		}
		in, warnings, err := readFn()
		return readMsg{
			in: in, warnings: warnings, err: err, stamp: is, at: nowFn(), after: after,
			reloaded: reloaded, watch: ws,
		}
	}
}

// read reads the sources, whose stamp was taken before: a change meanwhile differs from it.
func (m *program) read(stamp string) readMsg {
	in, warnings, err := m.o.Read()
	return readMsg{in: in, warnings: warnings, err: err, stamp: stamp, at: m.o.Now()}
}

// took shows what r read, the developer staying on the row they were on. A read that failed leaves
// the view as it is, and is tried again at the next look.
func (m *program) took(r readMsg) {
	if r.err != nil {
		m.stamp = ""
		m.problem = "not read, this is the view of " + m.at.Format(time.TimeOnly) + ": " + clean(r.err.Error())
		return
	}
	m.stamp, m.at, m.problem = r.stamp, r.at, ""
	for i, w := range r.warnings {
		if i > 0 {
			m.problem += "; "
		}
		m.problem += clean(w.Error())
	}
	for _, c := range r.after {
		c.settled = true
	}
	m.view = viewmodel.Of(r.in)
	m.records = make(map[string]*record.Record, len(r.in.Records))
	for _, rec := range r.in.Records {
		m.records[rec.ID] = rec
	}
	m.redraw()
	if o := m.opened; o != nil {
		if rec, ok := m.records[o.record.ID]; ok {
			o.record, o.stale = rec, ""
			o.row = m.rowOf(rec.ID)
		} else if unread(r.warnings, o.record.ID) {
			o.stale = "not readable"
		} else {
			o.stale = "gone from the vault"
		}
		m.drawOpened()
	}
}

// unread reports whether one of warnings is of the record id.
func unread(warnings []error, id string) bool {
	return slices.ContainsFunc(warnings, func(w error) bool {
		var e *record.ReadError
		return errors.As(w, &e) && e.ID == id
	})
}

// redraw draws the view just read, on the same row where it still is, and as far from the screen's
// top: a developer who scrolled off the row to what has none is left there.
func (m *program) redraw() {
	if len(m.page.rows) == 0 {
		m.draw()
		m.choose(m.chosen)
		return
	}
	was := m.page.rows[m.chosen]
	from, to := m.page.span(m.chosen)
	seen := to >= m.top && from < m.top+m.room()
	m.draw()
	i := slices.IndexFunc(m.page.rows, func(p place) bool { return p.section == was.section && p.row.ID == was.row.ID })
	if i < 0 { // gone: the row now in its place
		m.choose(m.chosen)
		return
	}
	if seen {
		m.choose(i)
		return
	}
	m.chosen = i
	if at, _ := m.page.span(i); m.top > 0 {
		m.top += at - from
	}
	m.top = m.clamp(m.top, len(m.page.lines))
}

// rowOf is the profile's row, the view filter's, or that of the record id in any section, one that offers nothing when none has it.
func (m *program) rowOf(id string) viewmodel.Row {
	switch id {
	case viewmodel.ProfileID:
		return m.view.Profile.Row()
	case viewmodel.ViewID:
		return m.view.View.Row()
	}
	for _, p := range m.page.rows {
		if p.row.ID == id {
			return p.row
		}
	}
	return viewmodel.Row{ID: id}
}

func (m *program) draw() { m.page = pageOf(m.view, m.o.Now(), m.width) }

func (m *program) drawOpened() {
	o := m.opened
	o.lines = detailOf(o.record, o.row, o.diff, m.o.Now(), m.width)
	if o.stale != "" {
		o.lines = append([]line{{text: fit("! this record is "+o.stale+"; this is how it was", m.width), style: alert, row: -1}}, o.lines...)
	}
	o.top = m.clamp(o.top, len(o.lines))
}

// maxNotices is how many commands are told of at once.
const maxNotices = 3

// bars are the lines under the view: what was invoked, then each active alert on its own line (or
// the read time when none), and the keys, when there is room for them.
func (m *program) bars() []line {
	if m.height < 4 {
		return m.notices(min(m.height-1, 1))
	}
	var status []line
	addAlert := func(s string) {
		status = append(status, line{text: "! " + s, style: alert})
	}
	if m.problem != "" {
		addAlert(m.problem)
	}
	if m.watch.configErr != "" {
		addAlert("config not reloaded: " + m.watch.configErr)
	}
	for _, w := range m.watch.configWarnings {
		addAlert(w)
	}
	if m.watch.staleExe {
		addAlert(config.RestartNotice)
	}
	if len(status) == 0 {
		status = []line{{text: "read at " + m.at.Format(time.TimeOnly), style: dim}}
	}
	// Reserve 1 line for the view and 1 for the keys line; status lines take precedence over notices.
	budget := m.height - 2
	if len(status) > budget {
		status = status[:budget]
	}
	keys := "up/down row  tab section  enter detail  a act  p profile  v view  r read  q quit"
	if m.opened != nil {
		keys = "up/down scroll  a act  p profile  v view  esc back  r read  q quit"
	}
	if m.dialog != nil {
		keys = m.dialog.keys()
	}
	out := m.notices(min(budget-len(status), maxNotices))
	out = append(out, status...)
	return append(out, line{text: keys, style: dim})
}

// room is how many lines of the view are shown.
func (m *program) room() int { return max(m.height-len(m.bars()), 1) }

// clamp is top, kept within n lines.
func (m *program) clamp(top, n int) int { return max(min(top, n-m.room()), 0) }

// choose moves to row n, or the nearest there is, and scrolls to it: to the pulse for the first,
// when both fit.
func (m *program) choose(n int) {
	m.chosen = max(min(n, len(m.page.rows)-1), 0)
	if len(m.page.rows) > 0 {
		first, last := m.page.span(m.chosen)
		if m.chosen == 0 && last < m.room() {
			first = 0
		}
		m.top = min(max(m.top, last-m.room()+1), first)
	}
	m.top = m.clamp(m.top, len(m.page.lines))
}

// step moves n rows; past the last or the first it scrolls, to what has no row.
func (m *program) step(n int) {
	if to := m.chosen + n; to >= 0 && to < len(m.page.rows) {
		m.choose(to)
		return
	}
	m.top = m.clamp(m.top+n, len(m.page.lines))
}

// leap moves to the first row of the next section that has one, or of the one before.
func (m *program) leap(by int) {
	rows := m.page.rows
	start := func(i int) int {
		for i > 0 && rows[i-1].section == rows[i].section {
			i--
		}
		return i
	}
	if len(rows) == 0 {
		return
	}
	if by < 0 {
		if at := start(m.chosen); at < m.chosen || at == 0 {
			m.choose(at)
		} else {
			m.choose(start(at - 1))
		}
		return
	}
	for i := m.chosen; i < len(rows); i++ {
		if rows[i].section != rows[m.chosen].section {
			m.choose(i)
			return
		}
	}
}

// screen moves a screen down, or up when by is -1.
func (m *program) screen(by int) {
	n := m.chosen + by
	if n < 0 || n >= len(m.page.rows) {
		m.top = m.clamp(m.top+by*m.room(), len(m.page.lines))
		return
	}
	from, _ := m.page.span(m.chosen)
	for n+by >= 0 && n+by < len(m.page.rows) {
		if at, _ := m.page.span(n + by); max(at-from, from-at) > m.room() {
			break
		}
		n += by
	}
	m.choose(n)
}

// Update implements tea.Model.
func (m *program) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	room, seen := m.room(), m.sees()
	cmd := m.update(msg)
	if m.room() != room { // the lines under the view came or went: the row stays in sight
		if m.top = m.clamp(m.top, len(m.page.lines)); seen && !m.sees() {
			m.choose(m.chosen)
		}
		if m.opened != nil {
			m.opened.top = m.clamp(m.opened.top, len(m.opened.lines))
		}
	}
	return m, cmd
}

// sees reports whether the screen has the row the developer is on, whole.
func (m *program) sees() bool {
	if m.chosen >= len(m.page.rows) {
		return false
	}
	from, to := m.page.span(m.chosen)
	return from >= m.top && to < m.top+m.room()
}

func (m *program) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.draw()
		m.choose(m.chosen)
		if m.opened != nil {
			m.drawOpened()
		}
	case lookMsg:
		return m.look()
	case sameMsg:
		return m.next()
	case watchMsg:
		m.watch = msg.watch
		return m.next()
	case readMsg:
		if msg.reloaded != nil {
			m.o.apply(*msg.reloaded)
			if m.opened != nil {
				m.opened.diff = nil
			}
		}
		m.watch = msg.watch
		m.took(msg)
		cmd := m.readDiff()
		if m.opened != nil {
			m.drawOpened()
		}
		return tea.Batch(m.next(), cmd)
	case diffMsg:
		m.tookDiff(msg)
	case endMsg:
		m.finished(msg.run)
	case editedMsg:
		return m.edited(msg.d, msg.err)
	case tea.PasteMsg:
		m.paste(msg.Content)
	case tea.KeyPressMsg:
		m.said = ""
		if msg.String() == "ctrl+c" {
			return tea.Quit
		}
		if m.dialog != nil {
			return m.keyIn(m.dialog, msg)
		}
		return m.key(msg.String())
	}
	return nil
}

func (m *program) key(k string) tea.Cmd {
	switch k {
	case "q":
		return tea.Quit
	case "a":
		return m.act()
	case "p":
		m.choice(viewmodel.ProfileID, m.view.Profile.InForce)
		return nil
	case "v":
		if m.view.View.Moot() {
			m.said = "the config has no [profile.<name>] to narrow the view to"
			return nil
		}
		m.choice(viewmodel.ViewID, m.view.View.InForce)
		return nil
	case "x":
		m.abandon()
		return nil
	case "r":
		m.again = true
		return nil
	}
	if o := m.opened; o != nil {
		to := o.top
		switch k {
		case "esc", "backspace", "left", "h":
			m.opened = nil
			return nil
		case "down", "j":
			to++
		case "up", "k":
			to--
		case "pgdown", "space":
			to += m.room()
		case "pgup":
			to -= m.room()
		case "home", "g":
			to = 0
		case "end", "G":
			to = len(o.lines)
		}
		o.top = m.clamp(to, len(o.lines))
		return nil
	}
	switch k {
	case "esc":
		m.dismiss()
	case "down", "j":
		m.step(1)
	case "up", "k":
		m.step(-1)
	case "tab", "right", "l":
		m.leap(1)
	case "shift+tab", "left", "h":
		m.leap(-1)
	case "pgdown", "space":
		m.screen(1)
	case "pgup":
		m.screen(-1)
	case "home", "g":
		m.choose(0)
		m.top = 0
	case "end", "G":
		m.choose(len(m.page.rows))
		m.top = m.clamp(len(m.page.lines), len(m.page.lines))
	case "enter":
		if m.chosen < len(m.page.rows) {
			row := m.page.rows[m.chosen].row
			m.opened = &opened{record: m.records[row.ID], row: row}
			cmd := m.readDiff()
			m.drawOpened()
			return cmd
		}
	}
	return nil
}

// View implements tea.Model.
func (m *program) View() tea.View {
	v := tea.NewView(m.screenText())
	v.AltScreen = true
	if m.dialog != nil {
		_, v.Cursor = m.dialogView(m.dialog)
	}
	return v
}

// screenText is what the terminal shows, never more than its lines and columns.
func (m *program) screenText() string {
	lines, top := m.page.lines, m.top
	if m.opened != nil {
		lines, top = m.opened.lines, m.opened.top
	}
	if m.dialog != nil {
		lines, _ = m.dialogView(m.dialog)
		top = 0
	}
	out := make([]string, 0, m.height)
	for _, l := range lines[min(top, len(lines)):min(top+m.room(), len(lines))] {
		if m.opened == nil && m.dialog == nil && l.row >= 0 && l.row == m.chosen {
			l.style = chosen
			if first := len(out) == 0 || lines[top+len(out)-1].row != l.row; first {
				// cursor and gutter have equal length, so byte spans stay valid.
				l.text = cursor + strings.TrimPrefix(l.text, gutter)
			}
		}
		out = append(out, m.paint(l))
	}
	if bars := m.bars(); len(bars) > 0 {
		for len(out) < m.room() {
			out = append(out, "")
		}
		for _, l := range bars {
			out = append(out, m.paint(l))
		}
	}
	return strings.Join(out, "\n")
}

// ansiStyle is the SGR style for st, nil when plain.
func ansiStyle(st style) ansi.Style {
	var s ansi.Style
	switch st {
	case heading:
		return s.Bold().ForegroundColor(ansi.Cyan)
	case dim:
		return s.Faint()
	case alert:
		return s.Bold().ForegroundColor(ansi.Yellow)
	case good:
		return s.ForegroundColor(ansi.Green)
	case chosen:
		return s.Bold()
	case action:
		return s.ForegroundColor(ansi.Magenta)
	case caution:
		return s.ForegroundColor(ansi.Yellow)
	default:
		return nil
	}
}

// spanStyle is the SGR style of a span on a line styled with lineStyle: a chosen row keeps its
// emphasis alongside the span's colour.
func spanStyle(lineStyle, st style) ansi.Style {
	if lineStyle == chosen {
		return slices.Concat(ansiStyle(lineStyle), ansiStyle(st))
	}
	return ansiStyle(st)
}

// paint is l cut to the terminal's width, and coloured when it has colour.
func (m *program) paint(l line) string {
	l = fitLine(l, max(m.width, 1))
	if !m.o.Color || l.text == "" {
		return l.text
	}
	base := ansiStyle(l.style)
	styled := func(st ansi.Style, s string) string {
		if s == "" || len(st) == 0 {
			return s
		}
		return st.Styled(s)
	}
	var b strings.Builder
	at := 0
	for _, sp := range l.spans {
		if sp.from > at {
			b.WriteString(styled(base, l.text[at:sp.from]))
		}
		b.WriteString(styled(spanStyle(l.style, sp.style), l.text[sp.from:sp.to]))
		at = sp.to
	}
	if at < len(l.text) {
		b.WriteString(styled(base, l.text[at:]))
	}
	return b.String()
}
