package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// request is one GraphQL request the fake Linear received.
type request struct {
	Auth          string
	OperationName string         `json:"operationName"`
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables"`
}

// fakeLinear answers each GraphQL operation, by name, with its reply, and keeps every request.
type fakeLinear struct {
	t       *testing.T
	replies map[string]string // operation name to response body
	status  int               // the HTTP status of every reply; 0 is 200

	mu   sync.Mutex
	reqs []request
}

func (f *fakeLinear) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		f.t.Errorf("%s with Content-Type %q", r.Method, r.Header.Get("Content-Type"))
	}
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("request body: %v", err)
	}
	req.Auth = r.Header.Get("Authorization")
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	reply, ok := f.replies[req.OperationName]
	if !ok {
		f.t.Errorf("unexpected operation %q", req.OperationName)
	}
	_, _ = w.Write([]byte(reply))
}

func (f *fakeLinear) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fakeLinear) ops() []string {
	var ops []string
	for _, r := range f.requests() {
		ops = append(ops, r.OperationName)
	}
	return ops
}

// newLinear is a Linear tracker over a fake answering replies, with the key "lin_api_k" for
// workspace acme.
func newLinear(t *testing.T, replies map[string]string) (*Linear, *fakeLinear) {
	t.Helper()
	return linearStatus(t, 0, replies)
}

// linearStatus is newLinear with every reply's HTTP status status.
func linearStatus(t *testing.T, status int, replies map[string]string) (*Linear, *fakeLinear) {
	t.Helper()
	f := &fakeLinear{t: t, replies: replies, status: status}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	keys := map[string]Key{"acme": func(context.Context) (string, error) { return "lin_api_k", nil }}
	return NewLinear(srv.Client(), srv.URL, keys), f
}

var eng412 = Ref{Workspace: "acme", Team: "ENG", N: 412}

func issueReply(stateType string) string {
	return `{"data":{"issue":{"title":"T","description":"B",` +
		`"url":"https://linear.app/acme/issue/ENG-412/t","state":{"type":"` + stateType + `"},` +
		`"labels":{"nodes":[{"name":"ready-for-agent"},{"name":"bug"}]}}}}`
}

func TestLinearIssue(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		stateType string
		state     State
		reason    Reason
	}{
		{"triage", Open, ""},
		{"backlog", Open, ""},
		{"unstarted", Open, ""},
		{"started", Open, ""},
		{"completed", Closed, Completed},
		{"canceled", Closed, NotPlanned},
		{"duplicate", Closed, Duplicate},
		{"a type Linear adds later", Open, ""},
	} {
		t.Run(c.stateType, func(t *testing.T) {
			t.Parallel()
			l, f := newLinear(t, map[string]string{"Issue": issueReply(c.stateType)})
			got, err := l.Issue(t.Context(), eng412)
			if err != nil {
				t.Fatal(err)
			}
			want := Issue{Ref: eng412, Title: "T", Body: "B", URL: "https://linear.app/acme/issue/ENG-412/t",
				State: c.state, Reason: c.reason, Labels: []string{Label, "bug"}}
			if !equal(got, want) {
				t.Errorf("got %+v\nwant %+v", got, want)
			}
			reqs := f.requests()
			if len(reqs) != 1 || reqs[0].Variables["id"] != "ENG-412" {
				t.Fatalf("requests %+v", reqs)
			}
			if reqs[0].Auth != "lin_api_k" {
				t.Errorf("Authorization %q, want the bare key", reqs[0].Auth)
			}
		})
	}
}

func TestLinearIssueErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	l, _ := newLinear(t, map[string]string{"Issue": `{"data":null,"errors":[{"message":"Entity not found: Issue",` +
		`"extensions":{"code":"INPUT_ERROR"}}]}`})
	if _, err := l.Issue(ctx, eng412); !errors.Is(err, ErrNotFound) || err.Error() != "acme/ENG-412 is not on Linear: not found" {
		t.Errorf("missing: %v", err)
	}
	l, _ = newLinear(t, map[string]string{"Issue": `{"data":{"issue":null}}`})
	if _, err := l.Issue(ctx, eng412); !errors.Is(err, ErrNotFound) {
		t.Errorf("null issue: %v", err)
	}
	l, _ = newLinear(t, map[string]string{"Issue": `{"errors":[{"message":"boom"},{"message":"bang"}]}`})
	if _, err := l.Issue(ctx, eng412); err == nil || err.Error() != "linear: acme/ENG-412: boom; bang" {
		t.Errorf("GraphQL errors: %v", err)
	}
	l, _ = newLinear(t, map[string]string{"Issue": "not json"})
	if _, err := l.Issue(ctx, eng412); err == nil || !strings.HasPrefix(err.Error(), "linear: acme/ENG-412: ") {
		t.Errorf("garbled: %v", err)
	}
	if _, err := l.Issue(ctx, Ref{Repo: "o/r", N: 7}); err == nil || err.Error() != "linear: o/r#7 is not a Linear ref" {
		t.Errorf("GitHub ref: %v", err)
	}
	if _, err := l.Issue(ctx, Ref{Workspace: "other", Team: "ENG", N: 1}); err == nil ||
		err.Error() != "linear: other/ENG-1: no [linear.other] in config" {
		t.Errorf("unknown workspace: %v", err)
	}
}

func TestLinearHTTPErrors(t *testing.T) {
	t.Parallel()
	l, _ := linearStatus(t, http.StatusUnauthorized, map[string]string{"Issue": "Authentication required, not authenticated\n"})
	_, err := l.Issue(t.Context(), eng412)
	if err == nil || err.Error() != "linear: acme/ENG-412: HTTP 401: Authentication required, not authenticated" {
		t.Errorf("401: %v", err)
	}

	// Linear answers a bad query with a 400 that still carries GraphQL errors.
	l, _ = linearStatus(t, http.StatusBadRequest, map[string]string{"Issue": `{"errors":[{"message":"Cannot query field \"x\""}]}`})
	_, err = l.Issue(t.Context(), eng412)
	if err == nil || err.Error() != `linear: acme/ENG-412: HTTP 400: Cannot query field "x"` {
		t.Errorf("400: %v", err)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	keys := map[string]Key{"acme": func(context.Context) (string, error) { return "k", nil }}
	if _, err := NewLinear(http.DefaultClient, srv.URL, keys).Issue(t.Context(), eng412); err == nil ||
		!strings.HasPrefix(err.Error(), "linear: acme/ENG-412: ") {
		t.Errorf("unreachable: %v", err)
	}
}

func TestLinearKeyFails(t *testing.T) {
	t.Parallel()
	keys := map[string]Key{"acme": func(context.Context) (string, error) { return "", errors.New("op: not signed in") }}
	l := NewLinear(http.DefaultClient, "http://127.0.0.1:0", keys)
	if _, err := l.Issue(t.Context(), eng412); err == nil || err.Error() != "linear: acme/ENG-412: op: not signed in" {
		t.Errorf("key: %v", err)
	}
}

func TestLinearReady(t *testing.T) {
	t.Parallel()
	l, f := newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[` +
		`{"number":3,"title":"A","description":"a","url":"https://linear.app/acme/issue/ENG-3/a","labels":{"nodes":[{"name":"ready-for-agent"}]},` +
		`"assignee":{"displayName":"ann"}},` +
		`{"number":5,"title":"B","description":null,"url":"https://linear.app/acme/issue/ENG-5/b","labels":{"nodes":[]},"assignee":null}]}}}`})
	got, err := l.Ready(t.Context(), "acme/ENG", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Issue{
		{Ref: Ref{Workspace: "acme", Team: "ENG", N: 3}, Title: "A", Body: "a", URL: "https://linear.app/acme/issue/ENG-3/a",
			State: Open, Labels: []string{Label}, Assignees: []string{"ann"}},
		{Ref: Ref{Workspace: "acme", Team: "ENG", N: 5}, Title: "B", URL: "https://linear.app/acme/issue/ENG-5/b", State: Open},
	}
	if !slices.EqualFunc(got, want, equal) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	wantFilter := map[string]any{
		"team":   map[string]any{"key": map[string]any{"eq": "ENG"}},
		"labels": map[string]any{"some": map[string]any{"name": map[string]any{"eqIgnoreCase": Label}}},
		"state":  map[string]any{"type": map[string]any{"nin": []any{"completed", "canceled", "duplicate"}}},
	}
	if v := f.requests()[0].Variables; !reflect.DeepEqual(v, map[string]any{"filter": wantFilter}) {
		t.Errorf("variables %v", v)
	}
	for _, project := range []string{"ENG", "acme/", "/ENG", "o/r/x"} {
		if _, err := l.Ready(t.Context(), project, Filter{}); err == nil || !strings.Contains(err.Error(), "<workspace>/<TEAM>") {
			t.Errorf("project %q: %v", project, err)
		}
	}
	if len(f.requests()) != 1 {
		t.Errorf("requests %v", f.ops())
	}
}

// TestLinearReadyPriorityProject: Ready and Issue carry an issue's priority and Linear project,
// which bosun orders by and resolves a repo from.
func TestLinearReadyPriorityProject(t *testing.T) {
	t.Parallel()
	l, f := newLinear(t, map[string]string{
		"Ready": `{"data":{"issues":{"nodes":[` +
			`{"number":3,"title":"A","description":"","url":"u3","priority":2,"project":{"name":"Checkout"},"labels":{"nodes":[]},"assignee":null},` +
			`{"number":5,"title":"B","description":"","url":"u5","priority":0,"project":null,"labels":{"nodes":[]},"assignee":null}]}}}`,
		"Issue": `{"data":{"issue":{"title":"T","description":"B","url":"u","priority":1,"project":{"name":"Billing"},"state":{"type":"started"},"labels":{"nodes":[]}}}}`,
	})
	got, err := l.Ready(t.Context(), "acme/ENG", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Priority != 2 || got[0].Project != "Checkout" || got[1].Priority != 0 || got[1].Project != "" {
		t.Errorf("Ready: %+v", got)
	}
	is, err := l.Issue(t.Context(), eng412)
	if err != nil || is.Priority != 1 || is.Project != "Billing" {
		t.Errorf("Issue: %+v, %v", is, err)
	}
	for _, r := range f.requests() {
		if !strings.Contains(r.Query, "priority") || !strings.Contains(r.Query, "project { name }") {
			t.Errorf("%s does not ask for priority and project: %s", r.OperationName, r.Query)
		}
	}
}

func TestLinearReadyAssignee(t *testing.T) {
	t.Parallel()
	isMe := map[string]any{"isMe": map[string]any{"eq": true}}
	for _, c := range []struct {
		name      string
		assignees []string
		want      any // the filter's assignee
	}{
		{"me is the viewer", []string{Me}, map[string]any{"or": []any{isMe}}},
		{"logins match the display name", []string{"ann", "bob"},
			map[string]any{"or": []any{map[string]any{"displayName": map[string]any{"in": []any{"ann", "bob"}}}}}},
		{"me and a login", []string{"ann", Me},
			map[string]any{"or": []any{isMe, map[string]any{"displayName": map[string]any{"in": []any{"ann"}}}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l, f := newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[]}}}`})
			if _, err := l.Ready(t.Context(), "acme/ENG", Filter{Assignees: c.assignees}); err != nil {
				t.Fatal(err)
			}
			filter, _ := f.requests()[0].Variables["filter"].(map[string]any)
			if got := filter["assignee"]; !reflect.DeepEqual(got, c.want) {
				t.Errorf("assignee %v, want %v", got, c.want)
			}
			if filter["team"] == nil || filter["labels"] == nil || filter["state"] == nil {
				t.Errorf("filter %v", filter)
			}
		})
	}
}

const (
	labelsReply = `{"data":{"issueLabels":{"nodes":[{"id":"lw","team":null},{"id":"lt","team":{"key":"ENG"}}]}}}`
	statesReply = `{"data":{"workflowStates":{"nodes":[` +
		`{"id":"done2","type":"completed","position":5},{"id":"done","type":"completed","position":4},` +
		`{"id":"todo","type":"unstarted","position":1},{"id":"nope","type":"canceled","position":6},` +
		`{"id":"dup","type":"duplicate","position":7}]}}}`
	okReply = `{"data":{"x":{"success":true}}}`
)

func TestLinearWrites(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		do   func(Tracker) error
		ops  []string
		vars map[string]any // the last request's variables
	}{
		{"comment", func(tr Tracker) error { return tr.Comment(t.Context(), eng412, "hi") },
			[]string{"Comment"}, map[string]any{"id": "ENG-412", "body": "hi"}},
		{"label on, the team's over the workspace's", func(tr Tracker) error { return tr.SetLabel(t.Context(), eng412, Label, true) },
			[]string{"Labels", "AddLabel"}, map[string]any{"id": "ENG-412", "label": "lt"}},
		{"label off", func(tr Tracker) error { return tr.SetLabel(t.Context(), eng412, Label, false) },
			[]string{"Labels", "RemoveLabel"}, map[string]any{"id": "ENG-412", "label": "lt"}},
		{"reopen to the first unstarted state", func(tr Tracker) error { return tr.SetState(t.Context(), eng412, Open, "") },
			[]string{"States", "SetState"}, map[string]any{"id": "ENG-412", "state": "todo"}},
		{"close", func(tr Tracker) error { return tr.SetState(t.Context(), eng412, Closed, "") },
			[]string{"States", "SetState"}, map[string]any{"id": "ENG-412", "state": "done"}},
		{"close completed, the first by position", func(tr Tracker) error { return tr.SetState(t.Context(), eng412, Closed, Completed) },
			[]string{"States", "SetState"}, map[string]any{"id": "ENG-412", "state": "done"}},
		{"close not planned", func(tr Tracker) error { return tr.SetState(t.Context(), eng412, Closed, NotPlanned) },
			[]string{"States", "SetState"}, map[string]any{"id": "ENG-412", "state": "nope"}},
		{"close duplicate", func(tr Tracker) error { return tr.SetState(t.Context(), eng412, Closed, Duplicate) },
			[]string{"States", "SetState"}, map[string]any{"id": "ENG-412", "state": "dup"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l, f := newLinear(t, map[string]string{"Comment": okReply, "Labels": labelsReply, "AddLabel": okReply, "RemoveLabel": okReply,
				"States": statesReply, "SetState": okReply})
			if err := c.do(l); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.ops(), c.ops) {
				t.Errorf("operations %q, want %q", f.ops(), c.ops)
			}
			reqs := f.requests()
			if got := reqs[len(reqs)-1].Variables; !maps.Equal(got, c.vars) {
				t.Errorf("variables %v, want %v", got, c.vars)
			}
		})
	}
	t.Run("label lookup is by name within the team", func(t *testing.T) {
		t.Parallel()
		l, f := newLinear(t, map[string]string{"Labels": labelsReply, "AddLabel": okReply})
		if err := l.SetLabel(t.Context(), eng412, "bug", true); err != nil {
			t.Fatal(err)
		}
		if v := f.requests()[0].Variables; v["team"] != "ENG" || v["name"] != "bug" {
			t.Errorf("variables %v", v)
		}
	})
}

func TestLinearWriteErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	l, f := newLinear(t, map[string]string{"Labels": `{"data":{"issueLabels":{"nodes":[]}}}`})
	if err := l.SetLabel(ctx, eng412, "nope", true); err == nil || err.Error() != `linear: acme/ENG-412: no label "nope" in team ENG` {
		t.Errorf("add a missing label: %v", err)
	}
	if err := l.SetLabel(ctx, eng412, "nope", false); err != nil {
		t.Errorf("remove a missing label: %v", err)
	}
	if !slices.Equal(f.ops(), []string{"Labels", "Labels"}) {
		t.Errorf("operations %q", f.ops())
	}

	l, _ = newLinear(t, map[string]string{"States": `{"data":{"workflowStates":{"nodes":[{"id":"todo","type":"unstarted","position":1}]}}}`})
	if err := l.SetState(ctx, eng412, Closed, NotPlanned); err == nil ||
		err.Error() != "linear: acme/ENG-412: team ENG has no canceled state" {
		t.Errorf("no such state: %v", err)
	}

	l, f = newLinear(t, nil)
	for _, err := range []error{
		l.SetState(ctx, eng412, Merged, ""),
		l.SetState(ctx, eng412, Closed, "wontfix"),
		l.Comment(ctx, Ref{Repo: "o/r", N: 7}, "x"),
		l.SetLabel(ctx, Ref{Repo: "o/r", N: 7}, "x", true),
		l.SetState(ctx, Ref{Repo: "o/r", N: 7}, Open, ""),
	} {
		if err == nil {
			t.Error("accepted")
		}
	}
	if len(f.requests()) != 0 {
		t.Errorf("sent %q", f.ops())
	}

	l, _ = newLinear(t, map[string]string{"Comment": `{"data":{"x":{"success":false}}}`})
	if err := l.Comment(ctx, eng412, "x"); err == nil || err.Error() != "linear: acme/ENG-412: Comment did not succeed" {
		t.Errorf("unsuccessful: %v", err)
	}
	l, _ = newLinear(t, map[string]string{"Comment": `{"errors":[{"message":"boom"}]}`})
	if err := l.Comment(ctx, eng412, "x"); err == nil || err.Error() != "linear: acme/ENG-412: boom" {
		t.Errorf("failing: %v", err)
	}
}

func TestOnceKey(t *testing.T) {
	t.Parallel()
	runs := 0
	key := OnceKey(func(context.Context) ([]byte, error) {
		runs++
		return []byte("lin_api_k\n"), nil
	})
	for range 3 {
		if k, err := key(t.Context()); k != "lin_api_k" || err != nil {
			t.Errorf("key %q, %v", k, err)
		}
	}
	if runs != 1 {
		t.Errorf("ran %d times", runs)
	}

	runs = 0
	key = OnceKey(func(context.Context) ([]byte, error) {
		runs++
		return nil, errors.New("boom")
	})
	for range 2 {
		if _, err := key(t.Context()); err == nil || err.Error() != "boom" {
			t.Errorf("err %v", err)
		}
	}
	if runs != 1 {
		t.Errorf("a failing key ran %d times", runs)
	}

	if _, err := OnceKey(func(context.Context) ([]byte, error) { return []byte(" \n"), nil })(t.Context()); err == nil ||
		err.Error() != "printed no key" {
		t.Errorf("empty key: %v", err)
	}
}

func TestLinearReadyNative(t *testing.T) {
	t.Parallel()
	native := map[string]any{"priority": map[string]any{"lte": float64(2)}, "project": map[string]any{"name": map[string]any{"eq": "Q4"}}}
	l, f := newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[]}}}`})
	if _, err := l.Ready(t.Context(), "acme/ENG", Filter{Assignees: []string{Me}, Linear: native, GitHub: "label:ignored"}); err != nil {
		t.Fatal(err)
	}
	want := `{"filter":{"and":[{` +
		`"assignee":{"or":[{"isMe":{"eq":true}}]},` +
		`"labels":{"some":{"name":{"eqIgnoreCase":"ready-for-agent"}}},` +
		`"state":{"type":{"nin":["completed","canceled","duplicate"]}},` +
		`"team":{"key":{"eq":"ENG"}}},` +
		`{"priority":{"lte":2},"project":{"name":{"eq":"Q4"}}}]}}`
	got, err := json.Marshal(f.requests()[0].Variables)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("variables\n got %s\nwant %s", got, want)
	}
	// An empty native filter adds no `and`.
	l, f = newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[]}}}`})
	if _, err := l.Ready(t.Context(), "acme/ENG", Filter{Linear: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if filter, _ := f.requests()[0].Variables["filter"].(map[string]any); filter["and"] != nil || filter["team"] == nil {
		t.Errorf("filter %v", filter)
	}
}

// TestLinearReadyBlockedBy: an inverse `blocks` relation names a blocker, open unless its
// workflow state is completed or canceled; any other relation type is no blocker.
func TestLinearReadyBlockedBy(t *testing.T) {
	t.Parallel()
	l, f := newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[` +
		`{"number":3,"title":"A","url":"https://linear.app/acme/issue/ENG-3/a","labels":{"nodes":[]},"inverseRelations":{"nodes":[` +
		`{"type":"blocks","issue":{"number":1,"team":{"key":"ENG"},"state":{"type":"started"}}},` +
		`{"type":"blocks","issue":{"number":2,"team":{"key":"OPS"},"state":{"type":"completed"}}},` +
		`{"type":"blocks","issue":{"number":4,"team":{"key":"ENG"},"state":{"type":"canceled"}}},` +
		`{"type":"related","issue":{"number":9,"team":{"key":"ENG"},"state":{"type":"started"}}}]}},` +
		`{"number":5,"title":"B","url":"https://linear.app/acme/issue/ENG-5/b","labels":{"nodes":[]},"inverseRelations":{"nodes":[]}}]}}}`})
	got, err := l.Ready(t.Context(), "acme/ENG", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	ref := func(team string, n int) Ref { return Ref{Workspace: "acme", Team: team, N: n} }
	want := []Blocker{{ref("ENG", 1), Open}, {ref("OPS", 2), Closed}, {ref("ENG", 4), Closed}}
	if len(got) != 2 || !slices.Equal(got[0].BlockedBy, want) || !got[0].Blocked() || got[1].Blocked() {
		t.Errorf("got %+v, want ENG-3 blocked by %+v and ENG-5 free", got, want)
	}
	if q := f.requests()[0].Query; !strings.Contains(q, "inverseRelations") {
		t.Errorf("query %q does not ask for inverseRelations", q)
	}
}

// TestLinearReadyParent: Ready reads each issue's direct parent issue (same-team or cross-team)
// from the existing GraphQL query; an issue with no parent leaves Parent zero.
func TestLinearReadyParent(t *testing.T) {
	t.Parallel()
	l, f := newLinear(t, map[string]string{"Ready": `{"data":{"issues":{"nodes":[` +
		`{"number":3,"title":"A","url":"https://linear.app/acme/issue/ENG-3/a","labels":{"nodes":[]},"parent":{"number":100,"team":{"key":"ENG"}}},` +
		`{"number":4,"title":"B","url":"https://linear.app/acme/issue/ENG-4/b","labels":{"nodes":[]},"parent":{"number":7,"team":{"key":"OPS"}}},` +
		`{"number":5,"title":"C","url":"https://linear.app/acme/issue/ENG-5/c","labels":{"nodes":[]},"parent":null}]}}}`})
	got, err := l.Ready(t.Context(), "acme/ENG", Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Ref{
		{Workspace: "acme", Team: "ENG", N: 100},
		{Workspace: "acme", Team: "OPS", N: 7},
		{},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d issues, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Parent != w {
			t.Errorf("issue %s: parent = %v, want %v", got[i].Ref, got[i].Parent, w)
		}
	}
	if reqs := f.requests(); len(reqs) != 1 || !strings.Contains(reqs[0].Query, "parent { number team { key } }") {
		t.Errorf("requests %+v, want one Ready query asking for parent", reqs)
	}
}
