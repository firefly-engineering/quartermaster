package run

import (
	"context"
	"slices"
	"testing"
)

// A refusal's reason keeps an error's first line and, from jj's "Caused by:" chain, its root cause.
func TestFirstLine(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"one":    "one",
		" one\n": "one",
		"jj: Internal error: Unexpected error from backend\nCaused by:\n1: Signing error\n2: ssh-keygen failed\n": "jj: Internal error: Unexpected error from backend (2: ssh-keygen failed)",
	} {
		if got := firstLine(in); got != want {
			t.Errorf("firstLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every `me`, in any case, is the developer's login, read once; a list without one reads none.
func TestResolveMe(t *testing.T) {
	t.Parallel()
	users := 0
	gh := func(context.Context, ...string) ([]byte, error) {
		users++
		return []byte("dev\n"), nil
	}
	d := Deps{GH: gh}
	got, err := d.resolveMe(t.Context(), []string{"me", "pal", "Me"})
	if err != nil || !slices.Equal(got, []string{"dev", "pal", "dev"}) || users != 1 {
		t.Errorf("resolveMe = %v, %v, %d reads", got, err, users)
	}
	if got, err := d.resolveMe(t.Context(), got); err != nil || !slices.Equal(got, []string{"dev", "pal", "dev"}) || users != 1 {
		t.Errorf("resolved again = %v, %v, %d reads", got, err, users)
	}
}
