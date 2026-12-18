package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Runner runs gh with args and returns its standard output. A run that fails returns an error
// whose text names the command and what it wrote, which GitHub passes on behind a `gh: `
// prefix.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// GitHub is a Tracker over the gh CLI.
type GitHub struct {
	run Runner
}

// NewGitHub is a GitHub that runs gh through run. A nil run is a gh that is not available,
// which every call reports.
func NewGitHub(run Runner) *GitHub { return &GitHub{run: run} }

var _ Tracker = (*GitHub)(nil)

// query asks GitHub about one ref, an issue or a PR alike. For an issue it asks what closed
// it, a commit or a PR, which `gh issue view --json` has no field for.
const query = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issueOrPullRequest(number: $number) {
      __typename
      ... on Issue {
        title
        body
        state
        stateReason
        url
        labels(first: 100) { nodes { name } }
        timelineItems(itemTypes: [CLOSED_EVENT], last: 1) {
          nodes { ... on ClosedEvent { closer { __typename ... on Commit { url } ... on PullRequest { url } } } }
        }
      }
      ... on PullRequest { title body state url labels(first: 100) { nodes { name } } }
    }
  }
}`

type labelNodes struct {
	Nodes []struct {
		Name string `json:"name"`
	} `json:"nodes"`
}

// reply is gh's answer to query.
type reply struct {
	Data struct {
		Repository *struct {
			IssueOrPullRequest *struct {
				Typename      string     `json:"__typename"`
				Title         string     `json:"title"`
				Body          string     `json:"body"`
				State         string     `json:"state"`
				StateReason   string     `json:"stateReason"`
				URL           string     `json:"url"`
				Labels        labelNodes `json:"labels"`
				TimelineItems struct {
					Nodes []struct {
						Closer *struct {
							URL string `json:"url"`
						} `json:"closer"`
					} `json:"nodes"`
				} `json:"timelineItems"`
			} `json:"issueOrPullRequest"`
		} `json:"repository"`
	} `json:"data"`
}

// github refuses a Linear ref, which gh cannot name.
func github(ref Ref) error {
	if ref.Linear() {
		return fmt.Errorf("gh: %s is a Linear ref", ref)
	}
	return nil
}

func (g *GitHub) gh(ctx context.Context, args ...string) ([]byte, error) {
	if g.run == nil {
		return nil, errors.New("gh: not available")
	}
	out, err := g.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("gh: %w", err)
	}
	return out, nil
}

// Issue reads ref with one GraphQL call, as an issue or as a PR.
func (g *GitHub) Issue(ctx context.Context, ref Ref) (Issue, error) {
	if err := github(ref); err != nil {
		return Issue{}, err
	}
	owner, name, _ := strings.Cut(ref.Repo, "/")
	out, err := g.gh(ctx, "api", "graphql", "-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name,
		"-F", "number="+strconv.Itoa(ref.N))
	if err != nil {
		return Issue{}, err
	}
	var r reply
	if err := json.Unmarshal(out, &r); err != nil {
		return Issue{}, fmt.Errorf("gh: %s: %w", ref, err)
	}
	if r.Data.Repository == nil || r.Data.Repository.IssueOrPullRequest == nil {
		return Issue{}, fmt.Errorf("%s is not on GitHub: %w", ref, ErrNotFound)
	}
	x := r.Data.Repository.IssueOrPullRequest
	is := Issue{Ref: ref, Title: x.Title, Body: x.Body, URL: x.URL, PullRequest: x.Typename == "PullRequest"}
	for _, l := range x.Labels.Nodes {
		is.Labels = append(is.Labels, l.Name)
	}
	switch {
	case x.Typename != "Issue" && x.Typename != "PullRequest":
		return Issue{}, fmt.Errorf("gh: %s is a %s", ref, x.Typename)
	case x.State == "OPEN":
		is.State = Open
	case x.State == "CLOSED":
		is.State = Closed
	case x.State == "MERGED" && is.PullRequest:
		is.State = Merged
	default:
		return Issue{}, fmt.Errorf("gh: %s is %s %s", ref, x.Typename, x.State)
	}
	if is.State == Closed && !is.PullRequest {
		is.Reason = Reason(strings.ToLower(x.StateReason))
		if n := x.TimelineItems.Nodes; len(n) > 0 && n[len(n)-1].Closer != nil {
			is.ClosedBy = n[len(n)-1].Closer.URL
		}
	}
	return is, nil
}

// listed is one element of `gh issue list --json`.
type listed struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// Ready runs `gh issue list` for project's open issues labelled Label, up to 200.
// shortcut: issues past the first 200 are not listed; page with `gh api` once a project keeps
// more than that ready at once.
func (g *GitHub) Ready(ctx context.Context, project string) ([]Issue, error) {
	out, err := g.gh(ctx, "issue", "list", "-R", project, "--label", Label, "--state", "open",
		"--limit", "200", "--json", "number,title,body,url,labels")
	if err != nil {
		return nil, err
	}
	var ls []listed
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("gh: %s: %w", project, err)
	}
	issues := make([]Issue, 0, len(ls))
	for _, l := range ls {
		is := Issue{Ref: Ref{Repo: project, N: l.Number}, Title: l.Title, Body: l.Body, URL: l.URL, State: Open}
		for _, lb := range l.Labels {
			is.Labels = append(is.Labels, lb.Name)
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// Comment runs `gh issue comment`.
func (g *GitHub) Comment(ctx context.Context, ref Ref, body string) error {
	if err := github(ref); err != nil {
		return err
	}
	_, err := g.gh(ctx, "issue", "comment", strconv.Itoa(ref.N), "-R", ref.Repo, "--body", body)
	return err
}

// SetLabel runs `gh issue edit` with --add-label or --remove-label.
func (g *GitHub) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	if err := github(ref); err != nil {
		return err
	}
	flag := "--remove-label"
	if on {
		flag = "--add-label"
	}
	_, err := g.gh(ctx, "issue", "edit", strconv.Itoa(ref.N), "-R", ref.Repo, flag, label)
	return err
}

// SetState runs `gh issue reopen`, or `gh issue close` with --reason.
func (g *GitHub) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	if err := github(ref); err != nil {
		return err
	}
	n := strconv.Itoa(ref.N)
	switch state {
	case Open:
		_, err := g.gh(ctx, "issue", "reopen", n, "-R", ref.Repo)
		return err
	case Closed:
		args := []string{"issue", "close", n, "-R", ref.Repo}
		switch reason {
		case "":
		case Completed:
			args = append(args, "--reason", "completed")
		case NotPlanned:
			args = append(args, "--reason", "not planned")
		case Duplicate:
			args = append(args, "--reason", "duplicate")
		default:
			return fmt.Errorf("gh: %s: cannot close as %q", ref, reason)
		}
		_, err := g.gh(ctx, args...)
		return err
	}
	return fmt.Errorf("gh: %s: cannot set state %s", ref, state)
}
