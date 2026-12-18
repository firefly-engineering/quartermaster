package automerge

import (
	"context"
	"slices"
	"strconv"
)

// Red reports whether c has failed, as opposed to being green or not yet finished: a check run
// that completed as failure, timed_out, action_required or startup_failure, or a status context
// in state failure or error. A pending, queued or running check is not red, and neither is a
// cancelled run, which a newer run of the same check usually supersedes. Every check counts, as
// the checks gate reads them.
func (c Check) Red() bool {
	return !c.Green && slices.Contains(redWhy, c.Why)
}

var redWhy = []string{"failure", "error", "timed_out", "action_required", "startup_failure"}

// Checks are the check runs and commit statuses of sha, as the checks gate reads them.
func (g *GitHub) Checks(ctx context.Context, repo, sha string) ([]Check, error) {
	return g.checks(ctx, repo, sha)
}

// Comment kinds: where on a PR the comment was left.
const (
	CommentInline       = "inline"       // a review comment on a line of the diff
	CommentReview       = "review"       // a submitted review with a body, or one that requests changes
	CommentConversation = "conversation" // a comment in the PR's conversation
)

// Comment is something a reviewer said on a PR that may need a change.
type Comment struct {
	Kind string
	URL  string // its permalink: what names it
	By   string // its author's login
}

// Comments lists what reviewers said on PR n that may need a change: the inline review comments
// that start a thread (a reply is the answer to one), the submitted reviews that have a body or
// request changes, and the comments of the conversation. A bot's is left out: its checks speak
// for it. Oldest first within each kind.
func (g *GitHub) Comments(ctx context.Context, repo string, n int) ([]Comment, error) {
	type user struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	base := "repos/" + repo + "/"
	pr := base + "pulls/" + strconv.Itoa(n)
	var out []Comment

	inline, err := list[struct {
		URL       string `json:"html_url"`
		User      user   `json:"user"`
		InReplyTo int64  `json:"in_reply_to_id"`
	}](ctx, g, pr+"/comments?per_page=100")
	if err != nil {
		return nil, err
	}
	for _, c := range inline {
		if c.InReplyTo == 0 && c.User.Type != "Bot" {
			out = append(out, Comment{Kind: CommentInline, URL: c.URL, By: c.User.Login})
		}
	}

	reviews, err := list[struct {
		URL   string `json:"html_url"`
		User  user   `json:"user"`
		Body  string `json:"body"`
		State string `json:"state"`
	}](ctx, g, pr+"/reviews?per_page=100")
	if err != nil {
		return nil, err
	}
	for _, r := range reviews {
		if r.User.Type != "Bot" && r.State != "PENDING" && (r.Body != "" || r.State == "CHANGES_REQUESTED") {
			out = append(out, Comment{Kind: CommentReview, URL: r.URL, By: r.User.Login})
		}
	}

	talk, err := list[struct {
		URL  string `json:"html_url"`
		User user   `json:"user"`
	}](ctx, g, base+"issues/"+strconv.Itoa(n)+"/comments?per_page=100")
	if err != nil {
		return nil, err
	}
	for _, c := range talk {
		if c.User.Type != "Bot" {
			out = append(out, Comment{Kind: CommentConversation, URL: c.URL, By: c.User.Login})
		}
	}
	return out, nil
}
