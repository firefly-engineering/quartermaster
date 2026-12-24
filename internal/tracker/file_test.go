package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// File creates a missing label, then the issue with both, and files nothing when an issue
// already carries the marker.
func TestGitHubFile(t *testing.T) {
	t.Parallel()
	const marker = "<!-- m -->"
	is := NewIssue{Title: "t", Body: "intro\n" + marker + "\n\ntext", Labels: []string{LabelTriage, "from agent"}, Marker: marker}
	var posts []string
	have := "[]"
	gh := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case args[1] == "--method":
			posts = append(posts, args[3]+" "+strings.Join(args[4:], " "))
			return []byte(`{"html_url":"u","number":3,"labels":[{"name":"needs-triage"},{"name":"from agent"}]}`), nil
		case strings.HasSuffix(args[1], "/labels/from%20agent"):
			return nil, errors.New("Not Found (HTTP 404)")
		case strings.Contains(args[1], "/labels/"):
			return []byte(`{}`), nil
		}
		return []byte(have), nil
	})
	url, err := gh.File(t.Context(), "o/r", is)
	want := []string{"repos/o/r/labels -f name=from agent -f color=ededed",
		"repos/o/r/issues -f title=t -f body=" + is.Body + " -f labels[]=needs-triage -f labels[]=from agent"}
	if err != nil || url != "u" || !slices.Equal(posts, want) {
		t.Fatalf("url %q, err %v, posts %q", url, err, posts)
	}

	posts = nil
	have = `[{"html_url":"u","number":3,"body":"intro\r\n<!-- m -->\r\n","labels":[{"name":"needs-triage"}]}]`
	url, err = gh.File(t.Context(), "o/r", is)
	if err != nil || url != "u" || !slices.Equal(posts, []string{"repos/o/r/issues/3/labels -f labels[]=from agent"}) {
		t.Fatalf("url %q, err %v, posts %q", url, err, posts)
	}
}

// A failed list returns the error without creating labels or the issue.
func TestGitHubFileListErrorCreatesNothing(t *testing.T) {
	t.Parallel()
	const marker = "<!-- m -->"
	is := NewIssue{Title: "t", Body: "intro\n" + marker + "\n\ntext", Labels: []string{LabelTriage, LabelFromAgent}, Marker: marker}
	var posts []string
	gh := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 1 && args[1] == "--method" {
			posts = append(posts, strings.Join(args, " "))
			return nil, errors.New("should not post")
		}
		return nil, errors.New("HTTP 503")
	})
	url, err := gh.File(t.Context(), "o/r", is)
	if err == nil || url != "" || len(posts) != 0 {
		t.Fatalf("url %q, err %v, posts %q", url, err, posts)
	}
}
