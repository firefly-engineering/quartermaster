package tools

import (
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
			if got, err := clickVerb(id, choice, r); err != nil || id != c.ID || got != want {
				t.Errorf("%s: the click does %s of %s (%v), the row offers %s", c.ID, got, id, err, want)
			}
		}
	}
}
