package dispatch

import (
	"context"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A triage record is dispatched to the project's session, which bosun's triage pass does, and
// never fresh: it is no work to start in a checkout of its own.
func TestTriageRecordIsDispatchedInASession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set(t, "r-13", func(r *record.Record) { r.Kind = record.KindTriage })
	if _, err := f.d.DispatchItem(context.Background(), date, "r-13", Fresh, ""); err == nil || !strings.Contains(err.Error(), "triage") {
		t.Fatalf("fresh: %v", err)
	}
	res, err := f.d.DispatchItem(context.Background(), date, "r-13", Session, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Item != "r-13" || res.Pane != "w2/p1" {
		t.Errorf("result %+v", res)
	}
	if r := f.rec(t, "r-13"); r.State != note.InProgress || r.Pane != "w2/p1" || r.Kind != record.KindTriage {
		t.Errorf("record %+v", r)
	}
}
