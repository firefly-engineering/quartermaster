package tools

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// recordViewsGolden is what the verbs printed of these records before the record's shape was shared
// with bosun: other consumers read it too, so a key, its order or its omission does not change by
// accident.
//
//go:embed testdata/record-views.json
var recordViewsGolden string

// viewed are the records of the fixture: together they set every key of a record's view, and the
// bare one sets only what a record must have.
var viewed = map[string]string{
	"action-id": "state: DONE\nkind: action\ntitle: By hand\ncreated: 2026-01-01\nclosed: 2026-01-02\ndone: true\n",
	"bare-id":   "state: TODO\n",
	"full-id": "state: IN_REVIEW\nkind: issue\ntitle: A <title> & more\nrepo: o/r\nref: o/r#7\nbatch: a-batch\ntier: design\nroute: /implement\n" +
		"labels: [bug, tier:design]\nsummary: A summary\npr: https://github.com/o/r/pull/70\nlinks: [https://example.com/a, https://example.com/b]\n" +
		"next: 2\nrun: obsidian://shell-commands?x=1&y=2\npane: s/p\nws: /w/o/r/issue-7\nmodel: a-model\nharness: a-harness\n" +
		"phase: published\nstage: publish\nrework: {outcome: kept-first, reason: no better}\nreview_round: 2\nbranches: [bottom, top]\n" +
		"created: 2026-01-01\nclosed: 2026-01-02\nreopened: 2026-01-01T10:00:00Z\n",
	"pane-id":    "state: IN_PROGRESS\nkind: triage\npane: s/p\n",
	"waiting-id": "state: WAITING\nkind: triage\nphase: stalled\nsummary: 'stalled: idle'\nrework: {outcome: reworked}\n",
}

func TestRecordViewPrintsAsItDid(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	items := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, "items")
	if err := os.MkdirAll(items, 0o755); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for _, id := range slices.Sorted(maps.Keys(viewed)) {
		src := "---\n" + viewed[id] + "---\n"
		if id == "full-id" {
			unit, err := note.RenderPrompt(id, note.PromptUnit{To: "o/r", Body: "Do it.\n\nThen stop."})
			if err != nil {
				t.Fatal(err)
			}
			src += unit
		}
		if err := os.WriteFile(filepath.Join(items, id+".md"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunVerb(t.Context(), All(d), "record", []byte(`{"id":"`+id+`"}`), &got); err != nil {
			t.Fatal(err)
		}
	}
	// A note item's view shares the dispatch and prompt.
	b, err := json.MarshalIndent(itemView(&note.Item{ID: "note-id", Title: "An item", Prompt: &note.Prompt{To: "o/r", Body: "Do it."},
		Dispatch: &note.Dispatch{Pane: "s/p", Workspace: "/w/o/r/issue-7"}}), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got.Write(append(b, '\n'))
	if got.String() != recordViewsGolden {
		t.Errorf("the printed records changed\n got %s\nwant %s", got.String(), recordViewsGolden)
	}
}
