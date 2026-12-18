package automerge

import (
	"context"
	"testing"
)

// TestPaginatedPages reads the concatenated JSON arrays gh api --paginate prints.
func TestPaginatedPages(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: map[string]string{
		"repos/o/r/pulls?state=open&per_page=100": `[{"number":1,"head":{"ref":"a","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]` + "\n" +
			`[{"number":2,"head":{"ref":"b","repo":{"full_name":"fork/r"}},"base":{"ref":"main"},"labels":[{"name":"x"}]},` +
			`{"number":3,"head":{"ref":"c","repo":null},"base":{"ref":"main"}}]`,
	}}
	got, err := NewGitHub(f.run).OpenPRs(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Fork || !got[1].Fork || got[1].Labels[0] != "x" || !got[2].Fork {
		t.Fatalf("got %+v", got)
	}
}

func TestChecks(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: map[string]string{
		"repos/o/r/commits/s/check-runs?per_page=100": `{"check_runs":[{"name":"a","status":"completed","conclusion":"skipped"},{"name":"b","status":"completed","conclusion":"failure"}]}` +
			`{"check_runs":[{"name":"c","status":"queued"}]}`,
		"repos/o/r/commits/s/status": `{"statuses":[{"context":"legacy","state":"pending"},{"context":"ok","state":"success"}]}`,
	}}
	got, err := NewGitHub(f.run).checks(context.Background(), "o/r", "s")
	if err != nil {
		t.Fatal(err)
	}
	want := []Check{{"a", true, "skipped"}, {"b", false, "failure"}, {"c", false, "queued"}, {"legacy", false, "pending"}, {"ok", true, "success"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("check %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestNativeStack(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: map[string]string{"repos/o/r/stacks?per_page=100": `[{"open":true,"pull_requests":[{"number":4},{"number":5}]}]` + `[{"open":true,"pull_requests":[{"number":7},{"number":8},{"number":9}]}]`}}
	g := NewGitHub(f.run)
	for _, tt := range []struct {
		nums []int
		want bool
	}{{[]int{4, 5}, true}, {[]int{7, 8, 9}, true}, {[]int{5, 4}, false}, {[]int{4}, false}, {[]int{4, 5, 6}, false}} {
		if got, err := g.NativeStack(context.Background(), "o/r", tt.nums); err != nil || got != tt.want {
			t.Errorf("NativeStack(%v) = %v, %v, want %v", tt.nums, got, err, tt.want)
		}
	}
}

func TestRed(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		c    Check
		want bool
	}{
		{Check{"a", false, "failure"}, true}, {Check{"a", false, "timed_out"}, true}, {Check{"a", false, "error"}, true},
		{Check{"a", false, "action_required"}, true}, {Check{"a", false, "startup_failure"}, true},
		{Check{"a", false, "pending"}, false}, {Check{"a", false, "queued"}, false}, {Check{"a", false, "in_progress"}, false},
		{Check{"a", false, "cancelled"}, false}, {Check{"a", true, "success"}, false}, {Check{"a", true, "skipped"}, false},
	} {
		if got := tt.c.Red(); got != tt.want {
			t.Errorf("%+v.Red() = %v, want %v", tt.c, got, tt.want)
		}
	}
}

func TestComments(t *testing.T) {
	t.Parallel()
	f := &fakeGH{resp: map[string]string{
		"repos/o/r/pulls/5/comments?per_page=100": `[{"html_url":"u1","user":{"login":"rev","type":"User"},"in_reply_to_id":0},` +
			`{"html_url":"u2","user":{"login":"me","type":"User"},"in_reply_to_id":7},` +
			`{"html_url":"u3","user":{"login":"bot[bot]","type":"Bot"}}]`,
		"repos/o/r/pulls/5/reviews?per_page=100": `[{"html_url":"u4","user":{"login":"rev","type":"User"},"body":"","state":"APPROVED"},` +
			`{"html_url":"u5","user":{"login":"rev","type":"User"},"body":"","state":"CHANGES_REQUESTED"},` +
			`{"html_url":"u6","user":{"login":"rev","type":"User"},"body":"nit","state":"COMMENTED"},` +
			`{"html_url":"u7","user":{"login":"rev","type":"User"},"body":"x","state":"PENDING"}]`,
		"repos/o/r/issues/5/comments?per_page=100": `[{"html_url":"u8","user":{"login":"rev","type":"User"}},{"html_url":"u9","user":{"login":"ci","type":"Bot"}}]`,
	}}
	got, err := NewGitHub(f.run).Comments(context.Background(), "o/r", 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []Comment{{CommentInline, "u1", "rev"}, {CommentReview, "u5", "rev"}, {CommentReview, "u6", "rev"}, {CommentConversation, "u8", "rev"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("comment %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
