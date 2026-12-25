package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ReopenReader tells when an issue was reopened: GitHub and Linear implement it.
type ReopenReader interface {
	// ReopenedAt is when the open issue ref was last reopened, zero for one that never was, or
	// that is closed now.
	ReopenedAt(ctx context.Context, ref Ref) (time.Time, error)
}

var (
	_ ReopenReader = (*GitHub)(nil)
	_ ReopenReader = (*Linear)(nil)
)

const reopenedQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      state
      timelineItems(itemTypes: [REOPENED_EVENT], last: 1) { nodes { ... on ReopenedEvent { createdAt } } }
    }
  }
}`

// ReopenedAt reads the issue's last reopened event, one GraphQL call.
func (g *GitHub) ReopenedAt(ctx context.Context, ref Ref) (time.Time, error) {
	if err := github(ref); err != nil {
		return time.Time{}, err
	}
	owner, name, _ := strings.Cut(ref.Repo, "/")
	out, err := g.gh(ctx, "api", "graphql", "-f", "query="+reopenedQuery, "-f", "owner="+owner, "-f", "name="+name,
		"-F", "number="+strconv.Itoa(ref.N))
	if err != nil {
		return time.Time{}, err
	}
	var r struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					State         string `json:"state"`
					TimelineItems struct {
						Nodes []struct {
							CreatedAt time.Time `json:"createdAt"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return time.Time{}, fmt.Errorf("gh: %s: %w", ref, err)
	}
	if r.Data.Repository == nil || r.Data.Repository.Issue == nil {
		return time.Time{}, fmt.Errorf("%s is not on GitHub: %w", ref, ErrNotFound)
	}
	is := r.Data.Repository.Issue
	if n := is.TimelineItems.Nodes; strings.EqualFold(is.State, "OPEN") && len(n) > 0 {
		return n[len(n)-1].CreatedAt, nil
	}
	return time.Time{}, nil
}

const historyQuery = `query History($id: String!) {
  issue(id: $id) { state { type } history(first: 100) { nodes { createdAt fromState { type } toState { type } } } }
}`

// ReopenedAt is the latest move of the issue, in its history, from a closed workflow state to an
// open one.
// shortcut: only 100 entries of the history are read; page with its cursor if an issue with a
// longer one is not seen as reopened.
func (l *Linear) ReopenedAt(ctx context.Context, ref Ref) (time.Time, error) {
	id, err := identifier(ref)
	if err != nil {
		return time.Time{}, err
	}
	type state struct {
		Type string `json:"type"`
	}
	var data struct {
		Issue *struct {
			State   state `json:"state"`
			History struct {
				Nodes []struct {
					CreatedAt time.Time `json:"createdAt"`
					FromState *state    `json:"fromState"`
					ToState   *state    `json:"toState"`
				} `json:"nodes"`
			} `json:"history"`
		} `json:"issue"`
	}
	if err := l.do(ctx, ref.Workspace, ref.String(), "History", historyQuery, map[string]any{"id": id}, &data); err != nil {
		return time.Time{}, err
	}
	if data.Issue == nil {
		return time.Time{}, fmt.Errorf("%s is not on Linear: %w", ref, ErrNotFound)
	}
	closed := func(s state) bool { return withState(Issue{}, s.Type).State == Closed }
	var at time.Time
	if closed(data.Issue.State) {
		return at, nil
	}
	for _, n := range data.Issue.History.Nodes {
		if n.FromState != nil && n.ToState != nil && closed(*n.FromState) && !closed(*n.ToState) && n.CreatedAt.After(at) {
			at = n.CreatedAt
		}
	}
	return at, nil
}
