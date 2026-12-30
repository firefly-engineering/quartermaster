package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestProfile(t *testing.T) {
	t.Parallel()
	var got []string
	p, err := New(func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"profile":"work","projects":["acme/*","me/tool"],"choices":["work","none","off"]}`), nil
	}, "").Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"note", "--no-wake", "profile", "{}"}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if !p.InForce() || p.Off() {
		t.Errorf("%+v is not in force", p)
	}
	for repo, want := range map[string]bool{"acme/web": true, "Acme/API": true, "me/Tool": true, "me/other": false, "acme2/web": false} {
		if p.Has(repo) != want {
			t.Errorf("Has(%s) = %v", repo, !want)
		}
	}
	for _, name := range []string{"", "none", "off"} {
		p.Name = name
		if p.InForce() || p.Has("acme/web") || p.Off() != (name == "off") {
			t.Errorf("%q: %+v", name, p)
		}
	}
}

func TestProfileErrors(t *testing.T) {
	t.Parallel()
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") }, "").Profile(t.Context()); err == nil {
		t.Error("a failing worklog is no error")
	}
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "").Profile(t.Context()); err == nil {
		t.Error("bad JSON is no error")
	}
}
