package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestIssuesSplitsALargeRepo(t *testing.T) {
	t.Parallel()
	var sizes []int
	g := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
		sizes = append(sizes, strings.Count(strings.Join(args, " "), "issueOrPullRequest("))
		return []byte(`{"data":{"repository":{}}}`), nil
	})
	var refs []Ref
	for n := range batchSize + 1 {
		refs = append(refs, Ref{Repo: "o/r", N: n + 1})
	}
	g.Issues(t.Context(), refs)
	if fmt.Sprint(sizes) != fmt.Sprint([]int{batchSize, 1}) {
		t.Errorf("query sizes %v", sizes)
	}
}

// A number GitHub does not know fails its whole query, so the repo's refs are read one by one.
func TestIssuesOneUnknownNumber(t *testing.T) {
	t.Parallel()
	g := NewGitHub(func(_ context.Context, args ...string) ([]byte, error) {
		switch args[1] {
		case "graphql":
			return nil, errors.New("Could not resolve to an issue or pull request with the number of 2.")
		case "repos/o/r/issues/1":
			return []byte(`{"state":"closed","pull_request":{"merged_at":"2026-12-01T00:00:00Z"}}`), nil
		}
		return nil, errors.New("Not Found (HTTP 404)")
	})
	one, two := Ref{Repo: "o/r", N: 1}, Ref{Repo: "o/r", N: 2}
	issues, errs := g.Issues(t.Context(), []Ref{one, two})
	if issues[one].State != Merged || errs[one] != nil || !errors.Is(errs[two], ErrNotFound) {
		t.Errorf("issues %+v, errs %v", issues, errs)
	}
}

// A search GitHub gave up on may lack a change, so it fails and no watermark moves.
func TestSearchesRefuseIncompleteResults(t *testing.T) {
	t.Parallel()
	g := NewGitHub(func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"total_count":0,"incomplete_results":true,"items":[]}`), nil
	})
	if _, err := g.UpdatedInOwner(t.Context(), "o", time.Now()); err == nil {
		t.Error("changes: no error")
	}
	if _, err := g.TriageCandidatesInOwner(t.Context(), "o", time.Time{}); err == nil {
		t.Error("candidates: no error")
	}
}

func TestTooManyCandidatesIsTruncated(t *testing.T) {
	t.Parallel()
	g := NewGitHub(func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"total_count":1000,"items":[]}`), nil
	})
	if _, err := g.TriageCandidatesInOwner(t.Context(), "o", time.Time{}); !errors.Is(err, ErrTruncated) {
		t.Errorf("err = %v", err)
	}
}
