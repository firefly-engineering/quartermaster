package dashboard

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard/basestest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

// obsidian is a base as Obsidian reads it, its expressions parsed.
type obsidian struct {
	filters  []basestest.Expr // of every view
	formulas map[string]basestest.Expr
	views    []obsidianView
}

type obsidianView struct {
	view
	filters []basestest.Expr
}

// readBase is the base src. A key or a construct it does not know is an error.
func readBase(src []byte) (o obsidian, err error) {
	var b base
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	if err := dec.Decode(&b); err != nil {
		return o, err
	}
	parse := func(srcs []string) (out []basestest.Expr) {
		for _, s := range srcs {
			e, perr := basestest.Parse(s)
			if perr != nil && err == nil {
				err = perr
			}
			out = append(out, e)
		}
		return out
	}
	o.filters, o.formulas = parse(b.Filters.And), map[string]basestest.Expr{}
	for name, f := range b.Formulas {
		o.formulas[name] = parse([]string{f})[0]
	}
	for _, v := range b.Views {
		if v.Filters == nil {
			return o, fmt.Errorf("view %s has no filter", v.Name)
		}
		o.views = append(o.views, obsidianView{v, parse(v.Filters.And)})
	}
	return o, err
}

// has reports whether v shows the note of env. Every filter is evaluated, whatever the others say.
func (o obsidian) has(v obsidianView, env basestest.Env) (bool, error) {
	shown := true
	for _, f := range slices.Concat(o.filters, v.filters) {
		yes, err := f.Holds(env)
		if err != nil {
			return false, err
		}
		shown = shown && yes
	}
	return shown, nil
}

// env is what a row of the note id, whose file is src, is evaluated in, in a base embedded in the
// day's note.
func (o obsidian) env(id, src string) (basestest.Env, error) {
	props, err := basestest.Properties(src)
	return basestest.Env{
		File:     basestest.Note{Path: record.Dir + "/" + id + ".md", Props: props},
		This:     basestest.Note{Path: viewtest.Day + ".md", Props: map[string]any{"date": basestest.Date(viewtest.Day)}},
		Files:    map[string]basestest.Note{ProjectsFile: {Path: ProjectsFile, Props: map[string]any{viewtest.Inactive: false, "acme/web": true}}},
		Formulas: o.formulas,
	}, err
}

// runOf is the `run` URL the worklog gives record id: none to a ritual whose action is a sentence
// (ritual.Apply).
func runOf(id string) string {
	for _, r := range viewtest.Config().Rituals {
		if id == note.RitualID(r.Name) && len(r.Action.Argv) == 0 {
			return ""
		}
	}
	return note.RunURL("vault", "cmd", viewtest.Day, id)
}

// verbOf is what l, a link of a row whose record's `run` is run, says a click does.
func verbOf(l basestest.Link, run string) (viewmodel.Verb, error) {
	choice, ok := strings.CutPrefix(l.Target, run)
	if !ok {
		return "", fmt.Errorf("%+v is no link of %s", l, run)
	}
	if v := viewmodel.VerbSendBack; choice == v.Item("") && strings.HasSuffix(l.Display, " "+v.Label()) {
		return v, nil
	}
	verbs := map[string]viewmodel.Verb{labelJump: viewmodel.VerbJump, labelReview: viewmodel.VerbReview, labelDiscuss: viewmodel.VerbDiscuss, labelRitual: viewmodel.VerbRitual}
	switch v, ok := verbs[l.Display]; {
	case choice != "":
	case ok:
		return v, nil
	case strings.HasPrefix(l.Display, labelRoute):
		return viewmodel.VerbSend, nil
	}
	return "", fmt.Errorf("unknown link %+v", l)
}

// actions are what the links of env's row in v do. Its columns are all evaluated.
func (o obsidian) actions(v obsidianView, env basestest.Env) (out []viewmodel.Verb, err error) {
	for _, col := range v.Order {
		name, ok := strings.CutPrefix(col, formulaPrefix)
		if !ok {
			continue
		}
		val, err := o.formulas[name].Eval(env)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if name != actionFormula && name != waitingActionFormula && name != sendBackFormula || val == "" {
			continue
		}
		l, ok := val.(basestest.Link)
		if !ok {
			return nil, fmt.Errorf("%s: %#v is no link", name, val)
		}
		verb, err := verbOf(l, env.File.Props[record.KeyRun].(string))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, verb)
	}
	return out, nil
}

// differs is how v shows c otherwise than the table says, "" when it does not.
func (o obsidian) differs(v obsidianView, c viewtest.Case) (string, error) {
	file, err := c.Source()
	if err != nil {
		return "", err
	}
	env, err := o.env(c.ID, file)
	if err != nil {
		return "", err
	}
	if run := runOf(c.ID); run != "" {
		env.File.Props[record.KeyRun] = run
	}
	got, err := o.has(v, env)
	if err != nil {
		return "", err
	}
	if want := slices.Contains(c.FormulaSections(), v.Name); got != want {
		return fmt.Sprintf("shown is %v, want %v", got, want), nil
	}
	if !got {
		return "", nil
	}
	acts, err := o.actions(v, env)
	if err != nil {
		return "", err
	}
	var want []viewmodel.Verb // a day's view has no action
	if !slices.Contains(note.DaySections, v.Name) {
		want = c.FormulaActions(v.Name)
	}
	if !slices.Equal(acts, want) {
		return fmt.Sprintf("offers %q, want %q", acts, want), nil
	}
	return "", nil
}

// disagreements are where the base src shows cases otherwise than the table says, and the views it
// compared.
func disagreements(src []byte, cases []viewtest.Case) (found, views []string, err error) {
	o, err := readBase(src)
	if err != nil {
		return nil, nil, err
	}
	sections := map[string]viewmodel.Section{}
	for _, s := range viewmodel.Of(viewmodel.In{}).Sections {
		sections[s.Name] = s
	}
	for _, v := range o.views {
		s, ok := sections[v.Name]
		if !ok {
			return nil, nil, fmt.Errorf("the view model has no section %q", v.Name)
		}
		delete(sections, v.Name)
		views = append(views, v.Name)
		if (v.GroupBy != nil && v.GroupBy.Property == record.KeyRepo) != s.ByRepo {
			found = append(found, v.Name+": grouped otherwise")
		}
		if (v.Limit != 0) != (v.Name == viewmodel.SectionNext) {
			found = append(found, fmt.Sprintf("%s: limited to %d", v.Name, v.Limit))
		}
		for _, c := range cases {
			differs, err := o.differs(v, c)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %s: %w", v.Name, c.ID, err)
			}
			if differs != "" {
				found = append(found, fmt.Sprintf("%s: %s: %s", v.Name, c.ID, differs))
			}
		}
	}
	for name := range sections {
		return nil, nil, fmt.Errorf("no view shows the section %q", name)
	}
	return found, views, nil
}

// Every view shows the records of the table that the view model puts in its section, each with the
// actions the view model gives it (ADR 0031), but for the differences the table records.
func TestFormulasFollowTheViewModel(t *testing.T) {
	t.Parallel()
	found, views, err := disagreements(Base(viewtest.Config()), viewtest.Cases)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("checked %d records in %d views: %s", len(viewtest.Cases), len(views), strings.Join(views, ", "))
	for _, f := range found {
		t.Error(f)
	}
}

// The formulas give a row what the view model gives it: its icon, its rank, what it asks, why it waits
// and since when. Each record is taken as it is, and with every property its texts are made of.
func TestFormulasSayWhatTheRowSays(t *testing.T) {
	t.Parallel()
	cfg := viewtest.Config()
	o, err := readBase(Base(cfg))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range viewtest.Cases {
		if !slices.Equal(c.FormulaSections(), c.Sections) {
			continue // the formulas read another phase than the row has
		}
		more := c.Front
		for _, prop := range []string{"summary: S", "title: T", "pr: https://x.test/1", "model: m", "waiting_since: 2026-12-19 10:00:00"} {
			if key, _, _ := strings.Cut(prop, " "); !strings.Contains("\n"+c.Front, "\n"+key) {
				more += prop + "\n"
			}
		}
		for _, front := range []string{c.Front, more} {
			c.Front = front
			src, err := c.Source()
			if err != nil {
				t.Fatal(err)
			}
			r, err := record.Parse(c.ID, []byte(src))
			if err != nil {
				t.Fatal(err)
			}
			r.Created = viewtest.Day // so that a finished one has a row
			env, err := o.env(c.ID, src)
			if err != nil {
				t.Fatal(err)
			}
			text := func(formula string) string {
				t.Helper()
				v, err := o.formulas[formula].Eval(env)
				if err != nil {
					t.Errorf("%s: %s: %v", c.ID, formula, err)
				}
				s, _ := v.(string) // an absent property shows as nothing
				return s
			}
			for name := range o.formulas {
				text(name)
			}
			m := viewmodel.Of(viewmodel.In{Records: []*record.Record{r}, Day: viewtest.Day, Config: cfg})
			rows := slices.Concat(m.Section(viewmodel.SectionOpened).Rows, m.Section(viewmodel.SectionBacklog).Rows)
			if len(rows) == 0 {
				continue // a finished event
			}
			row := rows[0]
			if got, want := text(iconFormula), string(row.State.Icon()); got != want {
				t.Errorf("%s: icon %q, want %q", c.ID, got, want)
			}
			if got, err := o.formulas[rankFormula].Eval(env); err != nil || got != float64(viewmodel.Rank(*r)) {
				t.Errorf("%s: rank %v (%v), want %d", c.ID, got, err, viewmodel.Rank(*r))
			}
			if got := text(askFormula); r.WaitsOnDeveloper() && got != row.Ask {
				t.Errorf("%s: asks %q, want %q", c.ID, got, row.Ask)
			}
			if got := text(dayWhyFormula); r.Open() && !r.Done && got != row.WaitsFor {
				t.Errorf("%s: waits for %q, want %q", c.ID, got, row.WaitsFor)
			}
			want := ""
			if row.HeldSince != "" {
				want = "publish held since " + row.HeldSince + ": " + row.Held
			}
			if got := text(heldFormula); got != want {
				t.Errorf("%s: held %q, want %q", c.ID, got, want)
			}
			if got := text(ageFormula); row.Since != "" && got != "since "+row.Since {
				t.Errorf("%s: age %q, want since %q", c.ID, got, row.Since)
			}
		}
	}
}

// A phase a view's filter drops, and a phase the view model gains and the formulas lack, are each
// found; so is a view the view model does not know, one that is gone, and a construct the
// evaluator does not know.
func TestDisagreementsAreFound(t *testing.T) {
	t.Parallel()
	src := string(Base(viewtest.Config()))
	dropped := 0
	filter := func(section, drop string) string { // src without drop in the filters of section
		before, after, _ := strings.Cut(src, "name: "+section+"\n")
		out := strings.Replace(after, drop, "", 1)
		if out == after {
			t.Fatalf("%s has no %s", section, drop)
		}
		return before + "name: " + section + "\n" + out
	}
	split := []string{viewmodel.SectionWaiting, viewmodel.SectionQuick, viewmodel.SectionDesign}
	for _, c := range viewtest.Cases {
		if p := vocab.Phase(c.ID); !p.Valid() || !p.Asks() {
			continue // no phase's own case
		}
		for _, section := range c.Sections {
			if !slices.Contains(split, section) {
				continue // a filter that names no phase
			}
			found, _, err := disagreements([]byte(filter(section, fmt.Sprintf("phase == %q || ", c.ID))), viewtest.Cases)
			if err != nil || !slices.ContainsFunc(found, func(f string) bool { return strings.HasPrefix(f, section+": "+c.ID+": shown") }) {
				t.Errorf("%s without the phase %s: found %q, %v", section, c.ID, found, err)
			}
			dropped++
		}
	}
	if dropped != 10 { // five phases, each in *Waiting on you* and in one of the other two
		t.Errorf("dropped %d phases, want 10", dropped)
	}

	gained := viewtest.Case{ID: "gained", Front: "state: WAITING\nkind: issue\nphase: gained\n", Sections: []string{viewmodel.SectionWaiting, viewmodel.SectionNext, viewmodel.SectionQuick, viewmodel.SectionBacklog}, Actions: []viewmodel.Verb{viewmodel.VerbDiscuss}}
	found, _, err := disagreements([]byte(src), append(slices.Clone(viewtest.Cases), gained))
	if err != nil || len(found) != 3 {
		t.Errorf("a gained phase: found %q, %v", found, err)
	}

	for name, tc := range map[string]struct{ old, by, want string }{
		"an unknown view":     {"name: Backlog\n", "name: Archive\n", `no section "Archive"`},
		"an unknown function": {`route.isEmpty() == false` + "\n", `route.trim() == "x"` + "\n", "unknown function .trim()"},
		"an unknown operator": {"formula.rank > 0", "formula.rank < 0", "unknown operator"},
		"an unknown key":      {"    limit: 20\n", "    skip: 20\n", "skip"},
	} {
		if n := strings.Count(src, tc.old); n != 1 {
			t.Fatalf("%s: %q is there %d times", name, tc.old, n)
		}
		if _, _, err := disagreements([]byte(strings.Replace(src, tc.old, tc.by, 1)), viewtest.Cases); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	at := strings.LastIndex(src, "  - type: table\n")
	if _, _, err := disagreements([]byte(src[:at]), viewtest.Cases); err == nil || !strings.Contains(err.Error(), note.MovingSection) {
		t.Errorf("a view gone: %v", err)
	}
}

// Under each choice of the view filter, every view shows the records that the view model's section has.
func TestFormulasFollowTheViewFilter(t *testing.T) {
	t.Parallel()
	cfg := viewtest.Config()
	cfg.Profile = map[string]config.Profile{"work": {Projects: []string{"Acme/*", "me/Tool"}}, "home": {Projects: []string{"me/garden"}}}
	o, err := readBase(Base(cfg))
	if err != nil {
		t.Fatal(err)
	}
	shown, hidden := 0, 0
	for _, choice := range []string{"", "none", "work", "home", "off", "old"} {
		for _, repo := range []string{"", "acme/web", "ACME/api", "acmes/web", "me/tool", "me/tools", "me/garden", "o/r", viewtest.Inactive} {
			for _, c := range viewtest.Cases {
				if !slices.Equal(c.FormulaSections(), c.Sections) || strings.Contains(c.Front, "repo:") {
					continue
				}
				if repo != "" {
					c.Front += "repo: " + repo + "\n"
				}
				src, err := c.Source()
				if err != nil {
					t.Fatal(err)
				}
				r, err := record.Parse(c.ID, []byte(src))
				if err != nil {
					t.Fatal(err)
				}
				env, err := o.env(c.ID, src)
				if err != nil {
					t.Fatal(err)
				}
				if choice != "" {
					env.Files[ProjectsFile].Props[viewKey] = choice
				}
				m := viewmodel.Of(viewmodel.In{Records: []*record.Record{r}, Inactive: []string{viewtest.Inactive}, Day: viewtest.Day, Config: cfg, View: choice})
				for _, v := range o.views {
					got, err := o.has(v, env)
					if err != nil {
						t.Fatal(err)
					}
					if want := len(m.Section(v.Name).Rows) == 1; got != want {
						t.Errorf("view %q: %s: %s of %q shown is %v, want %v", choice, v.Name, c.ID, repo, got, want)
					}
					if got {
						shown++
					} else if slices.Contains(c.Sections, v.Name) {
						hidden++
					}
				}
			}
		}
	}
	if shown == 0 || hidden == 0 {
		t.Errorf("%d rows shown and %d hidden: the table tells nothing", shown, hidden)
	}
}
