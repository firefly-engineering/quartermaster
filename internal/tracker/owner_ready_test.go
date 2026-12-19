package tracker

import (
	"context"
	"slices"
	"strings"
	"testing"
)

const searchOut = `[
 {"number":1,"title":"a","url":"https://github.com/acme/web/issues/1","labels":[{"name":"ready-for-agent"}],"assignees":[{"login":"bob"}],"repository":{"nameWithOwner":"acme/web"}},
 {"number":2,"title":"b","url":"https://github.com/acme/api/issues/2","labels":[{"name":"ready-for-agent"}],"assignees":[],"repository":{"nameWithOwner":"acme/api"}},
 {"number":3,"title":"c","url":"https://github.com/other/x/issues/3","labels":[{"name":"ready-for-agent"}],"repository":{"nameWithOwner":"other/x"}},
 {"number":4,"title":"d","url":"https://github.com/acme/web/issues/4","labels":[{"name":"bug"}],"repository":{"nameWithOwner":"acme/web"}}
]`

func TestReadyInOwner(t *testing.T) {
	t.Parallel()
	r := &recorder{out: searchOut}
	got, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Filter: Filter{GitHub: "label:backend"}})
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, is := range got {
		refs = append(refs, is.Ref.String())
	}
	if want := []string{"acme/web#1", "acme/api#2"}; !slices.Equal(refs, want) {
		t.Errorf("refs = %v, want %v (other owner and unlabelled dropped)", refs, want)
	}
	if len(r.calls) != 1 {
		t.Fatalf("gh ran %d times, want one search: %v", len(r.calls), r.calls)
	}
	c := strings.Join(r.calls[0], " ")
	for _, want := range []string{"search issues", "--owner acme", "--label ready-for-agent", "--state open", "--archived=false", "(label:backend) is:open"} {
		if !strings.Contains(c, want) {
			t.Errorf("gh ran %q, missing %q", c, want)
		}
	}
	if got[0].Assignees[0] != "bob" {
		t.Errorf("assignees = %v", got[0].Assignees)
	}
}

func TestReadyInOwnerAssignees(t *testing.T) {
	t.Parallel()
	r := &recorder{out: searchOut}
	_, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "acme", Filter: Filter{Assignees: []string{Me}}})
	if err != nil || !strings.Contains(strings.Join(r.calls[0], " "), "--assignee @me") {
		t.Errorf("one assignee: err %v, calls %v, want --assignee @me", err, r.calls)
	}
	// Several: one search, filtered on the results; Me read with gh api user.
	n := 0
	run := func(args ...string) ([]byte, error) {
		n++
		if args[0] == "api" {
			return []byte("bob\n"), nil
		}
		if slices.Contains(args, "--assignee") {
			t.Errorf("several assignees must not go to the search: %v", args)
		}
		return []byte(searchOut), nil
	}
	got, err := NewGitHub(func(_ context.Context, a ...string) ([]byte, error) { return run(a...) }).ReadyInOwner(t.Context(),
		OwnerReadyQuery{Owner: "acme", Filter: Filter{Assignees: []string{Me, "carol"}}})
	if err != nil || len(got) != 1 || got[0].Ref.N != 1 || n != 2 {
		t.Errorf("several assignees: %v, %v, %d calls", got, err, n)
	}
}

func TestReadyInOwnerErrors(t *testing.T) {
	t.Parallel()
	full := "[" + strings.Repeat(`{"repository":{"nameWithOwner":"o/r"}},`, ownerSearchLimit-1) + `{}]`
	for _, c := range []struct{ name, out, want string }{
		{"bad json", "nope", "parse gh's answer"},
		{"cut short", full, "more than one search reads"},
	} {
		r := &recorder{out: c.out}
		_, err := NewGitHub(r.run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := NewGitHub(nil).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o"}); err == nil {
		t.Error("no gh: want an error")
	}
	if _, err := NewGitHub((&recorder{}).run).ReadyInOwner(t.Context(), OwnerReadyQuery{Owner: "o/x"}); err == nil {
		t.Error("bad owner: want an error")
	}
}
