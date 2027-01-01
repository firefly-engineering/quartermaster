package dash

import (
	"bytes"
	"embed"
	"errors"
	"flag"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

var update = flag.Bool("update", false, "rewrite the golden file; the new one is embedded at the next build")

// Embedded, not opened by a relative path, which would key Go's test cache by the checkout.
//
//go:embed testdata/vault
var vaultFS embed.FS

//go:embed testdata/dash.golden
var golden string

//go:embed testdata/dash-color.golden
var colorGolden string

var now = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

const pulse = `{"at": "2026-12-20T08:59:00Z", "cap": 4, "budgets": [
	{"account": "work", "over": true, "taken": "2026-12-20T08:55:00Z", "windows": [
		{"name": "5h", "used": 0.62, "elapsed": 0.5, "reset": "2026-12-20T11:30:00Z"},
		{"name": "weekly", "used": 1.0, "elapsed": 0.75, "reset": "2026-12-21T18:00:00Z"}]},
	{"account": "antigravity", "pool": "Claude and GPT models", "windows": [
		{"name": "weekly", "used": 0.14, "elapsed": 0.18, "reset": "2026-12-25T00:00:00Z"},
		{"name": "5h", "used": 0}]},
	{"account": "agy", "pool": "Gemini Models", "unknown": "agy not found"}]}`

// fixture is the options of a dashboard over a copy of testdata/vault, whose clock stands still:
// the poll's interval never elapses.
func fixture(t *testing.T) (o Options, vault string) {
	t.Helper()
	repo, state := t.TempDir(), t.TempDir()
	vault = filepath.Join(repo, "worklog")
	src, err := fs.Sub(vaultFS, "testdata/vault")
	if err == nil {
		err = os.CopyFS(vault, src)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(state, "pulse.json"), []byte(pulse), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	d := tools.Deps{Now: clock, StateDir: state, Config: config.Config{
		Vault:       config.Vault{Repo: repo, Dir: "worklog"},
		Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
		TierMinimum: map[string]string{"default": "haiku", "complex-implementation": "opus"},
	}}
	return Options{Read: d.DashboardView, Sources: d.DashboardSources(), Now: clock, Width: 80, Height: 24, Watch: time.Millisecond}, vault
}

func printed(t *testing.T, o Options) string {
	t.Helper()
	var b bytes.Buffer
	if err := Print(&b, o); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestPrintShowsEverySectionInOrder(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	got := printed(t, o)
	if *update {
		if err := os.WriteFile("testdata/dash.golden", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got != golden {
		t.Errorf("got:\n%s\nwant (go test -update rewrites it):\n%s", got, golden)
	}
	rest := got
	for _, s := range slices.Concat([]string{"Pulse"}, viewmodel.PageSections,
		[]string{viewmodel.SectionLanded, viewmodel.SectionOpened, viewmodel.SectionMoving}) {
		_, after, ok := strings.Cut(rest, s+": ")
		if !ok {
			t.Fatalf("no %s after those before it", s)
		}
		rest = after
	}
}

// Each section shows the fields its Obsidian view has columns for, and no other. The icon, the title
// and the actions are not compared: every row here has them.
func TestFieldsAreThoseOfObsidiansViews(t *testing.T) {
	t.Parallel()
	row := viewmodel.Row{
		State: note.Dropped, Title: "a title", Repo: "acme/web", Batch: "pair", Stage: record.StageReview, Summary: "a summary",
		PR: "acme/web#3", Links: []string{"https://example.com"}, Model: "opus", Ask: "an ask", WaitsFor: "a reason",
		Since: now.Add(-3 * time.Hour).Format(record.SinceLayout),
		Held:  "no agent", HeldSince: now.Add(-2 * time.Hour).Format(record.SinceLayout),
	}
	const inTitle = ""
	fields := map[string]string{ // what a column's field is here
		"formula.icon": inTitle, "formula.action": inTitle, "formula.waiting_action": inTitle, "formula.send_back": inTitle,
		"formula.day_item": inTitle, record.KeyTitle: inTitle,
		record.KeyState: row.State.String(), record.KeyRepo: row.Repo, record.KeyBatch: "batch pair", record.KeyStage: "stage review",
		record.KeySummary: row.Summary, record.KeyLinks: row.Links[0], "formula.pr": "PR " + row.PR, "formula.day_pr": "PR " + row.PR,
		"formula.model": "model opus", "formula.age": "waiting 3h", "formula.held": "publish held 2h: no agent", "formula.ask": row.Ask,
		"formula.day_dropped": "dropped: " + row.Summary, "formula.day_why": row.WaitsFor,
	}
	var base struct {
		Views []struct {
			Name  string
			Order []string
		}
	}
	if err := yaml.Unmarshal(dashboard.Base(config.Config{}), &base); err != nil {
		t.Fatal(err)
	}
	views := map[string][]string{}
	for _, v := range base.Views {
		views[v.Name] = v.Order
	}
	for _, s := range viewmodel.Of(viewmodel.In{}).Sections {
		cols, ok := views[s.Name]
		if !ok {
			t.Errorf("Obsidian has no view %s", s.Name)
			continue
		}
		var want []string
		for _, c := range cols {
			f, ok := fields[c]
			if !ok {
				t.Errorf("%s: unknown column %s: show its field, then say here how", s.Name, c)
			}
			if f != inTitle {
				want = append(want, f)
			}
		}
		s.Rows = []viewmodel.Row{row}
		var got []string
		for _, l := range pageOf(viewmodel.Model{Sections: []viewmodel.Section{s}}, now, 0).lines {
			if repo, ok := strings.CutPrefix(l.text, "-- "); ok {
				got = append(got, repo)
			} else if l.row >= 0 && strings.HasPrefix(l.text, indent) {
				got = append(got, strings.Split(strings.TrimSpace(l.text), sep)...)
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s shows %q, Obsidian's view %q", s.Name, got, want)
		}
	}
}

// What a record holds cannot steer the terminal.
func TestRecordTextIsInert(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	m := started(t, o)
	for i, p := range m.page.rows {
		if p.row.ID == "pinned" {
			m.choose(i)
			press(m, "enter")
			break
		}
	}
	for _, s := range []string{printed(t, o), m.screenText()} {
		if !strings.Contains(s, "日本語") || strings.ContainsAny(s, "\x1b\x07\u202e") {
			t.Errorf("not the record, or not inert:\n%q", s)
		}
	}
}

func TestPrintFails(t *testing.T) {
	t.Parallel()
	o := Options{Now: time.Now, Read: func() (viewmodel.In, []error, error) { return viewmodel.In{}, nil, errors.New("no vault") }}
	if err := Print(io.Discard, o); err == nil {
		t.Error("Print: no error")
	}
	if err := Run(o); err == nil {
		t.Error("Run: no error")
	}
}

// started is the dashboard of o after its first read.
func started(t *testing.T, o Options) *program {
	t.Helper()
	m := newModel(o)
	m.took(m.read(stamp(o.Sources)))
	if m.problem != "" {
		t.Fatal(m.problem)
	}
	return m
}

func press(m *program, keys ...string) {
	for _, k := range keys {
		send(m, k)
	}
}

// send presses the key k, named as the program names it.
func send(m *program, k string) tea.Cmd {
	codes := map[string]tea.Key{
		"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab},
		"shift+tab": {Code: tea.KeyTab, Mod: tea.ModShift}, "up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown},
		"pgup": {Code: tea.KeyPgUp}, "pgdown": {Code: tea.KeyPgDown}, "home": {Code: tea.KeyHome}, "end": {Code: tea.KeyEnd},
		"left": {Code: tea.KeyLeft}, "right": {Code: tea.KeyRight}, "backspace": {Code: tea.KeyBackspace},
		"delete": {Code: tea.KeyDelete}, "space": {Code: tea.KeySpace, Text: " "}, "ctrl+o": {Code: 'o', Mod: tea.ModCtrl},
	}
	key, ok := codes[k]
	if !ok {
		key = tea.Key{Code: rune(k[0]), Text: k}
	}
	_, cmd := m.Update(tea.KeyPressMsg(key))
	return cmd
}

func at(m *program) string { p := m.page.rows[m.chosen]; return p.section + "/" + p.row.ID }

func TestMovement(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	m := started(t, o)
	for _, step := range []struct{ key, want string }{
		{"down", viewmodel.SectionWaiting + "/web-1"},
		{"down", viewmodel.SectionWaiting + "/web-2"},
		{"up", viewmodel.SectionWaiting + "/web-1"},
		{"tab", viewmodel.SectionNext + "/web-3"},
		{"down", viewmodel.SectionNext + "/api-4"},
		{"shift+tab", viewmodel.SectionNext + "/web-3"},
		{"shift+tab", viewmodel.SectionWaiting + "/api-4"},
		{"up", viewmodel.SectionWaiting + "/api-4"},
		{"end", viewmodel.SectionMoving + "/web-1"},
		{"tab", viewmodel.SectionMoving + "/web-1"},
		{"home", viewmodel.SectionWaiting + "/api-4"},
	} {
		press(m, step.key)
		if got := at(m); got != step.want {
			t.Errorf("%s: at %s, want %s", step.key, got, step.want)
		}
		if s := m.screenText(); !strings.Contains(s, "\n"+cursor) {
			t.Errorf("%s: the row is not on the screen:\n%s", step.key, s)
		}
	}
	if s := m.screenText(); !strings.HasPrefix(s, "Pulse: design session\n") {
		t.Errorf("the first row does not show the pulse:\n%s", s)
	}
}

func TestDetailShowsOpenBlockingRecommendations(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	o.Height = 200
	m := started(t, o)
	press(m, "down", "enter")
	s := m.screenText()
	_, open, ok := strings.Cut(s, "== Open blocking recommendations: 1 ==\n")
	if !ok || !strings.HasPrefix(open, "- blocking, round 2: main.go:12: the lock is never released\n") {
		t.Errorf("no open blocking recommendation:\n%s", s)
	}
	for _, want := range []string{
		"Refused by the reviewer\n", "offers: [review] [send back]\n", "gate: review\n",
		"\nreview before publishing: review: main.go:12: the lock is never released\n",
		"- blocking, round 1: main.go:3: name the constant [done]\n", "- advice, round 2: util.go:7",
		"Free notes on the run.\n", "    - an indented point\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the detail lacks %q:\n%s", want, s)
		}
	}
	press(m, "esc")
	if m.opened != nil || at(m) != viewmodel.SectionWaiting+"/web-1" {
		t.Errorf("back at %s", at(m))
	}
}

// No size and no key makes a screen that is more than the terminal, or panics.
func TestAnySize(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	keys := []string{"end", "home", "pgdown", "down", "tab", "enter", "pgdown", "end", "down", "esc", "up", "shift+tab", "pgup", "enter", "home"}
	for _, color := range []bool{false, true} {
		o.Color = color
		m := started(t, o)
		for _, w := range []int{0, 1, 2, 3, 7, 20, 79, 80, 81, 300} {
			for _, h := range []int{0, 1, 2, 3, 4, 5, 10, 24, 200} {
				m.Update(tea.WindowSizeMsg{Width: w, Height: h})
				for _, k := range keys {
					press(m, k)
					s := m.screenText()
					if !color && strings.Contains(s, "\x1b") {
						t.Fatalf("%dx%d: an escape with no colour", w, h)
					}
					lines := strings.Split(s, "\n")
					if len(lines) > max(h, 1) {
						t.Fatalf("%dx%d after %s: %d lines", w, h, k, len(lines))
					}
					for _, l := range lines {
						if color {
							assertNoOpenEscape(t, l)
						}
						if ansi.StringWidth(l) > max(w, 1) {
							t.Fatalf("%dx%d after %s: %d cells: %q", w, h, k, ansi.StringWidth(l), l)
						}
					}
				}
				press(m, "esc")
			}
		}
	}
}

func TestEmptyVaultScrolls(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	items := filepath.Join(vault, "items")
	if err := errors.Join(os.RemoveAll(items), os.Mkdir(items, 0o755)); err != nil {
		t.Fatal(err)
	}
	o.Height = 10
	m := started(t, o)
	press(m, "enter", "tab", "shift+tab", "down", "pgdown", "end")
	if s := m.screenText(); !strings.Contains(s, viewmodel.SectionMoving+": none") {
		t.Errorf("the last section cannot be reached:\n%s", s)
	}
}

// A read that fails leaves the view and the row, and says so; the next that works says no more.
func TestFailedReadKeepsTheView(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	m := started(t, o)
	press(m, "down")
	before := m.screenText()
	if err := os.Rename(vault, vault+".away"); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	body := func(s string) string { return strings.Join(strings.Split(s, "\n")[:22], "\n") }
	after := m.screenText()
	if body(after) != body(before) || !strings.Contains(after, "! not read, this is the view of 09:00:00: ") {
		t.Errorf("after a failed read:\n%s", after)
	}
	if err := os.Rename(vault+".away", vault); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	if got := m.screenText(); got != before {
		t.Errorf("after a read that works again:\n%s", got)
	}
	if err := os.WriteFile(filepath.Join(vault, "items", "bad.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	if got := m.screenText(); body(got) != body(before) || !strings.Contains(got, "! record not read: bad") {
		t.Errorf("with a record that does not parse:\n%s", got)
	}
}

// What has no row, above the first and below the last, is reached by scrolling, and a read that
// finds the same rows leaves the screen where it was.
func TestScrollingPastTheRows(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	for _, id := range []string{"api-5", "api-8", "web-1", "web-7"} { // the day's
		if err := os.Remove(filepath.Join(vault, "items", id+".md")); err != nil {
			t.Fatal(err)
		}
	}
	o.Height = 8
	m := started(t, o)
	stays := func(key, want string) {
		t.Helper()
		press(m, key)
		before := m.screenText()
		if !strings.Contains(before, want) {
			t.Errorf("%s does not show %q:\n%s", key, want, before)
		}
		m.again = true
		m.Update(m.look()())
		if after := m.screenText(); after != before {
			t.Errorf("a read after %s moved the screen to:\n%s", key, after)
		}
	}
	last := viewmodel.SectionMoving + ": none"
	stays("end", last)
	stays("home", "Pulse: ")
	press(m, "end", "up", "down")
	press(m, "pgdown", "pgdown", "pgdown")
	stays("pgdown", last)
}

// The detail offers what its record does now: nothing, once it is closed.
func TestDetailOffersNothingStale(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	m := started(t, o)
	press(m, "down", "enter")
	path := filepath.Join(vault, "items", "web-1.md")
	replace(t, path, "phase: refused\n", "closed: 2026-12-19\n")
	replace(t, path, "state: WAITING\n", "state: DONE\n")
	m.Update(m.look()())
	if s := m.screenText(); !strings.Contains(s, "state: DONE") || strings.Contains(s, "offers: ") || strings.Contains(s, "waits on you: ") {
		t.Errorf("the detail of a closed record:\n%s", s)
	}
}

// The detail follows its record, and stays when the record cannot be read or goes, saying which.
func TestDetailFollowsItsRecord(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	m := started(t, o)
	press(m, "down", "enter")
	path := filepath.Join(vault, "items", "web-1.md")
	replace(t, path, "Refused by the reviewer", "Another title")
	m.Update(m.look()())
	if s := m.screenText(); !strings.HasPrefix(s, "Another title\n") {
		t.Errorf("the detail is of the old record:\n%s", s)
	}
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, path, "state: WAITING\n", "state: [\n")
	m.Update(m.look()())
	if s := m.screenText(); !strings.HasPrefix(s, "! this record is not readable; this is how it was\nAnother title\n") ||
		!strings.Contains(s, "! record not read: web-1") {
		t.Errorf("the detail of a record that does not parse:\n%s", s)
	}
	if err := os.WriteFile(path, whole, 0o644); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	if s := m.screenText(); !strings.HasPrefix(s, "Another title\n") {
		t.Errorf("the detail of a record that parses again:\n%s", s)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m.Update(m.look()())
	if s := m.screenText(); !strings.HasPrefix(s, "! this record is gone") || !strings.Contains(s, "Another title") {
		t.Errorf("the detail of a record that is gone:\n%s", s)
	}
}

// replace changes a record as the engine does: a file beside it, renamed into its place.
func replace(t *testing.T, path, was, is string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(path+".tmp.1", bytes.ReplaceAll(b, []byte(was), []byte(is)), 0o644)
	}
	if err == nil {
		err = os.Rename(path+".tmp.1", path)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// screen is a terminal's output, read while the program writes it.
type screen struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *screen) wait(t *testing.T, text string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		ok := strings.Contains(s.b.String(), text)
		s.mu.Unlock()
		if ok {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Fatalf("%q never shown in:\n%q", text, s.b.String())
}

// The whole program: a record changed on disk is on the next screen, though the clock, and so the
// poll's interval, stands still.
func TestRunShowsAChangedRecord(t *testing.T) {
	t.Parallel()
	o, vault := fixture(t)
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var out screen
	o.In, o.Out, o.Env = in, &out, []string{"TERM=xterm-256color"}
	done := make(chan error, 1)
	go func() { done <- Run(o) }()
	out.wait(t, "Its agent waits at a prompt")
	replace(t, filepath.Join(vault, "items", "web-2.md"), "Its agent waits at a prompt", "QZXJQZXJ")
	out.wait(t, "QZXJQZXJ")
	if _, err := keys.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("q does not quit")
	}
}

// The view model stays free of the terminal library (ADR 0031).
func TestViewModelHasNoTerminalLibrary(t *testing.T) {
	t.Parallel()
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps",
		"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel").Output()
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.Lines(string(out)) {
		if strings.HasPrefix(l, "charm.land/") || strings.HasPrefix(l, "github.com/charmbracelet/") {
			t.Errorf("viewmodel depends on %s", strings.TrimSpace(l))
		}
	}
}

// assertNoOpenEscape checks that every ESC in s starts a complete SGR sequence (\x1b[...m) and
// that no style is left open at the end of s.
func assertNoOpenEscape(t *testing.T, s string) {
	t.Helper()
	open := false
	for i := 0; i < len(s); {
		if s[i] != '\x1b' {
			i++
			continue
		}
		if i+1 >= len(s) || s[i+1] != '[' {
			t.Fatalf("incomplete or non-CSI escape at byte %d in %q", i, s)
		}
		j := i + 2
		for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
			j++
		}
		if j >= len(s) || s[j] != 'm' {
			t.Fatalf("unterminated SGR escape at byte %d in %q", i, s)
		}
		params := s[i+2 : j]
		open = params != "" && params != "0"
		i = j + 1
	}
	if open {
		t.Fatalf("SGR escape left open at end of %q", s)
	}
}

// A page with colour on styles each action label apart from its line, giving confirming actions a
// warning look and every other one common look, on both chosen and unchosen rows; stripping colour
// leaves the no-colour screen byte for byte.
func TestColorPageGolden(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	o.Width, o.Height = 80, 100

	plainOpt := o
	plainOpt.Color = false
	plainModel := started(t, plainOpt)
	press(plainModel, "down") // choose web-1 ("Refused by the reviewer"): [review] [send back]
	plainScreen := plainModel.screenText()

	colorOpt := o
	colorOpt.Color = true
	colorModel := started(t, colorOpt)
	press(colorModel, "down")
	got := colorModel.screenText()

	if ansi.Strip(got) != plainScreen {
		t.Errorf("stripping ANSI differs from no-colour screen:\ngot:\n%s\nwant:\n%s", ansi.Strip(got), plainScreen)
	}
	for _, l := range strings.Split(got, "\n") {
		assertNoOpenEscape(t, l)
	}

	// Find the chosen row (with cursor) and an unchosen row for the same refused record.
	var chosenLine, unchosenLine string
	for _, l := range strings.Split(got, "\n") {
		stripped := ansi.Strip(l)
		if !strings.Contains(stripped, "Refused by the reviewer") {
			continue
		}
		if strings.HasPrefix(stripped, cursor) {
			chosenLine = l
		} else if unchosenLine == "" {
			unchosenLine = l
		}
	}
	if chosenLine == "" || unchosenLine == "" {
		t.Fatalf("missing chosen (%q) or unchosen (%q) refused row", chosenLine, unchosenLine)
	}

	firstAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[review]")
	secondAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[send back]")
	chosenFirstAct := ansi.Style{}.Bold().ForegroundColor(ansi.Magenta).Styled("[review]")
	chosenSecondAct := ansi.Style{}.Bold().ForegroundColor(ansi.Magenta).Styled("[send back]")

	if !strings.Contains(unchosenLine, firstAct) || !strings.Contains(unchosenLine, secondAct) {
		t.Errorf("unchosen row actions not styled as expected:\ngot: %q\nwant %q and %q", unchosenLine, firstAct, secondAct)
	}
	if !strings.Contains(chosenLine, chosenFirstAct) || !strings.Contains(chosenLine, chosenSecondAct) {
		t.Errorf("chosen row actions not styled as expected:\ngot: %q\nwant %q and %q", chosenLine, chosenFirstAct, chosenSecondAct)
	}
	chosenTitle := ansi.Style{}.Bold().Styled("> ⏳ Refused by the reviewer  ")
	if !strings.HasPrefix(chosenLine, chosenTitle) {
		t.Errorf("chosen row title not styled as chosen:\ngot: %q\nwant prefix %q", chosenLine, chosenTitle)
	}

	// ESC is written as \x1b in the golden file so escape sequences stay readable in diffs.
	escaped := strings.ReplaceAll(got, "\x1b", `\x1b`) + "\n"
	if *update {
		if err := os.WriteFile("testdata/dash-color.golden", []byte(escaped), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if escaped != colorGolden {
		t.Errorf("got:\n%s\nwant (go test -update rewrites it):\n%s", escaped, colorGolden)
	}
}

// A row narrower than its actions never leaves an escape open, fits within the terminal's width,
// styles the kept prefix up to the cut, and matches the no-colour text byte for byte once escapes
// are stripped.
func TestNarrowRowActions(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	plainOpt, colorOpt := o, o
	plainOpt.Height, plainOpt.Color = 40, false
	colorOpt.Height, colorOpt.Color = 40, true
	pm := started(t, plainOpt)
	cm := started(t, colorOpt)

	for _, chooseRefused := range []bool{false, true} {
		if chooseRefused {
			press(pm, "down")
			press(cm, "down")
		}
		for w := 1; w <= 60; w++ {
			pm.Update(tea.WindowSizeMsg{Width: w, Height: 40})
			cm.Update(tea.WindowSizeMsg{Width: w, Height: 40})
			plainScreen := pm.screenText()
			colorScreen := cm.screenText()

			if ansi.Strip(colorScreen) != plainScreen {
				t.Fatalf("w=%d chosen=%v: stripped colour differs from plain:\ngot:  %q\nwant: %q", w, chooseRefused, ansi.Strip(colorScreen), plainScreen)
			}
			for _, l := range strings.Split(colorScreen, "\n") {
				assertNoOpenEscape(t, l)
				if gotW := ansi.StringWidth(l); gotW > w {
					t.Fatalf("w=%d chosen=%v: line width %d > %d: %q", w, chooseRefused, gotW, w, l)
				}
				// When the refused row itself is narrower than its actions, its visible width hits w
				// and the visible label prefix is still styled with no open escape.
				if strings.Contains(ansi.Strip(l), "[send") && strings.HasSuffix(ansi.Strip(l), "…") {
					if gotW := ansi.StringWidth(l); gotW != w {
						t.Fatalf("w=%d chosen=%v: truncated action row width %d != %d: %q", w, chooseRefused, gotW, w, l)
					}
					if !strings.Contains(l, "\x1b[") {
						t.Fatalf("w=%d chosen=%v: truncated action lost styling: %q", w, chooseRefused, l)
					}
				}
			}
			// Explicit checks on mid-label cuts of web-1 ("  ⏳ …  [review] [send back]").
			if w == 14 {
				wantAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[revi")
				if chooseRefused {
					wantAct = ansi.Style{}.Bold().ForegroundColor(ansi.Magenta).Styled("[revi")
				}
				if !strings.Contains(colorScreen, wantAct) {
					t.Errorf("w=14 chosen=%v: cut normal action not styled up to ellipsis:\ngot: %q\nwant: %q", chooseRefused, colorScreen, wantAct)
				}
			}
			if w == 25 {
				wantAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[send b")
				if chooseRefused {
					wantAct = ansi.Style{}.Bold().ForegroundColor(ansi.Magenta).Styled("[send b")
				}
				if !strings.Contains(colorScreen, wantAct) {
					t.Errorf("w=25 chosen=%v: cut second action not styled up to ellipsis:\ngot: %q\nwant: %q", chooseRefused, colorScreen, wantAct)
				}
			}
		}
	}
}

// styledText joins the text of every SGR-styled slice matching st in s.
func styledText(s string, st ansi.Style) string {
	open := st.String()
	var b strings.Builder
	for {
		_, after, ok := strings.Cut(s, open)
		if !ok {
			return b.String()
		}
		seg, rest, ok := strings.Cut(after, ansi.ResetStyle)
		if !ok {
			return b.String()
		}
		b.WriteString(seg)
		s = rest
	}
}

// The detail page styles its action labels the same way a row does, including when wrapped across
// narrow widths.
func TestDetailActionsStyled(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	plainOpt, colorOpt := o, o
	plainOpt.Width, plainOpt.Height, plainOpt.Color = 80, 100, false
	colorOpt.Width, colorOpt.Height, colorOpt.Color = 80, 100, true
	pm := started(t, plainOpt)
	cm := started(t, colorOpt)
	press(pm, "down", "enter") // detail of web-1: offers: [review] [send back]
	press(cm, "down", "enter")

	firstAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[review]")
	secondAct := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[send back]")
	wantOffers := "offers: " + firstAct + " " + secondAct
	if s := cm.screenText(); !strings.Contains(s, wantOffers+"\n") {
		t.Errorf("detail offers line not styled like a row:\nwant: %q\ngot:\n%s", wantOffers, s)
	}

	// Narrow widths wrap offers across lines without losing styling or leaving escapes open.
	for w := 1; w <= 40; w++ {
		pm.Update(tea.WindowSizeMsg{Width: w, Height: 100})
		cm.Update(tea.WindowSizeMsg{Width: w, Height: 100})

		ps, cs := pm.screenText(), cm.screenText()
		if ansi.Strip(cs) != ps {
			t.Fatalf("detail w=%d: stripped colour differs from plain:\ngot:\n%s\nwant:\n%s", w, ansi.Strip(cs), ps)
		}
		for _, l := range strings.Split(cs, "\n") {
			assertNoOpenEscape(t, l)
			if gotW := ansi.StringWidth(l); gotW > w {
				t.Fatalf("detail w=%d: line width %d > %d: %q", w, gotW, w, l)
			}
		}
		want := "[review][sendback]"
		if strings.Contains(ps, "send back") {
			want = "[review][send back]"
		}
		if got := styledText(cs, ansiStyle(action)); got != want {
			t.Fatalf("detail w=%d: styled actions = %q, want %q\nscreen:\n%q", w, got, want, cs)
		}
	}

	// At width 8, "[send back]" splits across lines and both halves stay in the actions' colour.
	cm.Update(tea.WindowSizeMsg{Width: 8, Height: 100})
	ns := cm.screenText()
	wantHalf1 := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("[send")
	wantHalf2 := ansi.Style{}.ForegroundColor(ansi.Magenta).Styled("back]")
	if !strings.Contains(ns, wantHalf1) || !strings.Contains(ns, wantHalf2) {
		t.Errorf("wrapped action lost its style at width 8:\ngot:\n%q", ns)
	}
}

// The detail shows the comments of the developer's last review, each with its answer or that it has none.
func TestDetailShowsTheAnswers(t *testing.T) {
	t.Parallel()
	r := &record.Record{ID: "a", Title: "T"}
	r.DevReview = &runlog.DevReview{Comments: []runlog.DevComment{{At: "a.go:3", Text: "Why\nso?", Answer: "It is needed."}, {Text: "Split it."}}}
	var b strings.Builder
	for _, l := range detailOf(r, viewmodel.Row{}, nil, time.Time{}, 0) {
		b.WriteString(l.text + "\n")
	}
	if want := "== Comments of your last review: 2 ==\n1. a.go:3: Why so? [answer: It is needed.]\n2. Split it. [not answered]\n"; !strings.Contains(b.String(), want) {
		t.Errorf("the detail lacks %q:\n%s", want, b.String())
	}
}

// The detail shows the harness version beside the model and harness when recorded, and omits it when empty.
func TestDetailShowsHarnessVersion(t *testing.T) {
	t.Parallel()
	render := func(r *record.Record, row viewmodel.Row) string {
		var b strings.Builder
		for _, l := range detailOf(r, row, nil, time.Time{}, 0) {
			b.WriteString(l.text + "\n")
		}
		return b.String()
	}
	r := &record.Record{ID: "a", Title: "T"}
	r.Model, r.Harness, r.HarnessVersion = "claude-sonnet", "claude", "2.1.318"
	got := render(r, viewmodel.Row{Model: r.Model})
	if want := "model: claude-sonnet\nharness: claude\nharness_version: 2.1.318\n"; !strings.Contains(got, want) {
		t.Errorf("detail lacks %q:\n%s", want, got)
	}
	r.HarnessVersion = ""
	if got := render(r, viewmodel.Row{Model: r.Model}); strings.Contains(got, "harness_version") {
		t.Errorf("empty version shown:\n%s", got)
	}
}
