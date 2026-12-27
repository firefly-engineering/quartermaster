package send

import (
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel/viewtest"
)

// What a dashboard's row says a click does is what the send then does.
func TestActionIsWhatTheRowOffers(t *testing.T) {
	t.Parallel()
	for _, c := range viewtest.Cases {
		if len(c.Actions) == 0 {
			continue
		}
		src, err := c.Source()
		if err != nil {
			t.Fatal(err)
		}
		r, err := record.Parse(c.ID, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		a, err := Sender{}.action(r)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		got := viewmodel.VerbSend
		switch {
		case a.review:
			got = viewmodel.VerbReview
		case a.discuss:
			got = viewmodel.VerbDiscuss
		}
		switch want := c.Actions[0]; want {
		case viewmodel.VerbSend, viewmodel.VerbReview, viewmodel.VerbDiscuss:
			if got != want {
				t.Errorf("%s: the send does %s, the row offers %s", c.ID, got, want)
			}
		}
	}
}
