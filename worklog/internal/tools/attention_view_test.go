package tools

import (
	"bytes"
	_ "embed"
	"io"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// attentionGolden is what attention printed of attended before it read the dashboard's view model
// (ADR 0031).
//
//go:embed testdata/attention.json
var attentionGolden string

// attended are records of every reason attention lists, and of those it leaves out.
var attended = map[string]string{
	"action":         "state: TODO\nkind: action\ntitle: by hand\n",
	"action-asks":    "state: WAITING\nphase: question\nkind: action\nsummary: 'question: which?'\ntitle: by hand\n",
	"awaiting":       "state: IN_PROGRESS\nphase: awaiting\nkind: issue\ntitle: awaiting\n",
	"blocked":        "state: IN_PROGRESS\nkind: issue\ntitle: at a prompt\nrepo: acme/web\npane: w1/p1\nblocked: true\n",
	"by-hand":        "state: WAITING\nkind: issue\ntitle: on a call\nsummary: on a call\n",
	"decision":       "state: TODO\nkind: decision\ntitle: a decision\ntier: design\nsummary: not shown\npane: w1/p2\nblocked: true\n",
	"decision-asks":  "state: WAITING\nphase: stuck\nkind: decision\ntitle: a stuck decision\nsummary: 'stuck: beyond me'\ntier: architecture\n",
	"decision-box":   "state: TODO\nkind: decision\ntitle: ticked\ndone: true\n",
	"done":           "state: DONE\nkind: decision\ntitle: finished\n",
	"dropped":        "state: DROPPED\nphase: stuck\nkind: issue\ntitle: dropped\n",
	"event":          "state: TODO\nkind: event\ntitle: an event\nsummary: 'GitHub: low budget'\n",
	"event-asks":     "state: WAITING\nphase: question\nkind: event\ntitle: an event\nsummary: 'question: now?'\n",
	"exited":         "state: WAITING\nphase: exited\nstage: implement\nkind: issue\ntitle: exited\nrepo: acme/web\nsummary: 'worker exited: gone'\npane: w1/p7\n",
	"issue":          "state: TODO\nkind: issue\ntitle: queued\nroute: /implement\n",
	"not-waiting":    "state: IN_PROGRESS\nphase: question\nkind: issue\ntitle: moved on\nsummary: 'question: old'\n",
	"owes":           "state: WAITING\nkind: issue\ntitle: no phase yet\nsummary: 'question: which?'\n",
	"question":       "state: WAITING\nphase: question\nstage: implement\nkind: issue\ntitle: asks\nrepo: acme/web\nref: acme/web#3\nsummary: 'question: which?'\n",
	"refused":        "state: WAITING\nphase: refused\nstage: publish\ngate: deny\nws: /ws/r\nkind: issue\ntitle: refused\nrepo: acme/web\nsummary: 'publish refused: deny: x'\npane: w1/p8\nblocked: true\n",
	"refused-hard":   "state: WAITING\nphase: refused\nstage: publish\ngate: branch\nws: /ws/h\nkind: batch\ntitle: refused hard\nsummary: 'publish refused: branch: x'\n",
	"refused-left":   "state: IN_PROGRESS\nphase: refused\ngate: deny\nws: /ws/l\nkind: issue\ntitle: left\nsummary: 'publish refused: deny: x'\n",
	"refused-no-ws":  "state: WAITING\nphase: refused\ngate: deny\nkind: issue\ntitle: no checkout\nsummary: 'publish refused: deny: x'\n",
	"refused-report": "state: WAITING\nphase: refused-report\nkind: issue\ntitle: report\nsummary: 'stalled: report skipped: no'\n",
	"review":         "state: IN_REVIEW\nkind: issue\ntitle: in review\npr: https://github.com/acme/web/pull/4\n",
	"question-two":   "state: WAITING\nphase: question\nkind: issue\ntitle: asks too\nsummary: 'question: and this?'\n",
	"ritual-login":   "state: TODO\nkind: ritual\ntitle: anything\nsummary: ' expired '\n",
	"ritual-orphan":  "state: TODO\nkind: ritual\ntitle: anything\nsummary: expired\n",
	"send":           "state: TODO\nkind: send\ntitle: sent\n",
	"stalled":        "state: WAITING\nphase: stalled\nkind: issue\ntitle: stalled\nsummary: 'stalled: worker idle in pane w1/p9'\npane: w1/p9\n",
	"stuck":          "state: WAITING\nphase: stuck\nkind: issue\ntitle: stuck\nref: acme/web#5\ntier: basic-implementation\nsummary: 'stuck: too hard'\n",
	"triage":         "state: TODO\nkind: triage\ntitle: to triage\nrepo: acme/web\nref: acme/web#6\nsummary: not shown\n",
	"triage-asks":    "state: WAITING\nphase: question\nkind: triage\ntitle: a triage asks\nrepo: acme/web\nref: acme/web#7\nsummary: 'question: how?'\n",
}

func TestAttentionPrintsAsItDid(t *testing.T) {
	t.Parallel()
	recs := map[string]string{}
	for id, fm := range attended {
		recs[id] = recordSrc(t, id, fm, "", "")
	}
	d := sendDeps(t, recs, newFakeRex(t,
		rexAgent("claude", "web-1", "blocked", "/src/web", 1),
		rexAgent("claude", "web-2", "blocked", "/src/web", 2),
		rexAgent("claude", "web-3", "blocked", "/src/web", 3),
		rexAgent("claude", "web-4", "idle", "/src/web", 4)))
	d.Config.Rituals = []config.Ritual{{Name: "login", Scope: "global"}}
	var got bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "attention", []byte(`{}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.String() != attentionGolden {
		t.Errorf("attention prints\n%s\nwant\n%s", got.String(), attentionGolden)
	}
}

// A refused run that keeps its refusal is listed with the question it asks.
func TestAttentionAsksTheQuestion(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, map[string]string{"r": recordSrc(t, "r", attended["refused"]+"refusal: {count: 1, paths: [{path: ci.yml, added: 6, removed: 0}]}\n", "", "")}, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.Async) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := out.Async[0].Text; !strings.HasPrefix(got, "This run changed 1 file agents may not change without you: ci.yml (+6 -0). Review opens the whole change") {
		t.Errorf("asks %q", got)
	}
}

// A publish held for the signing agent is listed once it was held for too long, with what to check.
func TestAttentionListsAHeldPublish(t *testing.T) {
	t.Parallel()
	const held = "state: IN_PROGRESS\nphase: awaiting\nkind: issue\ntitle: t\nrepo: acme/web\nws: /ws/h\nheld_reason: the signing agent refused to sign\nheld_since: '2026-12-24 10:00:00'\n"
	d := sendDeps(t, map[string]string{
		"short": recordSrc(t, "short", held, "", ""),
		"long":  recordSrc(t, "long", held+"hold_overdue: true\n", "", ""),
	}, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.Async) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	want := viewmodel.AskHeld + "the signing agent refused to sign" + viewmodel.AskHeldDoes + " Held since 2026-12-24 10:00:00."
	if v := out.Async[0]; v.Item != "long" || v.Why != "publish held" || v.Text != want {
		t.Errorf("lists %+v", v)
	}
}

// The answer a triage's row offers is a command of this CLI, and leaves the answer where bosun
// reads it.
func TestAnswerActionIsAVerb(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, map[string]string{"web-7": recordSrc(t, "web-7", attended["triage-asks"], "", "")}, newFakeRex(t))
	args, err := viewmodel.Action{Verb: viewmodel.VerbAnswer, ID: "web-7"}.Command("", config.Flags{}, fixtureDate, "the second one")
	if err != nil || len(args) != 3 || args[0] != "note" {
		t.Fatalf("command %q, %v", args, err)
	}
	if err := RunVerb(t.Context(), All(d), args[1], []byte(args[2]), io.Discard); err != nil {
		t.Fatal(err)
	}
	r := d.rec(t, "web-7")
	if answer, ok := vocab.Answer(r.Summary); !ok || answer != "the second one" || r.State != note.Waiting || r.Asks() {
		t.Errorf("the record says %q, %s, phase %q", r.Summary, r.State, r.Phase)
	}
}
