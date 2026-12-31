// Package viewtest is a table of records that covers what the dashboard tells apart, with the
// sections each belongs to and the actions its row offers. It is data, a record being its source,
// so that whatever shows the dashboard can be checked against the same table.
package viewtest

import (
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	vm "github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// Day is the day the sections of a day are of.
const Day = "2026-12-20"

// Inactive is the project that is switched off.
const Inactive = "acme/off"

// Config is the config the actions are of: it has the ritual of one Case, and one whose action is a
// sentence.
func Config() config.Config {
	return config.Config{Rituals: []config.Ritual{
		{Name: "login", Action: config.RitualAction{Argv: []string{"login"}}},
		{Name: "water", Action: config.RitualAction{Text: "Water the plants."}},
	}}
}

// Case is one record and what the dashboard makes of it.
type Case struct {
	ID       string
	Front    string // its frontmatter
	Prompt   bool   // it carries a prompt
	Sections []string
	Actions  []vm.Verb
	// Formulas is what Obsidian's formulas knowingly make of it instead, nil where they do the same.
	Formulas *Formulas
}

// Formulas is where Obsidian's formulas differ from a Case. A field left nil does not differ.
type Formulas struct {
	Why      string
	Sections []string
	// Actions are what a row's links are labelled as: the action column's, a route being VerbSend,
	// then the publish column's. A click does what the Case says, whatever the label.
	Actions []vm.Verb
	// Elsewhere is Actions in the sections other than *Waiting on you*, nil where it is the same.
	Elsewhere []vm.Verb
}

// FormulaSections are the sections Obsidian's formulas put c in.
func (c Case) FormulaSections() []string {
	if c.Formulas != nil && c.Formulas.Sections != nil {
		return c.Formulas.Sections
	}
	return c.Sections
}

// FormulaActions are the actions Obsidian's formulas label c's links as in section, for a record
// with the `run` URL the worklog writes.
func (c Case) FormulaActions(section string) []vm.Verb {
	switch f := c.Formulas; {
	case f == nil:
	case section != vm.SectionWaiting && f.Elsewhere != nil:
		return f.Elsewhere
	case f.Actions != nil:
		return f.Actions
	}
	return c.Actions
}

// Source is the record's file.
func (c Case) Source() (string, error) {
	src := "---\n" + c.Front + "---\n"
	if c.Prompt {
		p, err := note.RenderPrompt(c.ID, note.PromptUnit{To: "acme/web", Body: "Do it."})
		if err != nil {
			return "", err
		}
		src += p
	}
	return src, nil
}

const (
	noPhase      = "they read the phase from the summary until a write stores it"
	byRoute      = "their label goes by the route, though the click goes by the prompt"
	noAnswer     = "they link no answer"
	oldRitual    = "they do not know which rituals are configured, and its link stays"
	ritualByKind = "their label goes by kind alone, though the click needs the ritual- prefix"
	oneAction    = "the send back of a run to review is linked in Waiting on you alone"
)

// labelled is a difference in the labels alone.
func labelled(why string, v ...vm.Verb) *Formulas { return &Formulas{Why: why, Actions: v} }

func verbs(v ...vm.Verb) []vm.Verb { return v }

// in is the sections given and the backlog, which has every open record. A day's come after it.
func in(s ...string) []string { return slices.Concat(s, []string{vm.SectionBacklog}) }

// Cases is the table. Sections are in the dashboard's order.
var Cases = []Case{
	// The states.
	{ID: "todo", Front: "state: TODO\nkind: issue\n", Sections: in(), Actions: verbs(vm.VerbDiscuss)},
	{ID: "todo-prompt", Front: "state: TODO\nkind: issue\n", Prompt: true, Sections: in(), Actions: verbs(vm.VerbSend), Formulas: labelled(byRoute, vm.VerbDiscuss)},
	{ID: "todo-pinned", Front: "state: TODO\nkind: issue\nnext: 2\n", Sections: in(vm.SectionNext), Actions: verbs(vm.VerbDiscuss)},
	{ID: "queued", Front: "state: TODO\nkind: issue\nroute: /implement\n", Prompt: true, Sections: in(vm.SectionQueue), Actions: verbs(vm.VerbSend)},
	{ID: "queued-no-prompt", Front: "state: TODO\nkind: issue\nroute: /implement\n", Sections: in(vm.SectionQueue), Actions: verbs(vm.VerbDiscuss), Formulas: labelled(byRoute, vm.VerbSend)},
	{ID: "queued-batch", Front: "state: TODO\nkind: batch\nroute: /mass-implement\n", Prompt: true, Sections: in(vm.SectionQueue), Actions: verbs(vm.VerbSend)},
	{ID: "in-progress", Front: "state: IN_PROGRESS\nkind: issue\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "in-review", Front: "state: IN_REVIEW\nkind: issue\nphase: published\npr: acme/web#4\n", Prompt: true, Sections: in(vm.SectionNext, vm.SectionInReview), Actions: verbs(vm.VerbReview)},
	{ID: "in-review-no-pr", Front: "state: IN_REVIEW\nkind: issue\n", Sections: in(vm.SectionNext, vm.SectionInReview), Actions: verbs(vm.VerbDiscuss)},
	{ID: "in-review-no-pr-prompt", Front: "state: IN_REVIEW\nkind: issue\nroute: /implement\n", Prompt: true, Sections: in(vm.SectionNext, vm.SectionInReview), Actions: verbs(vm.VerbSend)},
	{ID: "waiting-by-hand", Front: "state: WAITING\nkind: issue\nsummary: on a call\n", Sections: in(), Actions: verbs(vm.VerbDiscuss)},
	{ID: "done", Front: "state: DONE\nkind: decision\nnext: 1\nrun: x\n"},
	{ID: "dropped", Front: "state: DROPPED\nkind: issue\nphase: stuck\nblocked: true\npane: w1/p1\n"},

	// The phases.
	{ID: "working", Front: "state: IN_PROGRESS\nkind: issue\nphase: working\nws: /ws/a\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "awaiting", Front: "state: IN_PROGRESS\nkind: issue\nphase: awaiting\nws: /ws/a\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "held", Front: "state: IN_PROGRESS\nkind: issue\nphase: awaiting\nws: /ws/a\nheld_reason: no agent\nheld_since: 2026-12-19 10:00:00\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "held-overdue", Front: "state: IN_PROGRESS\nkind: issue\nphase: awaiting\nws: /ws/a\nheld_reason: no agent\nheld_since: 2026-12-19 10:00:00\nhold_overdue: true\n", Sections: in(vm.SectionWaiting, vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "reviewing", Front: "state: IN_PROGRESS\nkind: issue\nphase: review\nws: /ws/a\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "question", Front: "state: WAITING\nkind: issue\nphase: question\nsummary: 'question: which?'\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "question-design", Front: "state: WAITING\nkind: issue\nphase: question\ntier: design\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionDesign), Actions: verbs(vm.VerbDiscuss)},
	{ID: "question-architecture", Front: "state: WAITING\nkind: issue\nphase: question\ntier: architecture\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionDesign), Actions: verbs(vm.VerbDiscuss)},
	{ID: "question-moved-on", Front: "state: IN_PROGRESS\nkind: issue\nphase: question\n", Sections: in(vm.SectionNext, vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "question-no-phase", Front: "state: WAITING\nkind: issue\nsummary: 'question: which?'\n", Sections: in(), Actions: verbs(vm.VerbDiscuss), Formulas: &Formulas{Why: noPhase, Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick)}},
	{ID: "stuck", Front: "state: WAITING\nkind: issue\nphase: stuck\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionDesign), Actions: verbs(vm.VerbDiscuss)},
	{ID: "stalled", Front: "state: WAITING\nkind: issue\nphase: stalled\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "exited", Front: "state: WAITING\nkind: issue\nphase: exited\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "refused-report", Front: "state: WAITING\nkind: issue\nphase: refused-report\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "refused", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\npane: w1/p1\nblocked: true\n", Prompt: true, Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "refused-hard", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: branch\nws: /ws/a\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "refused-old-key", Front: "state: WAITING\nkind: issue\npublish: refused\nws: /ws/a\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "refused-old-gate", Front: "state: WAITING\nkind: issue\npublish: refused\nws: /ws/a\nsummary: 'publish refused: deny: x'\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "refused-old-key-left", Front: "state: IN_PROGRESS\nkind: issue\nphase: working\npublish: refused\nws: /ws/a\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},
	{ID: "refused-no-checkout", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\npane: w1/p1\nblocked: true\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbDiscuss)},
	{ID: "refused-moved-on", Front: "state: IN_PROGRESS\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\n", Sections: in(vm.SectionWaiting, vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},

	// The gates, with what the question of each is made of.
	{ID: "gate-deny", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\nrefusal: {count: 1, paths: [{path: .github/workflows/ci.yml, added: 6, removed: 0}]}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-deny-many", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\nrefusal: {count: 7, paths: [{path: ci/a, added: 1, removed: 2}, {path: ci/b, added: 0, removed: 0, binary: true}, {path: ci/c, added: 0, removed: 9}, {path: ci/d, added: 1, removed: 1}, {path: ci/e, added: 1, removed: 1}]}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-deny-shown", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\nrefusal: {count: 1, paths: [{path: \"ci/a\\nb\", shown: '\"ci/a?b\"', added: 6, removed: 0}], oversize: true, unreviewed: true}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-size-blocking", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: size\nws: /ws/a\nrefusal: {count: 45, limit: 40, of: files, blocking: true}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-size", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: size\nws: /ws/a\nrefusal: {count: 45, limit: 40, of: files}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-size-lines", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: size\nws: /ws/a\nrefusal: {count: 900, limit: 800, of: lines}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-review", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: review\nws: /ws/a\nrefusal: {count: 1}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-review-many", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: review\nws: /ws/a\nrefusal: {count: 3}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-review-none", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: review\nws: /ws/a\nrefusal: {reason: the reviewer stopped}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-deny-again", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: deny\nws: /ws/a\nrefusal: {count: 1, paths: [{path: ci/a, added: 6, removed: 0}], reviewed: {comments: 1, changed: false, unanswered: 0}}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-size-again", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: size\nws: /ws/a\nrefusal: {count: 45, limit: 40, of: files, reviewed: {comments: 2, changed: true, unanswered: 0}}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-size-again-open", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: size\nws: /ws/a\nrefusal: {count: 45, limit: 40, of: files, reviewed: {comments: 3, changed: false, unanswered: 2}}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-review-again", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: review\nws: /ws/a\nrefusal: {count: 3, reviewed: {comments: 2, changed: false, unanswered: 1}}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-review-none-again", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: review\nws: /ws/a\nrefusal: {reason: the reviewer stopped, reviewed: {comments: 1, changed: true, unanswered: 1}}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbReview, vm.VerbSendBack), Formulas: &Formulas{Why: oneAction, Elsewhere: verbs(vm.VerbReview)}},
	{ID: "gate-bookmarks", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: bookmarks\nws: /ws/a\nrefusal: {reason: '\"a\" is the trunk'}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "gate-branch", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: branch\nws: /ws/a\nrefusal: {reason: it is taken}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "gate-project", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: project\nws: /ws/a\nrefusal: {reason: it is no checkout}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "gate-format", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: format\nws: /ws/a\nrefusal: {reason: 'a: exit 1'}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "gate-sign", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: sign\nws: /ws/a\nrefusal: {reason: no key}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},
	{ID: "gate-unknown", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: new-gate\nws: /ws/a\nrefusal: {reason: it is new}\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)},

	// The panes.
	{ID: "blocked", Front: "state: IN_PROGRESS\nkind: issue\nphase: working\nws: /ws/a\npane: w1/p1\nblocked: true\n", Prompt: true, Sections: in(vm.SectionWaiting, vm.SectionInProgress), Actions: verbs(vm.VerbJump)},
	{ID: "blocked-in-review", Front: "state: IN_REVIEW\nkind: issue\npr: acme/web#4\npane: w1/p1\nblocked: true\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionInReview), Actions: verbs(vm.VerbJump)},
	{ID: "blocked-no-pane", Front: "state: TODO\nkind: issue\nblocked: true\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbDiscuss)},
	{ID: "pane", Front: "state: IN_PROGRESS\nkind: issue\npane: w1/p1\n", Sections: in(vm.SectionInProgress), Actions: verbs(vm.VerbDiscuss)},

	// The kinds.
	{ID: "no-kind", Front: "state: TODO\nroute: /implement\n", Prompt: true, Sections: in(), Actions: verbs(vm.VerbSend)},
	{ID: "sent", Front: "state: TODO\nkind: send\nroute: /implement\n", Prompt: true, Sections: in(), Actions: verbs(vm.VerbSend)},
	{ID: "decision", Front: "state: TODO\nkind: decision\n", Sections: in(vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "decision-design", Front: "state: TODO\nkind: decision\ntier: design\n", Sections: in(vm.SectionNext, vm.SectionDesign), Actions: verbs(vm.VerbDiscuss)},
	{ID: "triage", Front: "state: TODO\nkind: triage\nref: acme/web#7\n", Sections: in(vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "triage-asks", Front: "state: WAITING\nkind: triage\nphase: question\nref: acme/web#7\nsummary: 'question: how?'\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss, vm.VerbAnswer), Formulas: labelled(noAnswer, vm.VerbDiscuss)},
	{ID: "triage-asks-repo", Front: "state: WAITING\nkind: triage\nphase: question\nsummary: 'question: which repo?'\n", Sections: in(vm.SectionWaiting, vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "triage-answered", Front: "state: WAITING\nkind: triage\nref: acme/web#7\nsummary: 'answer: so'\n", Sections: in(vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "action", Front: "state: TODO\nkind: action\nchanged: " + Day + "\n", Sections: append(in(vm.SectionQuick), vm.SectionMoving), Actions: verbs(vm.VerbDiscuss)},
	{ID: "action-ticked", Front: "state: TODO\nkind: action\ndone: true\nchanged: " + Day + "\n", Sections: in(vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "ritual-login", Front: "state: TODO\nkind: ritual\n", Sections: in(vm.SectionQuick), Actions: verbs(vm.VerbRitual)},
	{ID: "login", Front: "state: TODO\nkind: ritual\n", Sections: in(vm.SectionQuick), Actions: verbs(vm.VerbDiscuss), Formulas: labelled(ritualByKind, vm.VerbRitual)},       // kind ritual without the ritual- prefix
	{ID: "ritual-tools-7", Front: "state: WAITING\nkind: issue\nphase: refused\ngate: branch\nws: /ws/a\n", Sections: in(vm.SectionWaiting), Actions: verbs(vm.VerbSendBack)}, // a repo named ritual-tools
	{ID: "ritual-water", Front: "state: TODO\nkind: ritual\n", Sections: in(vm.SectionQuick)},
	{ID: "ritual-gone", Front: "state: TODO\nkind: ritual\n", Sections: in(vm.SectionQuick), Formulas: labelled(oldRitual, vm.VerbRitual)}, // no longer configured
	{ID: "event", Front: "state: TODO\nkind: event\ncreated: " + Day + "\nchanged: " + Day + "\n", Sections: in(vm.SectionQuick), Actions: verbs(vm.VerbDiscuss)},
	{ID: "event-asks", Front: "state: WAITING\nkind: event\nphase: question\npane: w1/p1\nblocked: true\n", Sections: in(vm.SectionNext, vm.SectionQuick), Actions: verbs(vm.VerbJump)},

	// The day.
	{ID: "landed", Front: "state: DONE\nkind: issue\ncreated: " + Day + "\nclosed: " + Day + "\nchanged: " + Day + "\n", Sections: []string{vm.SectionLanded, vm.SectionOpened}},
	{ID: "landed-dropped", Front: "state: DROPPED\nkind: issue\nclosed: " + Day + "\n", Sections: []string{vm.SectionLanded}},
	{ID: "landed-event", Front: "state: DONE\nkind: event\nclosed: " + Day + "\n"},
	{ID: "reopened", Front: "state: TODO\nkind: issue\nclosed: " + Day + "\n", Sections: in(), Actions: verbs(vm.VerbDiscuss)},
	{ID: "opened", Front: "state: TODO\nkind: issue\ncreated: " + Day + "\n", Sections: append(in(), vm.SectionOpened), Actions: verbs(vm.VerbDiscuss)},
	{ID: "moving", Front: "state: TODO\nkind: issue\ncreated: 2026-12-19\nchanged: " + Day + "\n", Sections: append(in(), vm.SectionMoving), Actions: verbs(vm.VerbDiscuss)},
	{ID: "moved-before", Front: "state: TODO\nkind: issue\nchanged: 2026-12-19\n", Sections: in(), Actions: verbs(vm.VerbDiscuss)},

	{ID: "inactive", Front: "state: WAITING\nkind: decision\nphase: question\nrepo: " + Inactive + "\ncreated: " + Day + "\n"},
}
