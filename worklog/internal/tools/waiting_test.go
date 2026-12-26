package tools

import (
	"maps"
	"testing"
)

// attention lists what the dashboard's *Waiting on you* does (record.WaitsOnDeveloper), from the
// phase: a summary rewritten since changes neither.
func TestAttentionListsWhatWaitsOnTheDeveloper(t *testing.T) {
	t.Parallel()
	front := map[string]string{
		"refused":  "state: WAITING\nphase: refused\nsummary: reworded\n",
		"old":      "state: WAITING\npublish: refused\nsummary: reworded\n",
		"question": "state: WAITING\nphase: question\nsummary: reworded\n",
		"stalled":  "state: WAITING\nphase: stalled\nsummary: \"stalled: idle\"\n",
		"report":   "state: WAITING\nphase: refused-report\nsummary: \"stalled: report skipped: no\"\n",
		"by-hand":  "state: WAITING\nsummary: on a call\n",
		"exited":   "state: WAITING\nphase: exited\nsummary: \"worker exited: gone\"\n",
		// Written before the key.
		"old-exit": "state: WAITING\nsummary: \"worker exited: gone\"\n",
		"awaiting": "state: IN_PROGRESS\nphase: awaiting\n",
	}
	want := map[string]string{
		"refused": "publish refused: reworded", "old": "publish refused: reworded", "question": "question: reworded",
		"stalled": "stalled: idle", "report": "stalled: report skipped: no",
		"exited": "exited: gone", "old-exit": "exited: gone",
	}
	recs := map[string]string{}
	for id, fm := range front {
		recs[id] = recordSrc(t, id, fm+"kind: issue\ntitle: "+id+"\n", "", "")
	}
	d := sendDeps(t, recs, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range out.Async {
		got[v.Item] = v.Why + ": " + v.Text
	}
	if !maps.Equal(got, want) {
		t.Errorf("attention = %q, want %q", got, want)
	}
}

// The record view and attention show the run's stage.
func TestStageIsShown(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, map[string]string{
		"r-1": recordSrc(t, "r-1", "state: WAITING\nphase: refused\nstage: review\nsummary: no\nkind: issue\ntitle: t\n", "", ""),
	}, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.Async) != 1 || out.Async[0].Stage != "review" {
		t.Errorf("attention %+v, %v", out.Async, err)
	}
	if v, err := recordView(d.rec(t, "r-1")); err != nil || v.Stage != "review" {
		t.Errorf("view %+v, %v", v, err)
	}
}
