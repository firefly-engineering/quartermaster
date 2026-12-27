package dashboard

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func TestAddToPageLeavesWhatItCannotPlace(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"mine\n", "", "views: []\n"} {
		if got := AddToPage([]byte(src)); string(got) != src {
			t.Errorf("page %q became %q", src, got)
		}
	}
	// A developer's page without the pulse keeps its order, the section before *Next*.
	got := string(AddToPage([]byte("# Mine\n\n## Next\n\nx\n")))
	want := "# Mine\n\n## Waiting on you\n\n![[Work items.base#Waiting on you]]\n\n## Next\n\nx\n"
	if got != want {
		t.Errorf("page = %q", got)
	}
}

// Each view of a day reads its own date key, against the embedding note's, and no event.
func TestDayViewsFilterOnTheNotesDate(t *testing.T) {
	t.Parallel()
	keys := map[string]string{viewmodel.SectionLanded: "closed", viewmodel.SectionOpened: "created", viewmodel.SectionMoving: "changed"}
	for _, v := range dayViews() {
		for _, want := range []string{"this.date.isEmpty() == false", keys[v.Name] + " == this.date", `kind != "event"`} {
			if !slices.Contains(v.Filters.And, want) {
				t.Errorf("%s lacks %s: %v", v.Name, want, v.Filters.And)
			}
		}
		if !slices.Contains(v.Order, formulaDayPR) || !slices.Contains(v.Order, formulaDayItem) {
			t.Errorf("%s columns: %v", v.Name, v.Order)
		}
	}
}
