package viewmodel_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	vm "github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

func parse(t *testing.T, id, src string) *record.Record {
	t.Helper()
	r, err := record.Parse(id, []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// records are front's, by id, in the order of ids.
func records(t *testing.T, front map[string]string, ids ...string) (rs []*record.Record) {
	t.Helper()
	for _, id := range ids {
		rs = append(rs, parse(t, id, "---\n"+front[id]+"---\n"))
	}
	return rs
}

func ids(rows []vm.Row) (out []string) {
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// Each record of the table, on its own, is in the sections and offers the actions it says.
func TestCases(t *testing.T) {
	t.Parallel()
	for _, c := range viewtest.Cases {
		t.Run(c.ID, func(t *testing.T) {
			t.Parallel()
			src, err := c.Source()
			if err != nil {
				t.Fatal(err)
			}
			m := vm.Of(vm.In{Records: []*record.Record{parse(t, c.ID, src)}, Inactive: []string{viewtest.Inactive}, Day: viewtest.Day, Config: viewtest.Config()})
			var sections []string
			for _, s := range m.Sections {
				for _, row := range s.Rows {
					sections = append(sections, s.Name)
					var got []vm.Verb
					for _, a := range row.Actions {
						got = append(got, a.Verb)
						if a.ID != c.ID {
							t.Errorf("%s names record %q", a.Verb, a.ID)
						}
					}
					if !slices.Equal(got, c.Actions) {
						t.Errorf("in %s it offers %q, want %q", s.Name, got, c.Actions)
					}
				}
			}
			if !slices.Equal(sections, c.Sections) {
				t.Errorf("it is in %q, want %q", sections, c.Sections)
			}
		})
	}
}

// Where the table says Obsidian's formulas differ, they do, in a section they have the record in,
// and it says why.
func TestFormulasDiffer(t *testing.T) {
	t.Parallel()
	for _, c := range viewtest.Cases {
		if c.Formulas == nil {
			continue
		}
		differs := !slices.Equal(c.FormulaSections(), c.Sections)
		for _, s := range c.FormulaSections() {
			differs = differs || !slices.Equal(c.FormulaActions(s), c.Actions)
		}
		if !differs || c.Formulas.Why == "" {
			t.Errorf("%s: differs %v, because %q", c.ID, differs, c.Formulas.Why)
		}
	}
}

// The table has every state, phase, kind, section and verb.
func TestCasesCoverEverything(t *testing.T) {
	t.Parallel()
	var fronts strings.Builder
	sections, offered, seen := map[string]bool{}, map[vm.Verb]bool{}, map[string]bool{}
	for _, c := range viewtest.Cases {
		if seen[c.ID] {
			t.Errorf("two cases are %s", c.ID)
		}
		seen[c.ID] = true
		fronts.WriteString("\n" + c.Front)
		for _, s := range c.Sections {
			sections[s] = true
		}
		for _, v := range c.Actions {
			offered[v] = true
		}
	}
	has := func(line string) {
		if !strings.Contains(fronts.String(), "\n"+line+"\n") {
			t.Errorf("no case has %s", line)
		}
	}
	for s := note.Todo; s <= note.Dropped; s++ {
		has("state: " + s.String())
	}
	for _, p := range vocab.Phases() {
		has("phase: " + string(p))
	}
	for _, k := range vocab.Kinds() {
		has("kind: " + string(k))
	}
	for _, s := range vm.Of(vm.In{}).Sections {
		if !sections[s.Name] {
			t.Errorf("no case is in %s", s.Name)
		}
	}
	for _, v := range []vm.Verb{vm.VerbSend, vm.VerbDiscuss, vm.VerbReview, vm.VerbJump, vm.VerbRitual, vm.VerbSendBack, vm.VerbAnswer} {
		if !offered[v] {
			t.Errorf("no case offers %s", v)
		}
	}
}

func TestSectionsAreInOrder(t *testing.T) {
	t.Parallel()
	var got []string
	for _, s := range vm.Of(vm.In{}).Sections {
		got = append(got, s.Name)
	}
	if want := slices.Concat(vm.PageSections, note.DaySections); !slices.Equal(got, want) {
		t.Errorf("sections %q, want %q", got, want)
	}
}

// With no day, a record with no dates is in no section of a day.
func TestNoDay(t *testing.T) {
	t.Parallel()
	m := vm.Of(vm.In{Records: []*record.Record{{ID: "a", State: note.Todo}, {ID: "b", State: note.Done}}})
	for _, name := range note.DaySections {
		if rows := m.Section(name).Rows; len(rows) != 0 {
			t.Errorf("%s has %q", name, ids(rows))
		}
	}
}

func TestNextIsSortedAndLimited(t *testing.T) {
	t.Parallel()
	front := map[string]string{
		"pin-2":    "state: TODO\nnext: 2\n",
		"pin-1":    "state: TODO\nnext: 1\n",
		"decision": "state: TODO\nkind: decision\n",
		"asks":     "state: WAITING\nphase: question\n",
		"asks-pin": "state: WAITING\nphase: question\nnext: 5\n",
		"review":   "state: IN_REVIEW\n",
	}
	in := vm.In{Records: records(t, front, "pin-2", "pin-1", "decision", "asks", "asks-pin", "review")}
	if got, want := ids(vm.Of(in).Section(vm.SectionNext).Rows), []string{"review", "asks-pin", "asks", "decision", "pin-1", "pin-2"}; !slices.Equal(got, want) {
		t.Errorf("Next is %q, want %q", got, want)
	}
	for range vm.NextLimit {
		in.Records = append(in.Records, &record.Record{ID: "more", State: note.InReview})
	}
	if n := len(vm.Of(in).Section(vm.SectionNext).Rows); n != vm.NextLimit {
		t.Errorf("Next has %d rows, want %d", n, vm.NextLimit)
	}
}

func TestBacklogIsGroupedByRepo(t *testing.T) {
	t.Parallel()
	front := map[string]string{"a": "state: TODO\nrepo: o/two\n", "b": "state: TODO\nrepo: o/one\n", "c": "state: TODO\nrepo: o/two\n", "d": "state: TODO\nrepo: o/one\n"}
	rs := records(t, front, "a", "b", "c", "d")
	s := vm.Of(vm.In{Records: rs}).Section(vm.SectionBacklog)
	if got, want := ids(s.Rows), []string{"b", "d", "a", "c"}; !s.ByRepo || !slices.Equal(got, want) {
		t.Errorf("the backlog is %q (by repo: %v), want %q", got, s.ByRepo, want)
	}
	if rs[0].ID != "a" {
		t.Error("the records given were reordered")
	}
}

// The pulse counts what the records say, a switched-off project's too, and keeps the rest it is given.
func TestPulse(t *testing.T) {
	t.Parallel()
	front := map[string]string{"off": "state: WAITING\nphase: stuck\nrepo: " + viewtest.Inactive + "\n"}
	m := vm.Of(vm.In{Records: records(t, front, "off"), Inactive: []string{viewtest.Inactive}, Pulse: vm.Pulse{Cap: 3}})
	if m.Pulse.Cap != 3 || m.Pulse.Counts != (vm.Counts{Deep: 1, OnYou: 1}) || m.Pulse.Verdict() != vm.VerdictDesign {
		t.Errorf("pulse %+v", m.Pulse)
	}
	if len(m.Waits) != 0 {
		t.Errorf("a switched-off project's record waits: %q", ids(m.Waits))
	}
}

func TestRowSaysWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	for id, tc := range map[string]struct {
		front                string
		why                  vm.Why
		reason, ask, waitFor string
	}{
		"question": {"state: WAITING\nphase: question\nsummary: 'question: which?'\n",
			vm.WhyQuestion, "which?", "question: which?", "question: which?"},
		"report": {"state: WAITING\nphase: refused-report\nsummary: 'stalled: no'\n", vm.WhyStalled, "no", "stalled: no", "stalled: no"},
		"refused": {"state: WAITING\nphase: refused\ngate: size\nws: /w\nsummary: 'review before publishing: size: big'\n",
			vm.WhyToReview, "size: big", "Review it before it is published, or send it back. review before publishing: size: big", "review before publishing: size: big"},
		"refused-hard": {"state: WAITING\nphase: refused\ngate: branch\nws: /w\nsummary: 'publish refused: x'\n",
			vm.WhyRefused, "x", "Send it back. publish refused: x", "publish refused: x"},
		"blocked": {"state: IN_PROGRESS\npane: s/p\nblocked: true\nsummary: at work\n", vm.WhyBlocked, "at work", vm.AskBlocked, vm.AskBlocked},
		"decision-blocked": {"state: TODO\nkind: decision\npane: s/p\nblocked: true\nsummary: pick\n",
			vm.Why(record.KindDecision), "pick", vm.AskBlocked, "pick"},
		"triage-blocked": {"state: TODO\nkind: triage\npane: s/p\nblocked: true\n", vm.Why(record.KindTriage), "", vm.AskBlocked, vm.AskBlocked},
		"action":         {"state: TODO\nkind: action\n", vm.Why(record.KindAction), "", "", "action"},
		"plain":          {"state: TODO\nsummary: queued\n", "", "queued", "", ""},
		"action-ticked":  {"state: TODO\nkind: action\ndone: true\n", "", "", "", ""},
		"done":           {"state: DONE\nkind: decision\nsummary: settled\n", "", "settled", "", ""},
	} {
		// Opened has every record created that day, finished ones too.
		m := vm.Of(vm.In{Records: records(t, map[string]string{id: tc.front + "created: " + viewtest.Day + "\n"}, id), Day: viewtest.Day})
		rows := m.Section(vm.SectionOpened).Rows
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows", id, len(rows))
		}
		if r := rows[0]; r.Why != tc.why || r.Reason != tc.reason || r.Ask != tc.ask || r.WaitsFor != tc.waitFor {
			t.Errorf("%s: why %q, reason %q, ask %q, waits for %q", id, r.Why, r.Reason, r.Ask, r.WaitsFor)
		}
		if (len(m.Waits) == 1) != (tc.why != "") {
			t.Errorf("%s: Waits has %q", id, ids(m.Waits))
		}
	}
}

func TestRowFields(t *testing.T) {
	t.Parallel()
	front := map[string]string{"a": "state: TODO\nkind: issue\ntitle: T\nrepo: o/r\nref: o/r#7\nbatch: b\ntier: basic\nroute: /implement\nsummary: S\npr: o/r#8\nlinks: [https://x.test]\nnext: 3\n" +
		"pane: s/p\nmodel: big\nharness: claude\nharness_version: 2.1.318\nstage: implement\nwaiting_since: 2026-12-20 10:00:00\n"}
	cfg := config.Config{Models: []config.Model{{Name: "small"}, {Name: "big"}}, TierMinimum: map[string]string{"basic": "small"}}
	r := vm.Of(vm.In{Records: records(t, front, "a"), Config: cfg}).Section(vm.SectionBacklog).Rows[0]
	if r.State != note.Todo || r.Kind != record.KindIssue || r.Title != "T" || r.Repo != "o/r" || r.Ref != "o/r#7" || r.Batch != "b" || r.Tier != "basic" ||
		r.Route != "/implement" || r.Summary != "S" || r.PR != "o/r#8" || !slices.Equal(r.Links, []string{"https://x.test"}) || r.Next != 3 ||
		r.Pane != "s/p" || r.Model != "big" || !r.AboveMinimum || r.Stage != record.StageImplement || r.Since != "2026-12-20 10:00:00" {
		t.Errorf("row %+v", r)
	}
}

// A row says which machine its pane and its run are on when that is not this one.
func TestRowNamesAnotherMachine(t *testing.T) {
	t.Parallel()
	front := map[string]string{
		"away": "state: TODO\nkind: issue\nws: /w\npane: s/p\nmachine: shirka\npane_machine: shirka\n",
		"here": "state: TODO\nkind: issue\nws: /w\npane: s/p\nmachine: ash\npane_machine: ash\n",
	}
	cfg := config.Config{Machine: map[string]config.Machine{"ash": {}, "shirka": {Rex: "shirka"}}}
	for id, want := range map[string]string{"away": "shirka", "here": ""} {
		r := vm.Of(vm.In{Records: records(t, front, id), Config: cfg}).Section(vm.SectionBacklog).Rows[0]
		if r.PaneMachine != want || r.Machine != want {
			t.Errorf("%s: pane on %q, run on %q, want %q", id, r.PaneMachine, r.Machine, want)
		}
	}
}
