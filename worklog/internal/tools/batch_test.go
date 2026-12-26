package tools

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func batchDeps(t *testing.T) Deps {
	t.Helper()
	return vaultDeps(t, map[string]string{
		"web-20":  issueRecord(t, "web-20", 20, "", "TODO"),
		"web-21":  issueRecord(t, "web-21", 21, "", "TODO"),
		"web-22":  issueRecord(t, "web-22", 22, "", "TODO"),
		"web-23":  issueRecord(t, "web-23", 23, "", "IN_PROGRESS"),
		"api-1":   recordSrc(t, "api-1", "state: TODO\nkind: issue\ntitle: x\nrepo: acme/api\nref: acme/api#1\n", "", ""),
		"ask":     recordSrc(t, "ask", "state: TODO\nkind: decision\ntitle: x\nrepo: acme/web\n", "", ""),
		"stuck":   recordSrc(t, "stuck", "state: WAITING\nkind: batch\ntitle: x\nrepo: acme/web\nsummary: 'stuck: x'\nphase: stuck\n", "", ""),
		"web-24":  issueRecord(t, "web-24", 24, "", "DONE"),
		"running": recordSrc(t, "running", "state: IN_PROGRESS\nkind: batch\ntitle: x\nrepo: acme/web\n", "", ""),
	})
}

func waveOne(members ...string) BatchUpsertInput {
	return BatchUpsertInput{ID: "wave-1", Repo: "acme/web", Title: "Wave 1", Tier: "design",
		Prompt: "/mass-implement acme/web #20 #21", Members: members}
}

// TestBatchUpsert creates a batch and marks its members in one commit, then rewrites it with
// other members: the one left out loses its mark.
func TestBatchUpsert(t *testing.T) {
	t.Parallel()
	d := batchDeps(t)
	var buf bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "batch", []byte(`{"id":"wave-1","repo":"acme/web","title":"Wave 1","tier":"design",`+
		`"prompt":"/mass-implement acme/web #20 #21","members":["web-20","web-21"]}`), &buf); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, `"created": true`) || !strings.Contains(got, `"batch": "wave-1"`) {
		t.Errorf("output:\n%s", got)
	}
	b := d.rec(t, "wave-1")
	p, err := b.Prompt()
	if err != nil || p == nil || p.To != "acme/web" || !strings.Contains(p.Body, "/mass-implement acme/web #20 #21") {
		t.Errorf("prompt %+v, %v", p, err)
	}
	if b.Kind != record.KindBatch || b.State.String() != "TODO" || b.Repo != "acme/web" || b.Tier != "design" || b.Run == "" || b.Created != fixtureDate {
		t.Errorf("batch %+v", b)
	}
	if msg, files := d.lastCommit(t); !strings.HasPrefix(msg, "worklog(2026-10-16): batch_upsert: create wave-1: web-20, web-21\n") ||
		!slices.Equal(files, []string{"worklog/items/wave-1.md", "worklog/items/web-20.md", "worklog/items/web-21.md"}) {
		t.Errorf("commit %q %v", msg, files)
	}

	out, err := d.batchUpsert(t.Context(), waveOne("web-21", "web-22"))
	if err != nil || out.Created || len(out.Members) != 2 || out.Members[1].ID != "web-22" {
		t.Fatalf("rewrite: %+v, %v", out, err)
	}
	for id, want := range map[string]string{"web-20": "", "web-21": "wave-1", "web-22": "wave-1"} {
		if r := d.rec(t, id); r.Batch != want || r.State.String() != "TODO" {
			t.Errorf("%s: %+v, want batch %q", id, r, want)
		}
	}
	if out, err = d.batchUpsert(t.Context(), waveOne("web-21", "web-22")); err != nil || out.Changed {
		t.Errorf("the same batch again: %+v, %v", out, err)
	}

	// A member that runs in its batch is claimed, for another batch.
	for _, id := range []string{"wave-1", "web-22"} {
		if _, err := d.itemTransition(t.Context(), ItemTransitionInput{Item: id, To: "IN_PROGRESS"}); err != nil {
			t.Fatal(err)
		}
	}
	two := waveOne("web-22")
	two.ID = "wave-2"
	if _, err := d.batchUpsert(t.Context(), two); !errors.Is(err, record.ErrClaimed) {
		t.Errorf("a member running in another batch: %v, want ErrClaimed", err)
	}

	// An open batch keeps its members from another; a dropped one gives them up.
	two.Members = []string{"web-21"}
	if _, err := d.batchUpsert(t.Context(), two); err == nil || !strings.Contains(err.Error(), "web-21 is in the batch wave-1") {
		t.Errorf("a member of another batch: %v", err)
	}
	if _, err := d.itemTransition(t.Context(), ItemTransitionInput{Item: "wave-1", To: "DROPPED", Summary: "regrouped"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.batchUpsert(t.Context(), two); err != nil || d.rec(t, "web-21").Batch != "wave-2" {
		t.Errorf("a member of a dropped batch: %v", err)
	}
}

// TestBatchUpsertRefuses writes nothing when the batch or one member cannot be.
func TestBatchUpsertRefuses(t *testing.T) {
	t.Parallel()
	d := batchDeps(t)
	with := func(edit func(*BatchUpsertInput)) BatchUpsertInput {
		in := waveOne("web-20")
		edit(&in)
		return in
	}
	for want, in := range map[string]BatchUpsertInput{
		"needs members":            waveOne(),
		"listed twice":             waveOne("web-20", "web-20"),
		"no such record: web-99":   waveOne("web-20", "web-99"),
		"ask is no issue's record": waveOne("web-20", "ask"),
		"api-1 is in the project":  waveOne("web-20", "api-1"),
		"web-23 is IN_PROGRESS":    waveOne("web-20", "web-23"),
		"web-24 is DONE":           with(func(in *BatchUpsertInput) { in.ID, in.Members = "stuck", []string{"web-24"} }),
		"running is IN_PROGRESS":   with(func(in *BatchUpsertInput) { in.ID = "running" }),
		"ask is of kind decision":  with(func(in *BatchUpsertInput) { in.ID = "ask" }),
		"needs a prompt":           with(func(in *BatchUpsertInput) { in.Prompt = " " }),
		"want one line":            with(func(in *BatchUpsertInput) { in.Title = "" }),
		"want owner/repo":          with(func(in *BatchUpsertInput) { in.Repo = "web" }),
		"unknown tier":             with(func(in *BatchUpsertInput) { in.Tier = "nope" }),
	} {
		_, err := d.batchUpsert(t.Context(), in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", in, err, want)
		}
		claimed := strings.Contains(want, " is IN_PROGRESS") || strings.Contains(want, " is DONE")
		if errors.Is(err, record.ErrClaimed) != claimed {
			t.Errorf("%v: is ErrClaimed %v, want %v", err, !claimed, claimed)
		}
	}
	if d.hasRecord("wave-1") || d.rec(t, "web-20").Batch != "" {
		t.Error("a refused batch was written")
	}
}
