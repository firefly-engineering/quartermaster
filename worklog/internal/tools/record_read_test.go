package tools

import (
	"testing"
)

// record_read sees a closed record, which day_read does not list, by id and by ref; a missing
// record is null, not an error.
func TestRecordRead(t *testing.T) {
	t.Parallel()
	d := recordDeps(t)
	if _, err := d.itemUpsert(t.Context(), ItemUpsertInput{Repo: "acme/web", Ref: str("#9"), Title: "flaky"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.itemTransition(t.Context(), ItemTransitionInput{Item: "web-9", To: "DROPPED", Summary: "not needed"}); err != nil {
		t.Fatal(err)
	}
	day, err := d.dayRead(t.Context(), DayReadInput{})
	if err != nil || len(day.Records) != 0 {
		t.Fatalf("day_read lists the closed record: %+v, %v", day.Records, err)
	}
	for _, in := range []RecordReadInput{{ID: "web-9"}, {Ref: "acme/web#9"}} {
		out, err := d.recordRead(t.Context(), in)
		if err != nil || out.Record == nil || out.Record.ID != "web-9" || out.Record.State != "DROPPED" || out.Record.Closed != fixtureDate {
			t.Errorf("%+v: %+v, %v", in, out, err)
		}
	}
	for _, in := range []RecordReadInput{{ID: "web-10"}, {Ref: "acme/web#10"}} {
		if out, err := d.recordRead(t.Context(), in); err != nil || out.Record != nil {
			t.Errorf("%+v: %+v, %v, want null", in, out, err)
		}
	}
	for _, in := range []RecordReadInput{{}, {ID: "a", Ref: "acme/web#9"}} {
		if _, err := d.recordRead(t.Context(), in); err == nil {
			t.Errorf("%+v: no error", in)
		}
	}
}
