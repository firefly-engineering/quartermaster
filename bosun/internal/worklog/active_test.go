package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestActive(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"inactive":["acme/api","acme/web"],"added":["acme/cli"],"committed":true}`), nil
	}
	inactive, err := New(run, "/w/worklog.toml").Active(t.Context(), []string{"acme/api", "acme/cli"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--no-wake", "--config", "/w/worklog.toml", "active", `{"known":["acme/api","acme/cli"]}`}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if !slices.Equal(inactive, []string{"acme/api", "acme/web"}) {
		t.Errorf("inactive %v", inactive)
	}
}

func TestActiveSendsAnEmptyListNotNull(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"inactive":[]}`), nil
	}
	if _, err := New(run, "").Active(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got[len(got)-1] != `{"known":[]}` {
		t.Errorf("args %q", got)
	}
}

func TestActiveErrors(t *testing.T) {
	t.Parallel()
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") }, "").Active(t.Context(), nil); err == nil {
		t.Error("a failing worklog is no error")
	}
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "").Active(t.Context(), nil); err == nil {
		t.Error("bad JSON is no error")
	}
}
