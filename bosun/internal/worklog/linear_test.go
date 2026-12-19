package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestLinears(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"projects":[{"repo":"acme/api"},{"repo":"acme/web","linear":{"team":"acme/ENG","project":"Checkout"}},` +
			`{"repo":"acme/cli","linear":{"team":"acme/OPS"}}]}`), nil
	}
	m, err := New(run, "/w/worklog.toml").Linears(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--config", "/w/worklog.toml", "projects", "{}"}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if len(m) != 2 || m["acme/cli"].Team != "acme/OPS" || m["acme/cli"].Project != nil ||
		m["acme/web"].Team != "acme/ENG" || m["acme/web"].Project == nil || *m["acme/web"].Project != "Checkout" {
		t.Errorf("linears %+v", m)
	}
}

func TestLinearsErrors(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("unknown verb \"projects\"") }, "")
	if _, err := c.Linears(t.Context()); err == nil {
		t.Error("failure accepted")
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "")
	if _, err := c.Linears(t.Context()); err == nil {
		t.Error("bad JSON accepted")
	}
}
