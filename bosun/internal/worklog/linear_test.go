package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestProjects(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"default_accounts":["antigravity","claude"],"account_kinds":{"antigravity":"antigravity","claude":"claude","work":"claude"},"projects":[` +
			`{"repo":"acme/*","linear":{"team":"acme/ENG"},"accounts":["work"]},` +
			`{"repo":"acme/oss","linear":{"team":"acme/ENG"},"accounts":["claude"]},` +
			`{"repo":"acme/web","linear":{"team":"acme/ENG","project":"Checkout"},"accounts":["work"]}]}`), nil
	}
	pcs, err := New(run, "/w/worklog.toml").Projects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--no-wake", "--config", "/w/worklog.toml", "projects", "{}"}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("acme/api"), []string{"work"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(acme/api) = %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("Acme/api"), []string{"work"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(Acme/api) = %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("acme/oss"), []string{"claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(acme/oss) = %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("Acme/OSS"), []string{"claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(Acme/OSS) = %q, want %q", got, want)
	}
	if got, want := pcs.AccountsFor("me/other"), []string{"antigravity", "claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(me/other) = %q, want %q", got, want)
	}
	if l, ok := pcs.LinearFor("acme/api"); !ok || l.Team != "acme/ENG" || l.Project != nil {
		t.Errorf("LinearFor(acme/api) = %+v, %v", l, ok)
	}
	if l, ok := pcs.LinearFor("acme/web"); !ok || l.Project == nil || *l.Project != "Checkout" {
		t.Errorf("LinearFor(acme/web) = %+v, %v", l, ok)
	}
	if pcs.AccountKinds["antigravity"] != "antigravity" || pcs.AccountKinds["work"] != "claude" {
		t.Errorf("AccountKinds = %v", pcs.AccountKinds)
	}
}

func TestProjectsErrors(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("unknown verb \"projects\"") }, "")
	if _, err := c.Projects(t.Context()); err == nil {
		t.Error("failure accepted")
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "")
	if _, err := c.Projects(t.Context()); err == nil {
		t.Error("bad JSON accepted")
	}
}
