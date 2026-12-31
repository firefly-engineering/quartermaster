package runlog

import "testing"

// What became of a review: whether the run changed since, and what has no answer.
func TestDevReviewSince(t *testing.T) {
	t.Parallel()
	r := &DevReview{Head: "1", Comments: []DevComment{{Text: "a"}, {Text: "b", Answer: "so"}, {Text: "c"}}}
	for head, changed := range map[string]bool{"1": false, "2": true} {
		if got, want := r.Since(head), (Reviewed{Comments: 3, Changed: changed, Unanswered: 2}); got != want {
			t.Errorf("%s: got %+v, want %+v", head, got, want)
		}
	}
	if open := (*DevReview)(nil).Open(); len(open) != 0 {
		t.Errorf("no review has open comments: %+v", open)
	}
}
