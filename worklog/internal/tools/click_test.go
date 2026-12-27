package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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
			args, err := viewmodel.Action{Verb: want, ID: c.ID}.Command("/vault", config.Flags{}, viewtest.Day, "")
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

// Click opens a discussion, not a ritual tab, when a record lacks either half of RitualName
// (kind ritual without the ritual- prefix, or another kind with it), even when a ritual of that
// name is configured.
func TestClickRitualByKind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ id, kind string }{
		{"gcloud", "ritual"},
		{"ritual-gcloud", "issue"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			d, h := ritualRexDeps(t, new(bool))
			vault, err := d.vault()
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(vault, "items", tc.id+".md")
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("---\nstate: TODO\nkind: "+tc.kind+"\ntitle: T\n---\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Click(t.Context(), vault, "2026-10-16", tc.id); err != nil {
				t.Fatalf("err=%v", err)
			}
			if w := h.Writes(); strings.Contains(w, "window run") || !strings.Contains(w, "Let's discuss") {
				t.Fatalf("did not open a discussion:\n%s", w)
			}
		})
	}
}
