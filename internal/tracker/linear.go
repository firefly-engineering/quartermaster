package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LinearEndpoint is Linear's GraphQL API.
const LinearEndpoint = "https://api.linear.app/graphql"

// Key returns a Linear workspace's personal API key.
type Key = func(ctx context.Context) (string, error)

// OnceKey is a Key that calls read, which prints the key, at most once: the first call's key,
// or its error, answers every later one. Surrounding whitespace is trimmed; an empty key is an
// error.
func OnceKey(read func(ctx context.Context) ([]byte, error)) Key {
	var (
		once sync.Once
		key  string
		err  error
	)
	return func(ctx context.Context) (string, error) {
		once.Do(func() {
			var out []byte
			out, err = read(ctx)
			key = strings.TrimSpace(string(out))
			if err == nil && key == "" {
				err = errors.New("printed no key")
			}
		})
		return key, err
	}
}

// Linear is a Tracker over Linear's GraphQL API, for every workspace it has a key for. A
// Linear ref names its workspace, and Ready's project is a team, `<workspace>/<TEAM>`.
//
// An issue's workflow-state type gives its State: completed is Closed for Completed, canceled
// Closed for NotPlanned, duplicate Closed for Duplicate, and every other type (triage,
// backlog, unstarted, started) Open. Linear records nothing that closed an issue, so ClosedBy
// stays "".
type Linear struct {
	client   *http.Client
	endpoint string
	keys     map[string]Key // by workspace URL key
}

// NewLinear is a Linear that posts to endpoint through client, authenticating to each
// workspace with its key.
func NewLinear(client *http.Client, endpoint string, keys map[string]Key) *Linear {
	return &Linear{client: client, endpoint: endpoint, keys: keys}
}

var _ Tracker = (*Linear)(nil)

// gqlError is one element of a GraphQL reply's errors.
type gqlError struct {
	Message string `json:"message"`
}

// notFound is the start of the message Linear gives a lookup of an entity it has none of.
const notFound = "Entity not found"

// do posts the GraphQL operation named op, with vars, to workspace's API, and decodes the
// reply's data into data. what, a ref or a project, names the call in errors.
func (l *Linear) do(ctx context.Context, workspace, what, op, query string, vars map[string]any, data any) error {
	key, ok := l.keys[workspace]
	if !ok {
		return fmt.Errorf("linear: %s: no [linear.%s] in config", what, workspace)
	}
	k, err := key(ctx)
	if err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}
	body, err := json.Marshal(map[string]any{"operationName": op, "query": query, "variables": vars})
	if err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", k) // a personal API key goes bare, with no Bearer
	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}

	var reply struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	jsonErr := json.Unmarshal(b, &reply)
	if len(reply.Errors) > 0 {
		msgs := make([]string, len(reply.Errors))
		for i, e := range reply.Errors {
			if strings.HasPrefix(e.Message, notFound) {
				return fmt.Errorf("%s is not on Linear: %w", what, ErrNotFound)
			}
			msgs[i] = e.Message
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("linear: %s: HTTP %d: %s", what, resp.StatusCode, strings.Join(msgs, "; "))
		}
		return fmt.Errorf("linear: %s: %s", what, strings.Join(msgs, "; "))
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(b))
		if len(msg) > 200 {
			msg = msg[:200] + "…"
		}
		return fmt.Errorf("linear: %s: HTTP %d: %s", what, resp.StatusCode, msg)
	}
	if jsonErr != nil {
		return fmt.Errorf("linear: %s: %w", what, jsonErr)
	}
	if err := json.Unmarshal(reply.Data, data); err != nil {
		return fmt.Errorf("linear: %s: %w", what, err)
	}
	return nil
}

// identifier refuses a GitHub ref, and gives a Linear one's identifier, as ENG-412.
func identifier(ref Ref) (string, error) {
	if !ref.Linear() {
		return "", fmt.Errorf("linear: %s is not a Linear ref", ref)
	}
	return ref.Team + "-" + strconv.Itoa(ref.N), nil
}

// linearIssue is the fields of an issue every read asks for.
type linearIssue struct {
	Number      float64 `json:"number"` // a Float in Linear's schema
	Title       string  `json:"title"`
	Description string  `json:"description"`
	URL         string  `json:"url"`
	State       struct {
		Type string `json:"type"`
	} `json:"state"`
	Priority int `json:"priority"` // 0 none, 1 urgent to 4 low
	Project  *struct {
		Name string `json:"name"`
	} `json:"project"`
	Labels   labelNodes `json:"labels"`
	Assignee *struct {
		DisplayName string `json:"displayName"`
	} `json:"assignee"` // asked for by Ready only
	Creator *struct {
		DisplayName string `json:"displayName"`
	} `json:"creator"` // asked for by Triage only
	// Parent is the issue's direct parent issue. Asked for by Ready only.
	Parent *struct {
		Number float64 `json:"number"`
		Team   struct {
			Key string `json:"key"`
		} `json:"team"`
	} `json:"parent"`
	// InverseRelations are the relations that name this issue as their related one: a `blocks`
	// relation's issue is a blocker. Asked for by Ready only.
	InverseRelations struct {
		Nodes []struct {
			Type  string `json:"type"`
			Issue struct {
				Number float64 `json:"number"`
				Team   struct {
					Key string `json:"key"`
				} `json:"team"`
				State struct {
					Type string `json:"type"`
				} `json:"state"`
			} `json:"issue"`
		} `json:"nodes"`
	} `json:"inverseRelations"`
	Comments struct {
		Nodes []struct {
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"createdAt"`
			User      *struct {
				DisplayName string `json:"displayName"`
			} `json:"user"`
		} `json:"nodes"`
	} `json:"comments"` // asked for by Triage only
}

// issue is x as ref's Issue, its State left for the caller.
func (x linearIssue) issue(ref Ref) Issue {
	is := Issue{Ref: ref, Title: x.Title, Body: x.Description, URL: x.URL, Priority: x.Priority, StateType: x.State.Type}
	if x.Project != nil {
		is.Project = x.Project.Name
	}
	for _, l := range x.Labels.Nodes {
		is.Labels = append(is.Labels, l.Name)
	}
	return is
}

// withState is is with the State and Reason of Linear's workflow-state type stateType.
func withState(is Issue, stateType string) Issue {
	switch stateType {
	case "completed":
		is.State, is.Reason = Closed, Completed
	case "canceled":
		is.State, is.Reason = Closed, NotPlanned
	case "duplicate":
		is.State, is.Reason = Closed, Duplicate
	default:
		is.State = Open
	}
	return is
}

const issueQuery = `query Issue($id: String!) {
  issue(id: $id) { title description url priority project { name } state { type } labels(first: 100) { nodes { name } } }
}`

// Issue reads ref by its identifier.
func (l *Linear) Issue(ctx context.Context, ref Ref) (Issue, error) {
	id, err := identifier(ref)
	if err != nil {
		return Issue{}, err
	}
	var data struct {
		Issue *linearIssue `json:"issue"`
	}
	if err := l.do(ctx, ref.Workspace, ref.String(), "Issue", issueQuery, map[string]any{"id": id}, &data); err != nil {
		return Issue{}, err
	}
	if data.Issue == nil {
		return Issue{}, fmt.Errorf("%s is not on Linear: %w", ref, ErrNotFound)
	}
	return withState(data.Issue.issue(ref), data.Issue.State.Type), nil
}

const readyQuery = `query Ready($filter: IssueFilter!) {
  issues(first: 250, filter: $filter) {
    nodes { number title description url priority project { name } assignee { displayName } labels(first: 100) { nodes { name } }
      parent { number team { key } }
      inverseRelations(first: 50) { nodes { type issue { number team { key } state { type } } } } }
  }
}`

// readyFilter is the IssueFilter of team's open issues labelled Label that pass filter.
//
// An assignee filter is a NullableUserFilter: Me is the viewer, `isMe: { eq: true }`, and every
// other login a user's displayName, the nickname unique within the workspace that Linear
// mentions a user by. name is a full name, neither unique nor a login, and email is not a login.
// Filter.Linear, a native IssueFilter, joins them through IssueFilter's `and: [IssueFilter!]`:
// `{ and: [ <bosun's conditions>, <native> ] }`, so it can only narrow. Linear rejects a field
// IssueFilter does not have, at query time.
//
// See https://linear.app/developers/filtering and the IssueFilter and NullableUserFilter inputs
// of https://github.com/linear/linear/blob/master/packages/sdk/src/schema.graphql.
func readyFilter(team string, filter Filter) map[string]any {
	f := map[string]any{
		"team":   map[string]any{"key": map[string]any{"eq": team}},
		"labels": map[string]any{"some": map[string]any{"name": map[string]any{"eqIgnoreCase": Label}}},
		"state":  map[string]any{"type": map[string]any{"nin": []string{"completed", "canceled", "duplicate"}}},
	}
	if len(filter.Assignees) > 0 {
		f["assignee"] = assigneeFilter(filter.Assignees)
	}
	if len(filter.Linear) == 0 {
		return f
	}
	// The native filter is a sibling operand of an `and`, never merged into f's keys, so a field
	// both name (team, state) is ANDed with bosun's condition and cannot replace it.
	return map[string]any{"and": []any{f, filter.Linear}}
}

// assigneeFilter is the NullableUserFilter passing any of logins.
func assigneeFilter(logins []string) map[string]any {
	var or []any
	var names []string
	me := false
	for _, login := range logins {
		if login == Me {
			me = true
		} else {
			names = append(names, login)
		}
	}
	if me {
		or = append(or, map[string]any{"isMe": map[string]any{"eq": true}})
	}
	if len(names) > 0 {
		or = append(or, map[string]any{"displayName": map[string]any{"in": names}})
	}
	return map[string]any{"or": or}
}

// Ready lists the open issues of project, a team as `<workspace>/<TEAM>`, labelled Label and
// passing filter (Filter.Assignees and Filter.Linear), up to 250.
// shortcut: issues past the first 250 are not listed; page with the connection's cursor once a
// team keeps more than that ready at once.
func (l *Linear) Ready(ctx context.Context, project string, filter Filter) ([]Issue, error) {
	workspace, team, ok := strings.Cut(project, "/")
	if !ok || workspace == "" || team == "" || strings.Contains(team, "/") {
		return nil, fmt.Errorf("linear: project %q: want a team as <workspace>/<TEAM>", project)
	}
	var data struct {
		Issues struct {
			Nodes []linearIssue `json:"nodes"`
		} `json:"issues"`
	}
	vars := map[string]any{"filter": readyFilter(team, filter)}
	if err := l.do(ctx, workspace, project, "Ready", readyQuery, vars, &data); err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(data.Issues.Nodes))
	for _, x := range data.Issues.Nodes {
		is := x.issue(Ref{Workspace: workspace, Team: team, N: int(x.Number)})
		is.State = Open
		if x.Parent != nil {
			if p := (Ref{Workspace: workspace, Team: x.Parent.Team.Key, N: int(x.Parent.Number)}); p.Valid() {
				is.Parent = p
			}
		}
		for _, r := range x.InverseRelations.Nodes {
			if r.Type != "blocks" {
				continue
			}
			b := Ref{Workspace: workspace, Team: r.Issue.Team.Key, N: int(r.Issue.Number)}
			is.BlockedBy = append(is.BlockedBy, Blocker{Ref: b, State: withState(Issue{}, r.Issue.State.Type).State})
		}
		if x.Assignee != nil {
			is.Assignees = []string{x.Assignee.DisplayName}
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// triageFilter is the IssueFilter of team's open issues that may wait on triage: in a workflow
// state of type TriageType, labelled LabelTriage, or with none of the other state labels (an
// issue with no label at all, `length: 0`, or whose labels are all outside them), or, when
// needsInfo, labelled LabelNeedsInfo. The `labels` of one issue are matched case-sensitively by
// `nin`: Triage filters again with NeedsTriage, which is not.
func triageFilter(team string, needsInfo bool) map[string]any {
	f := map[string]any{
		"team":  map[string]any{"key": map[string]any{"eq": team}},
		"state": map[string]any{"type": map[string]any{"nin": []string{"completed", "canceled", "duplicate"}}},
	}
	if needsInfo {
		f["labels"] = map[string]any{"some": map[string]any{"name": map[string]any{"eqIgnoreCase": LabelNeedsInfo}}}
		return f
	}
	f["or"] = []any{
		map[string]any{"state": map[string]any{"type": map[string]any{"eq": TriageType}}},
		map[string]any{"labels": map[string]any{"some": map[string]any{"name": map[string]any{"eqIgnoreCase": LabelTriage}}}},
		map[string]any{"labels": map[string]any{"length": map[string]any{"eq": 0}}},
		map[string]any{"labels": map[string]any{"every": map[string]any{"name": map[string]any{"nin": []string{
			Label, LabelHuman, LabelWontfix, LabelNeedsInfo}}}}},
	}
	return f
}

const triageQuery = `query Triage($filter: IssueFilter!) {
  issues(first: 250, filter: $filter) {
    nodes { number title description url priority project { name } state { type } labels(first: 100) { nodes { name } } }
  }
}`

const needsInfoQuery = `query NeedsInfo($filter: IssueFilter!) {
  issues(first: 250, filter: $filter) {
    nodes { number title description url priority project { name } state { type } creator { displayName }
      labels(first: 100) { nodes { name } } comments(first: 100) { nodes { body createdAt user { displayName } } } }
  }
}`

// Triage lists the open issues of project, a team as `<workspace>/<TEAM>`, that wait on triage
// (NeedsTriage), up to 250 of each of two queries: the issues in a workflow state of type
// TriageType, labelled LabelTriage or with none of the state labels, then those labelled
// LabelNeedsInfo, kept when their creator replied (ReporterReplied) after the last triage
// comment. Comments are read oldest first, 100 at most.
// shortcut: issues past the first 250 of either query are not seen; page with the cursor once
// a team outgrows that.
func (l *Linear) Triage(ctx context.Context, project string) ([]Issue, error) {
	workspace, team, ok := strings.Cut(project, "/")
	if !ok || workspace == "" || team == "" || strings.Contains(team, "/") {
		return nil, fmt.Errorf("linear: project %q: want a team as <workspace>/<TEAM>", project)
	}
	var issues []Issue
	for _, q := range []struct {
		op, query string
		needsInfo bool
	}{{"Triage", triageQuery, false}, {"NeedsInfo", needsInfoQuery, true}} {
		var data struct {
			Issues struct {
				Nodes []linearIssue `json:"nodes"`
			} `json:"issues"`
		}
		if err := l.do(ctx, workspace, project, q.op, q.query, map[string]any{"filter": triageFilter(team, q.needsInfo)}, &data); err != nil {
			return nil, err
		}
		for _, x := range data.Issues.Nodes {
			is := withState(x.issue(Ref{Workspace: workspace, Team: team, N: int(x.Number)}), x.State.Type)
			if q.needsInfo {
				if x.Creator != nil {
					is.Author = x.Creator.DisplayName
				}
				for _, c := range x.Comments.Nodes {
					cm := Comment{Text: c.Body, At: c.CreatedAt}
					if c.User != nil {
						cm.Author = c.User.DisplayName
					}
					is.Comments = append(is.Comments, cm)
				}
				slices.SortStableFunc(is.Comments, func(a, b Comment) int { return a.At.Compare(b.At) })
			}
			// An issue in a triage state labelled LabelNeedsInfo answers both queries.
			if NeedsTriage(is) && !slices.ContainsFunc(issues, func(o Issue) bool { return o.Ref == is.Ref }) {
				issues = append(issues, is)
			}
		}
	}
	return issues, nil
}

// mutate runs a mutation whose one field, aliased x, returns a payload with success.
func (l *Linear) mutate(ctx context.Context, ref Ref, op, query string, vars map[string]any) error {
	var data struct {
		X struct {
			Success bool `json:"success"`
		} `json:"x"`
	}
	if err := l.do(ctx, ref.Workspace, ref.String(), op, query, vars, &data); err != nil {
		return err
	}
	if !data.X.Success {
		return fmt.Errorf("linear: %s: %s did not succeed", ref, op)
	}
	return nil
}

const commentMutation = `mutation Comment($id: String!, $body: String!) {
  x: commentCreate(input: { issueId: $id, body: $body }) { success }
}`

// Comment creates a comment on ref.
func (l *Linear) Comment(ctx context.Context, ref Ref, body string) error {
	id, err := identifier(ref)
	if err != nil {
		return err
	}
	return l.mutate(ctx, ref, "Comment", commentMutation, map[string]any{"id": id, "body": body})
}

const labelsQuery = `query Labels($team: String!, $name: String!) {
  issueLabels(first: 50, filter: { and: [
    { name: { eqIgnoreCase: $name } }
    { isGroup: { eq: false } }
    { or: [{ team: { key: { eq: $team } } }, { team: { null: true } }] }
  ] }) {
    nodes { id team { key } }
  }
}`

const (
	addLabelMutation = `mutation AddLabel($id: String!, $label: String!) {
  x: issueAddLabel(id: $id, labelId: $label) { success }
}`
	removeLabelMutation = `mutation RemoveLabel($id: String!, $label: String!) {
  x: issueRemoveLabel(id: $id, labelId: $label) { success }
}`
)

// SetLabel adds or removes the label named label, a team's own label before a workspace one
// of the same name. Removing a label the team has none of does nothing.
func (l *Linear) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	id, err := identifier(ref)
	if err != nil {
		return err
	}
	var data struct {
		IssueLabels struct {
			Nodes []struct {
				ID   string `json:"id"`
				Team *struct {
					Key string `json:"key"`
				} `json:"team"`
			} `json:"nodes"`
		} `json:"issueLabels"`
	}
	if err := l.do(ctx, ref.Workspace, ref.String(), "Labels", labelsQuery,
		map[string]any{"team": ref.Team, "name": label}, &data); err != nil {
		return err
	}
	labelID := ""
	for _, n := range data.IssueLabels.Nodes {
		if n.Team != nil && n.Team.Key == ref.Team {
			labelID = n.ID
			break
		}
		if n.Team == nil && labelID == "" {
			labelID = n.ID
		}
	}
	switch {
	case labelID == "" && on:
		return fmt.Errorf("linear: %s: no label %q in team %s", ref, label, ref.Team)
	case labelID == "":
		return nil
	case on:
		return l.mutate(ctx, ref, "AddLabel", addLabelMutation, map[string]any{"id": id, "label": labelID})
	}
	return l.mutate(ctx, ref, "RemoveLabel", removeLabelMutation, map[string]any{"id": id, "label": labelID})
}

const statesQuery = `query States($team: String!) {
  workflowStates(first: 100, filter: { team: { key: { eq: $team } } }) { nodes { id type position } }
}`

const setStateMutation = `mutation SetState($id: String!, $state: String!) {
  x: issueUpdate(id: $id, input: { stateId: $state }) { success }
}`

// SetState moves ref to its team's first workflow state, by position, of the type state and
// reason call for: unstarted to open; completed to close for Completed or for no reason;
// canceled for NotPlanned; duplicate for Duplicate.
func (l *Linear) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	id, err := identifier(ref)
	if err != nil {
		return err
	}
	var want string
	switch {
	case state == Open:
		want = "unstarted"
	case state == Closed && (reason == "" || reason == Completed):
		want = "completed"
	case state == Closed && reason == NotPlanned:
		want = "canceled"
	case state == Closed && reason == Duplicate:
		want = "duplicate"
	case state == Closed:
		return fmt.Errorf("linear: %s: cannot close as %q", ref, reason)
	default:
		return fmt.Errorf("linear: %s: cannot set state %s", ref, state)
	}
	var data struct {
		WorkflowStates struct {
			Nodes []struct {
				ID       string  `json:"id"`
				Type     string  `json:"type"`
				Position float64 `json:"position"`
			} `json:"nodes"`
		} `json:"workflowStates"`
	}
	if err := l.do(ctx, ref.Workspace, ref.String(), "States", statesQuery, map[string]any{"team": ref.Team}, &data); err != nil {
		return err
	}
	stateID, pos := "", 0.0
	for _, n := range data.WorkflowStates.Nodes {
		if n.Type == want && (stateID == "" || n.Position < pos) {
			stateID, pos = n.ID, n.Position
		}
	}
	if stateID == "" {
		return fmt.Errorf("linear: %s: team %s has no %s state", ref, ref.Team, want)
	}
	return l.mutate(ctx, ref, "SetState", setStateMutation, map[string]any{"id": id, "state": stateID})
}
