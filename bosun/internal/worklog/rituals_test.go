package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestRituals(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"changed":true,"rituals":[` +
			`{"name":"vpn","scope":"global","due":false},` +
			`{"name":"login","scope":"harness:claude","due":true,"why":"check failed: expired"},` +
			`{"name":"gcloud","scope":"project:acme/infra","due":true}],` +
			`"tiers":{"default":"claude","design":"omp"}}`), nil
	}
	r, err := New(run, "/w/worklog.toml").Rituals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--config", "/w/worklog.toml", "rituals", "{}"}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if len(r.States) != 3 || !r.States[0].Global() || r.States[0].Harness() != "" || r.States[0].Project() != "" {
		t.Fatalf("states %+v", r.States)
	}
	if l := r.States[1]; !l.Due || l.Harness() != "claude" || l.Project() != "" || l.Why != "check failed: expired" {
		t.Errorf("login %+v", l)
	}
	if g := r.States[2]; g.Project() != "acme/infra" || g.Harness() != "" || g.Global() {
		t.Errorf("gcloud %+v", g)
	}
	for tier, want := range map[string]string{"": "claude", "design": "omp", "other": "claude"} {
		if h := r.Harness(tier); h != want {
			t.Errorf("Harness(%q) = %q, want %q", tier, h, want)
		}
	}
}

func TestRitualsErrors(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("no note for 2026-12-18 at /v: day_open creates today's")
	}, "")
	if _, err := c.Rituals(t.Context()); !errors.Is(err, ErrNoNote) {
		t.Errorf("no note: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") }, "")
	if _, err := c.Rituals(t.Context()); err == nil || errors.Is(err, ErrNoNote) {
		t.Errorf("failure: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "")
	if _, err := c.Rituals(t.Context()); err == nil {
		t.Error("bad JSON accepted")
	}
}
