package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// monday is 2026-10-19, the Monday after the fixture's Friday.
var monday = time.Date(2026, 10, 19, 8, 30, 0, 0, time.UTC)

// sections are the day sections of a journal, as day_open writes them under its objectives.
const sections = "\n## Landed\n\n![[Work items.base#Landed]]\n\n## Opened\n\n![[Work items.base#Opened]]\n\n" +
	"## Still moving\n\n![[Work items.base#Still moving]]\n"

// newDeps makes a vault at <repo>/worklog holding files, keyed by name, and Deps on it with the
// clock stopped at now. With jj the repo passes for a jj repo, whose commits are recorded.
func newDeps(t *testing.T, now time.Time, files map[string]string, jj bool) Deps {
	t.Helper()
	repo := t.TempDir()
	vault := filepath.Join(repo, "worklog")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range files {
		p := filepath.Join(vault, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := Deps{
		Config:      config.Config{Vault: config.Vault{Repo: repo, Dir: "worklog", Name: "worklog"}},
		Now:         func() time.Time { return now },
		Environment: environment.Set{Default: environmenttest.New(t)},
		TempDir:     t.TempDir(),
	}
	if !jj {
		return d
	}
	// A .jj directory is what makes the engine commit; the committer records the commits.
	if err := os.Mkdir(filepath.Join(repo, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.Host.JJ = recordingJJ(t, repo, nil)
	return d
}

// onHost has d's runs work in playpen, with d's configuration and programs as they are now, for a
// test whose checkouts are on disk.
func (d *Deps) onHost(t *testing.T) {
	t.Helper()
	d.Environment = environment.Set{Default: sandbox.New(d.Config, d.Host, sandbox.Paths{Dir: t.TempDir()})}
}

func (d Deps) note(t *testing.T, date string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.Config.Vault.Repo, "worklog", date+".md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDayOpenAfterWeekend opens Monday from Friday's note: the empty Sunday note, the later
// note and the undated file are not the previous note.
func TestDayOpenAfterWeekend(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{
		"2026-10-15.md": "# Worklog — 2026-10-15\n",
		"2026-10-16.md": string(readFixture(t)),
		"2026-10-18.md": "\n \n",
		"2026-10-20.md": "# Worklog — 2026-10-20\n",
		"ideas.md":      "# Ideas\n",
	}, true)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Date != "2026-10-19" || out.Previous != "2026-10-16" || !out.Committed || out.Added != 2 || out.Prepared {
		t.Fatalf("got %+v", out)
	}
	// The unmet objectives only: the done and the missed one stay behind.
	if len(out.Objectives) != 2 || out.Objectives[0].Objective != "Ship the login page (acme/web)" ||
		out.Objectives[1].Objective != "Upgrade the runner (acme/infra)" || out.Objectives[1].State != "WAITING" {
		t.Fatalf("objectives %+v", out.Objectives)
	}
	if out.Status.Label != "open" || out.Status.Time != "08:30" ||
		!strings.Contains(out.Status.Text, "from 2026-10-16: 2 unmet objectives carried") {
		t.Fatalf("status %+v", out.Status)
	}
	src := d.note(t, "2026-10-19")
	const want = "---\ndate: 2026-10-19\nprevious: \"[[2026-10-16]]\"\nprojects: []\ntags:\n  - worklog\n---\n\n" +
		"# Worklog — 2026-10-19\n\n**08:30 UTC, open:** Opened from 2026-10-16: 2 unmet objectives carried, then set the day's objectives. " +
		"The open work is on the dashboard.\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n" +
		"| Ship the login page (acme/web) | [web#12](https://github.com/acme/web/issues/12) closed | 🔍 stack in review |\n" +
		"| Upgrade the runner (acme/infra) | runner on v3 | ⏳ waits on the vendor |\n" + sections
	if src != want {
		t.Fatalf("journal:\n%s\nwant:\n%s", src, want)
	}
	n, err := note.Parse([]byte(src))
	if err != nil {
		t.Fatalf("the new journal does not parse: %v\n%s", err, src)
	}
	if n.Next != nil || n.CarryOver != nil || n.Process != nil || len(n.Projects) != 0 {
		t.Fatalf("a journal holds no Next, carry-over, Process or buckets:\n%s", src)
	}
	log := d.head(t)
	if !strings.HasPrefix(log, "worklog(2026-10-19): day_open: open from 2026-10-16, 2 objectives carried") {
		t.Fatalf("commit %q", log)
	}
}

// TestDayOpenKeepsObsidianRows carries a padded table's rows as written, and not its blank row.
func TestDayOpenKeepsObsidianRows(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(obsidianFixtureSrc)}, false)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Added != 2 {
		t.Fatalf("got %+v", out)
	}
	src := d.note(t, "2026-10-19")
	for _, row := range []string{
		"| Ship the login page (acme/web)     | [web#12](https://github.com/acme/web/issues/12) closed | 🔍 stack in review     |\n",
		"| Upgrade the runner (acme/infra)    | runner on v3                                           | ⏳ waits on the vendor |\n",
	} {
		if !strings.Contains(src, row) {
			t.Errorf("row %q is not carried as written:\n%s", row, src)
		}
	}
	if strings.Contains(src, "|                                    |") {
		t.Errorf("the blank row was carried:\n%s", src)
	}
}

// TestDayOpenFromAJournal carries the unmet objectives of a journal too, and a stamp of
// refinement stays.
func TestDayOpenFromAJournal(t *testing.T) {
	t.Parallel()
	const prev = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n" +
		"| A (o/r) (refined 10:00 UTC: scope) | a | ⬜ not started |\n| B (o/r) | b | ✅ done |\n| C (o/r) | c | ❌ missed: late |\n"
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil || out.Added != 1 || !strings.Contains(d.note(t, "2026-10-19"), "| A (o/r) (refined 10:00 UTC: scope) | a | ⬜ not started |\n") {
		t.Fatalf("got %+v, %v\n%s", out, err, d.note(t, "2026-10-19"))
	}
}

func TestDayOpenNothingUnmet(t *testing.T) {
	t.Parallel()
	const prev = "# Worklog — 2026-10-16\n\n**17:00 UTC:** done.\n\n## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n| B (o/r) | b | ✅ done |\n"
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": prev}, false)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil || out.Added != 0 || out.Objectives == nil || len(out.Objectives) != 0 ||
		!strings.Contains(out.Status.Text, "left no objective unmet") {
		t.Fatalf("got %+v, %v", out, err)
	}
}

func TestDayOpenNoPrevious(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, nil, false)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Previous != "" || len(out.Objectives) != 0 || out.Objectives == nil || out.Committed || out.Skipped == "" {
		t.Fatalf("got %+v", out)
	}
	if src := d.note(t, "2026-10-19"); strings.Contains(src, "previous:") || !strings.Contains(src, "\nprojects: []\n") {
		t.Fatalf("note names a previous one, or projects:\n%s", src)
	}
}

// TestDayOpenEmptyNote treats an existing empty or whitespace-only note as missing.
func TestDayOpenEmptyNote(t *testing.T) {
	t.Parallel()
	for name, empty := range map[string]string{"empty": "", "whitespace": "\n \n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDeps(t, monday, map[string]string{
				"2026-10-16.md": string(readFixture(t)),
				"2026-10-19.md": empty,
			}, false)
			out, err := d.dayOpen(t.Context(), DayOpenInput{})
			if err != nil {
				t.Fatal(err)
			}
			if out.Previous != "2026-10-16" || out.Prepared || !strings.HasPrefix(d.note(t, "2026-10-19"), "---\ndate: 2026-10-19\n") {
				t.Fatalf("got %+v", out)
			}
		})
	}
}

// prepared is 2026-10-19's journal, prepared ahead on the Friday. It holds one of the unmet
// objectives of the fixture, 2026-10-16, and a Part of its own.
const prepared = "---\ndate: 2026-10-19\nprevious: \"[[2026-10-16]]\"\nprojects:\n  - acme/web\ntags:\n  - worklog\n---\n\n" +
	"# Worklog — 2026-10-19\n\n**16:00 UTC:** Prepared on Friday.\n\n" +
	"## Objectives\n\n| Objective | Done when | Progress |\n|---|---|---|\n" +
	"| Ship the login page (acme/web) (refined 16:00 UTC: split) | landed | ⬜ not started |\n\n" +
	"## 🔄 acme/web\n\n### 🔄 Part 1 — Agent batch: wave 2\n\n- started\n"

// TestDayOpenPrepared opens a note prepared ahead: it gains the unmet objectives it lacks, a
// refined one counting as held, and its status line reads open. Nothing else changes.
func TestDayOpenPrepared(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t)), "2026-10-19.md": prepared}, true)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Prepared || out.Added != 1 || out.Previous != "2026-10-16" || !out.Committed || len(out.Objectives) != 2 {
		t.Fatalf("got %+v", out)
	}
	const status = "**08:30 UTC, open:** Opened the note prepared ahead, from 2026-10-16: 1 unmet objective carried."
	if out.Status.Text != status || out.Status.Label != "open" {
		t.Fatalf("status %+v", out.Status)
	}
	const row = "| Upgrade the runner (acme/infra) | runner on v3 | ⏳ waits on the vendor |\n"
	want := strings.NewReplacer(
		"**16:00 UTC:** Prepared on Friday.", status,
		"| ⬜ not started |\n", "| ⬜ not started |\n"+row+sections,
	).Replace(prepared)
	if got := d.note(t, "2026-10-19"); got != want {
		t.Fatalf("note:\n%s\nwant:\n%s", got, want)
	}
	log := d.head(t)
	if !strings.HasPrefix(log, "worklog(2026-10-19): day_open: open the prepared note from 2026-10-16, 1 objectives added") {
		t.Fatalf("commit %q", log)
	}

	// A second open, later in the day, finds everything held: the note stays as it is.
	opened := d.note(t, "2026-10-19")
	d.Now = func() time.Time { return monday.Add(3 * time.Hour) }
	again, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Prepared || again.Added != 0 || len(again.Objectives) != 2 {
		t.Fatalf("second open %+v", again)
	}
	if got := d.note(t, "2026-10-19"); got != opened || again.Committed {
		t.Fatalf("a second open changed the note:\n%s", got)
	}
}

// TestDayOpenPreparedObjectivesPlace adds the objectives to a prepared note whose Objectives
// has no table, or which has no Objectives at all.
func TestDayOpenPreparedObjectivesPlace(t *testing.T) {
	t.Parallel()
	const (
		head   = "# Worklog — 2026-10-19\n\n**08:00 UTC:** by hand.\n"
		table  = "| Objective | Done when | Progress |\n|---|---|---|\n"
		first  = "| Ship the login page (acme/web) | [web#12](https://github.com/acme/web/issues/12) closed | 🔍 stack in review |\n"
		second = "| Upgrade the runner (acme/infra) | runner on v3 | ⏳ waits on the vendor |\n"
	)
	for name, c := range map[string]struct{ src, want string }{
		"no rows":      {head + "\n## Objectives\n\n" + table, head + "\n## Objectives\n\n" + table + first + second + sections},
		"a blank row":  {head + "\n## Objectives\n\n" + table + "| | | |\n", head + "\n## Objectives\n\n" + table + first + second + sections},
		"no table":     {head + "\n## Objectives\n\nNone yet.\n", head + "\n## Objectives\n\nNone yet.\n\n" + table + first + second + sections},
		"no section":   {head, head + "\n## Objectives\n\n" + table + first + second + sections},
		"before Parts": {head + "\n## 🔄 acme/web\n\n### 🔄 Part 1 — Agent batch: x\n\n- y\n", head + "\n## Objectives\n\n" + table + first + second + sections + "\n## 🔄 acme/web\n\n### 🔄 Part 1 — Agent batch: x\n\n- y\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t)), "2026-10-19.md": c.src}, false)
			out, err := d.dayOpen(t.Context(), DayOpenInput{})
			if err != nil {
				t.Fatal(err)
			}
			if out.Added != 2 {
				t.Fatalf("got %+v", out)
			}
			got := strings.Replace(d.note(t, "2026-10-19"), out.Status.Text, "**08:00 UTC:** by hand.", 1)
			if got != c.want {
				t.Fatalf("note:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}

// TestDayOpenPreparedNoPrevious rewrites the status line of a prepared note and adds the day
// sections when there is no previous note.
func TestDayOpenPreparedNoPrevious(t *testing.T) {
	t.Parallel()
	const today = "# Worklog — 2026-10-19\n\n**08:00 UTC:** opened by hand.\n"
	d := newDeps(t, monday, map[string]string{"2026-10-19.md": today}, false)
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "# Worklog — 2026-10-19\n\n**08:30 UTC, open:** Opened the note prepared ahead. No previous note.\n" + sections
	if got := d.note(t, "2026-10-19"); got != want || !out.Prepared || out.Added != 0 || out.Objectives == nil {
		t.Fatalf("got %+v, note:\n%s", out, got)
	}
}

// TestDayOpenRefusesUnparseablePrepared names a prepared note's parse errors and leaves it be.
func TestDayOpenRefusesUnparseablePrepared(t *testing.T) {
	t.Parallel()
	const today = "# Worklog — 2026-10-19\n\n**08:00 UTC:** opened by hand.\n\n## Process\n\n- —\n\n## Process\n\n- —\n"
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t)), "2026-10-19.md": today}, false)
	_, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err == nil || !strings.Contains(err.Error(), "2026-10-19.md") || !strings.Contains(err.Error(), `line 9: repeated section "Process"`) {
		t.Fatalf("err %v, want a refusal naming the parse error", err)
	}
	if got := d.note(t, "2026-10-19"); got != today {
		t.Fatalf("note changed:\n%s", got)
	}
}

func TestDayOpenRefusesUnparseablePrevious(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": "stray\n\n# Worklog — 2026-10-16\n"}, false)
	if _, err := d.dayOpen(t.Context(), DayOpenInput{}); err == nil || !strings.Contains(err.Error(), "2026-10-16.md does not parse") {
		t.Fatalf("err %v", err)
	}
}

// TestDayOpenAfterMigration is the cutover: migrate the old note's items into records, then
// open the day. The journal holds the unmet objectives and nothing of the old note's buckets,
// and every open item is a record.
func TestDayOpenAfterMigration(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t)), shellCommandsData: shellCommands}, true)
	m, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil || len(m.Created) != 11 {
		t.Fatalf("migrate: %+v, %v", m, err)
	}
	out, err := d.dayOpen(t.Context(), DayOpenInput{})
	if err != nil || len(out.Objectives) != 2 {
		t.Fatalf("day_open: %+v, %v", out, err)
	}
	src := d.note(t, "2026-10-19")
	for _, gone := range []string{"## Next", "Carry-over", "What remains", "Decisions for you", "session-store", "## Process"} {
		if strings.Contains(src, gone) {
			t.Errorf("the journal holds %q:\n%s", gone, src)
		}
	}
	read, err := d.dayRead(t.Context(), DayReadInput{})
	if err != nil || len(read.Records) != 11 || read.Note.Objectives[0].Objective != "Ship the login page (acme/web)" {
		t.Fatalf("day_read: %+v, %v", read, err)
	}
}

func TestNoVault(t *testing.T) {
	t.Parallel()
	d := Deps{Now: func() time.Time { return monday }}
	if _, err := d.dayOpen(t.Context(), DayOpenInput{}); err == nil || !strings.Contains(err.Error(), "vault.repo") {
		t.Fatalf("day_open: %v", err)
	}
	if _, err := d.dayRead(t.Context(), DayReadInput{}); err == nil || !strings.Contains(err.Error(), "vault.repo") {
		t.Fatalf("day_read: %v", err)
	}
}

func TestDayRead(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	out, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-16"})
	if err != nil {
		t.Fatal(err)
	}
	v := out.Note
	if len(out.Errors) != 0 || v.Date != "2026-10-16" || v.Status == nil || v.Status.Label != "close" {
		t.Fatalf("got %+v", out)
	}
	if len(v.Objectives) != 4 || v.Objectives[0].State != "IN_REVIEW" || len(v.Next) != 3 || v.Next[0].Box != "unchecked" ||
		v.Next[1].Ref != "login-stack" {
		t.Fatalf("objectives %+v, next %+v", v.Objectives, v.Next)
	}
	if len(v.Projects) != 2 || v.Projects[0].Repo != "acme/web" || len(v.Projects[0].Parts) != 1 {
		t.Fatalf("projects %+v", v.Projects)
	}
	decisions := v.Projects[0].Remains.Buckets[0]
	var titles []string
	for _, it := range decisions.Items {
		titles = append(titles, it.ID+" "+it.State)
	}
	if want := []string{"session-store TODO", " TODO", " DONE"}; !slices.Equal(titles, want) {
		t.Fatalf("decisions %q, want %q", titles, want)
	}
	if p := decisions.Items[0].Prompt; p == nil || p.To != "web" {
		t.Fatalf("prompt %+v", p)
	}
	if len(v.CarryOver) != 5 || len(v.ManualActions) != 7 || len(v.Anchors) != 0 {
		t.Fatalf("carry-over %d, actions %d", len(v.CarryOver), len(v.ManualActions))
	}
	if len(v.Process) != 1 || v.Process[0].Text != "File a ticket for the slow CI cache" {
		t.Fatalf("process %+v", v.Process)
	}
}

// TestDayReadBosun returns the items of the note-level `## Bosun` section, which belong to no
// project (spec §4.1).
func TestDayReadBosun(t *testing.T) {
	t.Parallel()
	src := "# Worklog — 2026-10-19\n\n**08:00 UTC:** ok.\n\n## Bosun\n\n" +
		"- ⬜ bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes ^bosun-budget\n" +
		"- ✅ bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 14:00 UTC); nothing to do, the first tick after the reset resumes — cleared: GitHub's rate-limit budget recovered ^bosun-budget--2\n"
	d := newDeps(t, monday, map[string]string{"2026-10-19.md": src}, false)
	out, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-19"})
	if err != nil {
		t.Fatal(err)
	}
	v := out.Note
	if len(v.Bosun) != 2 || v.Bosun[0].ID != "bosun-budget" || v.Bosun[0].State != "TODO" ||
		v.Bosun[0].Title != "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes" {
		t.Fatalf("bosun[0] = %+v", v.Bosun)
	}
	if v.Bosun[1].ID != "bosun-budget--2" || v.Bosun[1].State != "DONE" ||
		v.Bosun[1].Title != "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 14:00 UTC); nothing to do, the first tick after the reset resumes — cleared: GitHub's rate-limit budget recovered" {
		t.Fatalf("bosun[1] = %+v", v.Bosun[1])
	}
}

// TestDayReadParseErrors returns what parsed, and the errors, never refusing.
func TestDayReadParseErrors(t *testing.T) {
	t.Parallel()
	src := "# Worklog — 2026-10-19\n\n**08:00 UTC:** ok.\n\n## Objectives\n\n" +
		"| Objective | Done when | Progress |\n|---|---|---|\n| A (o/r) | x | no icon |\n"
	d := newDeps(t, monday, map[string]string{"2026-10-19.md": src}, false)
	out, err := d.dayRead(t.Context(), DayReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Note.Status == nil || len(out.Errors) != 1 || out.Errors[0].Line != 9 {
		t.Fatalf("got %+v", out)
	}
}

func TestDayReadMissing(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-18.md": " \n"}, false)
	for _, date := range []string{"2026-10-17", "2026-10-18"} {
		if _, err := d.dayRead(t.Context(), DayReadInput{Date: date}); err == nil || !strings.Contains(err.Error(), "no note") {
			t.Fatalf("%s: %v", date, err)
		}
	}
	if _, err := d.dayRead(t.Context(), DayReadInput{Date: "../x"}); err == nil || !strings.Contains(err.Error(), "not a date") {
		t.Fatalf("bad date: %v", err)
	}
}

// TestDayReadNoJournalToday lists the open records of a day nobody opened: the note is null,
// with no path, and a date asked for by name with no note is still an error.
func TestDayReadNoJournalToday(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"items/a.md": "---\nstate: TODO\nkind: issue\ntitle: A\nrepo: o/r\n---\n"}, false)
	out, err := d.dayRead(t.Context(), DayReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Note != nil || out.Path != "" || len(out.Errors) != 0 || len(out.Records) != 1 || out.Records[0].ID != "a" {
		t.Fatalf("got %+v, want a null note and the one record", out)
	}
	if _, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-19"}); err == nil || !strings.Contains(err.Error(), "no note") {
		t.Fatalf("a named date with no note: %v, want an error", err)
	}
}

// TestDayReadRepo filters the journal and open records to one project, keeping status and
// objectives, dropping bosun, carry_over and process, and refusing a malformed repo.
func TestDayReadRepo(t *testing.T) {
	t.Parallel()
	const noteWithBosun = "\n## Bosun\n\n- ⬜ budget low ^bosun-budget\n"
	d := newDeps(t, monday, map[string]string{
		"2026-10-16.md":    string(readFixture(t)) + noteWithBosun,
		"items/web-1.md":   "---\nstate: TODO\nkind: issue\ntitle: one\nrepo: acme/web\nnext: 2\n---\n",
		"items/web-2.md":   "---\nstate: IN_PROGRESS\nkind: issue\ntitle: two\nrepo: Acme/Web\nnext: 1\n---\n",
		"items/web-3.md":   "---\nstate: TODO\nkind: issue\ntitle: three\nrepo: acme/web\n---\n",
		"items/infra-1.md": "---\nstate: TODO\nkind: issue\ntitle: infra\nrepo: acme/infra\n---\n",
		"items/global.md":  "---\nstate: TODO\nkind: ritual\ntitle: login\n---\n",
	}, false)

	out, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-16", Repo: "acme/web"})
	if err != nil {
		t.Fatal(err)
	}
	v := out.Note
	if v == nil || v.Status == nil || v.Status.Label != "close" || len(v.Objectives) != 4 {
		t.Fatalf("status/objectives not kept: %+v", v)
	}
	if len(v.Projects) != 1 || v.Projects[0].Repo != "acme/web" || len(v.Projects[0].Parts) != 1 {
		t.Fatalf("projects = %+v, want only acme/web", v.Projects)
	}
	if v.Bosun == nil || len(v.Bosun) != 0 || v.CarryOver == nil || len(v.CarryOver) != 0 || v.Process == nil || len(v.Process) != 0 {
		t.Fatalf("expected bosun/carry_over/process empty non-nil slices: bosun=%#v carry_over=%#v process=%#v", v.Bosun, v.CarryOver, v.Process)
	}
	if got, want := ids(out.Records), []string{"web-2", "web-1", "web-3"}; !slices.Equal(got, want) {
		t.Fatalf("records = %v, want %v", got, want)
	}

	// A repo absent from the journal and records yields empty slices, not nil.
	empty, err := d.dayRead(t.Context(), DayReadInput{Date: "2026-10-16", Repo: "acme/other"})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Note == nil || empty.Note.Projects == nil || len(empty.Note.Projects) != 0 || empty.Records == nil || len(empty.Records) != 0 {
		t.Fatalf("absent repo: %+v", empty)
	}

	// Today without a journal still filters open records by repo.
	noNote, err := d.dayRead(t.Context(), DayReadInput{Repo: "acme/infra"})
	if err != nil {
		t.Fatal(err)
	}
	if noNote.Note != nil || !slices.Equal(ids(noNote.Records), []string{"infra-1"}) {
		t.Fatalf("no journal today with repo: %+v", noNote)
	}

	// The `worklog note read` CLI verb accepts repo the same way.
	var buf bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "read", []byte(`{"date":"2026-10-16","repo":"acme/web"}`), &buf); err != nil {
		t.Fatal(err)
	}
	var verbOut DayReadOutput
	if err := json.Unmarshal(buf.Bytes(), &verbOut); err != nil {
		t.Fatal(err)
	}
	if len(verbOut.Note.Projects) != 1 || verbOut.Note.Projects[0].Repo != "acme/web" ||
		len(verbOut.Note.Bosun) != 0 || len(verbOut.Note.CarryOver) != 0 || len(verbOut.Note.Process) != 0 ||
		!slices.Equal(ids(verbOut.Records), []string{"web-2", "web-1", "web-3"}) {
		t.Fatalf("verb read with repo: %+v", verbOut)
	}

	// A malformed repo is refused with an error naming it.
	for _, bad := range []string{"nope", "a/b/c", "/repo", "owner/"} {
		if _, err := d.dayRead(t.Context(), DayReadInput{Repo: bad}); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("repo %q: err = %v, want error naming %q", bad, err, bad)
		}
	}
}

// TestMCP lists the tools and calls some over MCP, as a client does.
func TestMCP(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	Register(s, All(d))
	cs := connect(t, s)

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
		if tl.OutputSchema == nil || tl.InputSchema == nil {
			t.Errorf("%s lacks an input or output schema", tl.Name)
		}
		if ro := tl.Annotations != nil && tl.Annotations.ReadOnlyHint; ro != (tl.Name == "day_read" || tl.Name == "attention" || tl.Name == "projects_read" || tl.Name == "record_read" || tl.Name == "preflight") {
			t.Errorf("%s read-only %v", tl.Name, ro)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"action_upsert", "attention", "batch_upsert", "carryover_verdict", "claim", "dashboard", "day_open", "day_read", "day_sections", "item_transition",
		"item_upsert", "migrate", "next_set", "objective_set", "part_write", "preflight", "private_task", "process_set", "profile", "projects_active", "projects_read", "prompt_send", "pulse", "record_read", "refresh", "rituals",
		"status_set", "task_dispatch", "ticket", "view", "workspace_open"}) {
		t.Fatalf("tools %v", names)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "day_open", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("day_open: %v %+v", err, res)
	}
	var opened DayOpenOutput
	if err := remarshal(res.StructuredContent, &opened); err != nil || len(opened.Objectives) != 2 {
		t.Fatalf("day_open: %v %+v", err, opened)
	}

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "day_read", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("day_read: %v %+v", err, res)
	}
	var read DayReadOutput
	if err := remarshal(res.StructuredContent, &read); err != nil || read.Note.Date != "2026-10-19" || len(read.Note.Objectives) != 2 {
		t.Fatalf("day_read: %v %+v", err, read)
	}

	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "item_upsert", Arguments: map[string]any{
		"repo": "acme/web", "title": "flaky test", "ref": "#9",
	}})
	if err != nil || res.IsError {
		t.Fatalf("item_upsert: %v %+v", err, res)
	}
	var upserted ItemUpsertOutput
	if err := remarshal(res.StructuredContent, &upserted); err != nil || !upserted.Created || upserted.Record.ID != "web-9" ||
		!strings.HasSuffix(upserted.Path, "items/web-9.md") {
		t.Fatalf("item_upsert: %v %+v", err, upserted)
	}
	// The schema refuses an input without its required fields.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "item_transition", Arguments: map[string]any{"item": "web-9"}})
	if err == nil && !res.IsError {
		t.Fatalf("item_transition without to: %+v", res)
	}

	// A refusal is a tool error, not a protocol one.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "carryover_verdict", Arguments: map[string]any{"row": 99, "verdict": "defer"}})
	if err != nil || !res.IsError || !strings.Contains(fmt.Sprint(res.Content[0].(*mcp.TextContent).Text), "ADR 0021") {
		t.Fatalf("carryover_verdict is removed, naming the ADR: %v %+v", err, res)
	}
	// Unknown input fields are refused.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "day_read", Arguments: map[string]any{"day": "x"}})
	if err != nil || !res.IsError {
		t.Fatalf("day_read with an unknown field: %v %+v", err, res)
	}
}

func connect(t *testing.T, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := s.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func remarshal(from, to any) error {
	b, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, to)
}

// TestRunVerb runs the tools as `worklog note` verbs do.
func TestRunVerb(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	ts := All(d)
	if got := Verbs(ts); !slices.Equal(got, []string{"open", "sections", "read", "attention", "objective", "item", "batch", "transition", "part", "action", "process", "next", "status", "verdict", "migrate", "dashboard", "pulse",
		"refresh", "rituals", "preflight", "record", "projects", "active", "profile", "view", "send", "dispatch", "workspace", "claim", "private_task", "ticket"}) {
		t.Fatalf("verbs %v", got)
	}
	ctx := context.Background()
	var out bytes.Buffer
	if err := RunVerb(ctx, ts, "open", nil, &out); err != nil {
		t.Fatal(err)
	}
	var opened DayOpenOutput
	if err := json.Unmarshal(out.Bytes(), &opened); err != nil || opened.Previous != "2026-10-16" {
		t.Fatalf("open: %v %s", err, out.String())
	}
	out.Reset()
	if err := RunVerb(ctx, ts, "read", []byte(`{"date": "2026-10-16"}`), &out); err != nil {
		t.Fatal(err)
	}
	var read DayReadOutput
	if err := json.Unmarshal(out.Bytes(), &read); err != nil || read.Note.Date != "2026-10-16" {
		t.Fatalf("read: %v %s", err, out.String())
	}
	out.Reset()
	if err := RunVerb(ctx, ts, "status", []byte(`{"text": "Opened by hand.", "at": "08:00"}`), &out); err != nil {
		t.Fatal(err)
	}
	var status StatusSetOutput
	if err := json.Unmarshal(out.Bytes(), &status); err != nil || status.Status.Text != "**08:00 UTC:** Opened by hand." || status.Opened {
		t.Fatalf("status: %v %s", err, out.String())
	}
	// A verb writing to today's journal before day_open opens it lazily and reports opened: true.
	lazy := newDeps(t, monday, map[string]string{"2026-10-16.md": string(readFixture(t))}, false)
	out.Reset()
	if err := RunVerb(ctx, All(lazy), "status", []byte(`{"text": "First write.", "at": "08:00"}`), &out); err != nil {
		t.Fatal(err)
	}
	var lazyStatus StatusSetOutput
	if err := json.Unmarshal(out.Bytes(), &lazyStatus); err != nil || !lazyStatus.Opened || !strings.Contains(out.String(), `"opened": true`) {
		t.Fatalf("lazy status: %v %s", err, out.String())
	}
	for input, want := range map[string]string{
		`{"day": "x"}`: "unknown field",
		`{} {}`:        "one JSON object",
		`[1]`:          "cannot unmarshal",
	} {
		if err := RunVerb(ctx, ts, "read", []byte(input), &out); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", input, err, want)
		}
	}
	if err := RunVerb(ctx, ts, "close", nil, &out); !errors.Is(err, ErrUnknownVerb) {
		t.Fatalf("unknown verb: %v", err)
	}
}

// TestItemViewDispatch carries an item's dispatch marker, which bosun reads to tell the
// branches a dispatch made.
func TestItemViewDispatch(t *testing.T) {
	t.Parallel()
	got := itemView(&note.Item{ID: "x", Dispatch: &note.Dispatch{Pane: "s/b", Workspace: "/w/o/r/issue-7"}})
	if d := got.Dispatch; d == nil || d.Pane != "s/b" || d.Ws != "/w/o/r/issue-7" {
		t.Fatalf("dispatch = %+v", d)
	}
	if itemView(&note.Item{ID: "y"}).Dispatch != nil {
		t.Fatal("an item with no marker has a dispatch view")
	}
}
