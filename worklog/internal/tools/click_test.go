package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

// What a dashboard's row offers is what `worklog send` does with the item its command names, by
// every verb but answer, whose command is no send (TestAnswerActionIsAVerb).
func TestClickDoesWhatTheRowOffers(t *testing.T) {
	t.Parallel()
	for _, c := range viewtest.Cases {
		src, err := c.Source()
		if err != nil {
			t.Fatal(err)
		}
		r, err := record.Parse(c.ID, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range c.Actions {
			if want == viewmodel.VerbAnswer {
				continue
			}
			args, err := viewmodel.Action{Verb: want, ID: c.ID}.Command("/vault", viewtest.Day, "")
			if err != nil || len(args) != 4 || args[0] != "send" {
				t.Fatalf("%s: %s is the command %q, %v", c.ID, want, args, err)
			}
			id, choice := record.CutChoice(args[3])
			if got, err := clickVerb(choice, r); err != nil || id != c.ID || got != want {
				t.Errorf("%s: the click does %s of %s (%v), the row offers %s", c.ID, got, id, err, want)
			}
		}
	}
}

// Click treats a record as a ritual only when its record exists, has kind ritual and an id
// starting with "ritual-"; a missing record, a non-ritual record whose id starts with "ritual-",
// a ritual record without the prefix, a bad date or another vault opens no ritual tab.
func TestClickRitualByKind(t *testing.T) {
	t.Parallel()
	d, h := ritualRexDeps(t, new(bool))
	vault, err := d.vault()
	if err != nil {
		t.Fatal(err)
	}
	write := func(id, kind string) {
		t.Helper()
		p := filepath.Join(vault, "items", id+".md")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("---\nstate: TODO\nkind: "+kind+"\ntitle: T\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Missing record: fails and opens no ritual tab.
	if _, err := d.Click(t.Context(), vault, "2026-10-16", "ritual-gcloud"); err == nil {
		t.Fatal("missing record succeeded")
	}
	if h.Writes() != "" {
		t.Fatalf("missing record wrote to rex:\n%s", h.Writes())
	}

	// Non-ritual record whose id matches a configured ritual: never opens a ritual tab.
	write("ritual-gcloud", "issue")
	if got, err := clickVerb("", d.rec(t, "ritual-gcloud")); err != nil || got == viewmodel.VerbRitual {
		t.Fatalf("issue record: got=%s err=%v", got, err)
	}

	// Ritual record whose id lacks the ritual- prefix: dispatches as a discussion, never opens a ritual tab.
	write("gcloud", "ritual")
	if got, err := clickVerb("", d.rec(t, "gcloud")); err != nil || got != viewmodel.VerbDiscuss {
		t.Fatalf("unprefixed ritual record: got=%s err=%v", got, err)
	}
	if _, err := d.Click(t.Context(), vault, "2026-10-16", "gcloud"); err != nil {
		t.Fatalf("unprefixed ritual record: err=%v", err)
	}
	if w := h.Writes(); strings.Contains(w, "window run") || !strings.Contains(w, "Let's discuss") {
		t.Fatalf("unprefixed ritual record did not open a discussion:\n%s", w)
	}
	h.ClearCalls()

	// Ritual record: bad date and wrong vault refuse; valid call opens the tab.
	write("ritual-gcloud", "ritual")
	for _, tc := range []struct{ vault, date string }{
		{t.TempDir(), "2026-10-16"},
		{vault, "yesterday"},
	} {
		if _, err := d.Click(t.Context(), tc.vault, tc.date, "ritual-gcloud"); err == nil {
			t.Errorf("%+v: succeeded", tc)
		}
	}
	if h.Writes() != "" {
		t.Fatalf("bad inputs wrote to rex:\n%s", h.Writes())
	}
	if out, err := d.Click(t.Context(), vault, "2026-10-16", "ritual-gcloud"); err != nil || !strings.Contains(out, "gcloud") {
		t.Fatalf("ritual record: out=%q err=%v", out, err)
	}
	if want := "window run w1 ritual gcloud /home/me /bin/worklog ritual --run --date 2026-10-16 gcloud\n"; h.Writes() != want {
		t.Errorf("writes:\n%s\nwant:\n%s", h.Writes(), want)
	}

	// Ritual record with a sentence action fails and opens no tab.
	h.ClearCalls()
	write("ritual-claude", "ritual")
	if _, err := d.Click(t.Context(), vault, "2026-10-16", "ritual-claude"); err == nil || !strings.Contains(err.Error(), "sentence") {
		t.Errorf("sentence ritual: err=%v", err)
	}
	if h.Writes() != "" {
		t.Errorf("sentence ritual wrote to rex:\n%s", h.Writes())
	}
}
