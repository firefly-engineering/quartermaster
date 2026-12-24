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
			`"models":[{"name":"weak","channels":[{"harness":"agy","quota":{"account":"gem","pool":"Gemini Models"}}]},` +
			`{"name":"strong","channels":[{"harness":"claude","quota":{"account":"claude"}},` +
			`{"harness":"agy","quota":{"account":"gem","pool":"Claude and GPT models"}}]}],` +
			`"tier_minimum":{"default":"strong","basic":"weak"},"harnesses":{"agy":{"kind":"antigravity","account":"gem"}}}`), nil
	}
	r, err := New(run, "/w/worklog.toml").Rituals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--no-wake", "--config", "/w/worklog.toml", "rituals", "{}"}; !slices.Equal(got, want) {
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
	if r.Harnesses["agy"] != (Harness{Kind: "antigravity", Account: "gem"}) {
		t.Errorf("harnesses %+v", r.Harnesses)
	}
	for tier, want := range map[string][]string{"": {"strong"}, "other": {"strong"}, "basic": {"weak", "strong"}} {
		var got []string
		for _, m := range r.Qualifying(tier) {
			got = append(got, m.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("Qualifying(%q) = %q, want %q", tier, got, want)
		}
	}
	if s := r.Qualifying("basic")[1].Channels[1]; s.Harness != "agy" || s.Quota != (Quota{Account: "gem", Pool: "Claude and GPT models"}) {
		t.Errorf("channel %+v", s)
	}
}

func TestRitualsErrors(t *testing.T) {
	t.Parallel()
	c := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") }, "")
	if _, err := c.Rituals(t.Context()); err == nil {
		t.Errorf("failure: %v", err)
	}
	c = New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "")
	if _, err := c.Rituals(t.Context()); err == nil {
		t.Error("bad JSON accepted")
	}
}
