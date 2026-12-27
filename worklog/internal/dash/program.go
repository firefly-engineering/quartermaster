package dash

import (
	"errors"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// program is the terminal's state: the last view read, where the developer is in it, and the record
// they opened.
type program struct {
	o             Options
	width, height int

	view    viewmodel.Model
	records map[string]*record.Record
	at      time.Time // when view was read
	problem string    // what is wrong with the last read, "" for nothing

	stamp string // the sources as the last read found them, "" to read again
	again bool   // the developer asked for a read

	page   page
	chosen int // the index in page.rows
	top    int // the first line shown

	opened *opened // nil on the dashboard
}

// opened is the record whose detail is shown, kept as last read when the vault has it no more or it
// cannot be read.
type opened struct {
	record *record.Record
	row    viewmodel.Row
	stale  string // why record is not what the vault has now, "" when it is
	lines  []line
	top    int
}

// The messages: it is time to look at the sources, a look that found nothing to read, and a read.
type (
	lookMsg struct{}
	sameMsg struct{}
	readMsg struct {
		in       viewmodel.In
		warnings []error
		err      error
		stamp    string
		at       time.Time
	}
)

func newModel(o Options) *program { return &program{o: o, width: o.Width, height: o.Height} }

// Init implements tea.Model.
func (m *program) Init() tea.Cmd { return m.next() }

// next looks at the sources after a while. One look or read is under way at a time.
func (m *program) next() tea.Cmd {
	return tea.Tick(m.o.watch(), func(time.Time) tea.Msg { return lookMsg{} })
}

// look reads when the sources changed, the developer asked or the last read is old.
func (m *program) look() tea.Cmd {
	was, due := m.stamp, m.again || m.o.Now().Sub(m.at) >= PollEvery
	m.again = false
	return func() tea.Msg {
		is := stamp(m.o.Sources)
		if is == was && !due {
			return sameMsg{}
		}
		return m.read(is)
	}
}

// read reads the sources, whose stamp was taken before: a change meanwhile differs from it.
func (m *program) read(stamp string) tea.Msg {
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

// rowOf is the row of the record id in any section, one that offers nothing when none has it.
func (m *program) rowOf(id string) viewmodel.Row {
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
	o.lines = detailOf(o.record, o.row, m.o.Now(), m.width)
	if o.stale != "" {
		o.lines = append([]line{{text: fit("! this record is "+o.stale+"; this is how it was", m.width), style: alert, row: -1}}, o.lines...)
	}
	o.top = m.clamp(o.top, len(o.lines))
}

// bars are the lines under the view: the status and the keys, when there is room for them.
func (m *program) bars() int {
	if m.height < 4 {
		return 0
	}
	return 2
}

// room is how many lines of the view are shown.
func (m *program) room() int { return max(m.height-m.bars(), 1) }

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
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.draw()
		m.choose(m.chosen)
		if m.opened != nil {
			m.drawOpened()
		}
	case lookMsg:
		return m, m.look()
	case sameMsg:
		return m, m.next()
	case readMsg:
		m.took(msg)
		return m, m.next()
	case tea.KeyPressMsg:
		return m, m.key(msg.String())
	}
	return m, nil
}

func (m *program) key(k string) tea.Cmd {
	switch k {
	case "q", "ctrl+c":
		return tea.Quit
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
			m.drawOpened()
		}
	}
	return nil
}

// View implements tea.Model.
func (m *program) View() tea.View {
	v := tea.NewView(m.screenText())
	v.AltScreen = true
	return v
}

// screenText is what the terminal shows, never more than its lines and columns.
func (m *program) screenText() string {
	lines, top, keys := m.page.lines, m.top, "up/down row  tab section  enter detail  r read again  q quit"
	if m.opened != nil {
		lines, top, keys = m.opened.lines, m.opened.top, "up/down scroll  esc back  r read again  q quit"
	}
	out := make([]string, 0, m.height)
	for _, l := range lines[min(top, len(lines)):min(top+m.room(), len(lines))] {
		if m.opened == nil && l.row >= 0 && l.row == m.chosen {
			l.style = chosen
			if first := len(out) == 0 || lines[top+len(out)-1].row != l.row; first {
				l.text = cursor + strings.TrimPrefix(l.text, gutter)
			}
		}
		out = append(out, m.paint(l))
	}
	if m.bars() > 0 {
		for len(out) < m.room() {
			out = append(out, "")
		}
		status := line{text: "read at " + m.at.Format(time.TimeOnly), style: dim}
		if m.problem != "" {
			status = line{text: "! " + m.problem, style: alert}
		}
		out = append(out, m.paint(status), m.paint(line{text: keys, style: dim}))
	}
	return strings.Join(out, "\n")
}

// paint is l cut to the terminal's width, and coloured when it has colour.
func (m *program) paint(l line) string {
	s := fit(l.text, max(m.width, 1))
	if !m.o.Color || s == "" {
		return s
	}
	var st ansi.Style
	switch l.style {
	case heading:
		st = st.Bold().ForegroundColor(ansi.Cyan)
	case dim:
		st = st.Faint()
	case alert:
		st = st.Bold().ForegroundColor(ansi.Yellow)
	case chosen:
		st = st.Bold()
	default:
		return s
	}
	return st.Styled(s)
}
