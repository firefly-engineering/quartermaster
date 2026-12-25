package tracker

import (
	"context"
	"testing"
	"time"
)

func TestGitHubReopenedAt(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		state, nodes string
		want         time.Time
	}{
		"reopened":     {"OPEN", `{"createdAt":"2026-10-05T09:00:00Z"}`, at},
		"never":        {"OPEN", "", time.Time{}},
		"closed again": {"CLOSED", `{"createdAt":"2026-10-05T09:00:00Z"}`, time.Time{}},
	} {
		g := NewGitHub(func(context.Context, ...string) ([]byte, error) {
			return []byte(`{"data":{"repository":{"issue":{"state":"` + c.state + `","timelineItems":{"nodes":[` + c.nodes + `]}}}}}`), nil
		})
		got, err := g.ReopenedAt(t.Context(), Ref{Repo: "o/r", N: 1})
		if err != nil || !got.Equal(c.want) {
			t.Errorf("%s: %v, %v, want %v", name, got, err, c.want)
		}
	}
}

func TestLinearReopenedAt(t *testing.T) {
	t.Parallel()
	l, _ := newLinear(t, map[string]string{"History": `{"data":{"issue":{"state":{"type":"unstarted"},"history":{"nodes":[` +
		`{"createdAt":"2026-10-07T09:00:00Z","fromState":{"type":"unstarted"},"toState":{"type":"started"}},` +
		`{"createdAt":"2026-10-05T09:00:00Z","fromState":{"type":"completed"},"toState":{"type":"unstarted"}},` +
		`{"createdAt":"2026-10-06T09:00:00Z","fromState":null,"toState":null}]}}}}`})
	got, err := l.ReopenedAt(t.Context(), eng412)
	if want := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC); err != nil || !got.Equal(want) {
		t.Errorf("%v, %v, want %v", got, err, want)
	}
}
