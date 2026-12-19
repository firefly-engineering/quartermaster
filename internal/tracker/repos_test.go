package tracker

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestListRepos(t *testing.T) {
	t.Parallel()
	r := &recorder{out: `[{"nameWithOwner":"acme/web"},{"nameWithOwner":"Acme/api"}]`}
	got, err := NewGitHub(r.run).ListRepos(t.Context(), "acme")
	if err != nil || !slices.Equal(got, []string{"Acme/api", "acme/web"}) {
		t.Fatalf("ListRepos = %v, %v", got, err)
	}
	if len(r.calls) != 1 || !slices.Contains(r.calls[0], "--no-archived") || !slices.Contains(r.calls[0], "acme") {
		t.Errorf("gh ran %v, want one repo list --no-archived of acme", r.calls)
	}
}

func TestListReposErrors(t *testing.T) {
	t.Parallel()
	full := "[" + strings.Repeat(`{"nameWithOwner":"o/r"},`, repoListLimit-1) + `{"nameWithOwner":"o/r"}]`
	for _, c := range []struct {
		name, owner, out string
		err              error
		want             string
	}{
		{"gh fails", "o", "", errors.New("boom"), "list repos of o: gh: boom"},
		{"bad json", "o", "nope", nil, "parse gh's answer"},
		{"other owner", "o", `[{"nameWithOwner":"p/r"}]`, nil, `gh gave "p/r"`},
		{"bad owner", "o/x", "[]", nil, "not a GitHub owner"},
		{"cut short", "o", full, nil, "more than one listing reads"},
	} {
		r := &recorder{out: c.out, err: c.err}
		_, err := NewGitHub(r.run).ListRepos(t.Context(), c.owner)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := NewGitHub(nil).ListRepos(t.Context(), "o"); err == nil {
		t.Error("no gh: want an error")
	}
}
