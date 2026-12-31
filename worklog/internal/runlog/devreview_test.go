package runlog

import (
	"slices"
	"testing"
)

// What became of a review: whether the run changed since, and what has no answer.
func TestDevReviewSince(t *testing.T) {
	t.Parallel()
	r := &DevReview{Head: "1", Comments: []DevComment{{Text: "a"}, {Text: "b", Answer: "so"}, {Text: "c"}}}
	for head, changed := range map[string]bool{"1": false, "2": true} {
		if got, want := r.Since(head), (Reviewed{Comments: 3, Changed: changed, Unanswered: 2}); got != want {
			t.Errorf("%s: got %+v, want %+v", head, got, want)
		}
	}
	wantNumbered := []NumberedComment{
		{Number: 1, DevComment: DevComment{Text: "a"}},
		{Number: 3, DevComment: DevComment{Text: "c"}},
	}
	if got := r.OpenNumbered(); !slices.Equal(got, wantNumbered) {
		t.Errorf("OpenNumbered: got %+v, want %+v", got, wantNumbered)
	}
	if open := (*DevReview)(nil).Open(); len(open) != 0 {
		t.Errorf("no review has open comments: %+v", open)
	}
	if open := (*DevReview)(nil).OpenNumbered(); len(open) != 0 {
		t.Errorf("no review has numbered open comments: %+v", open)
	}
}
