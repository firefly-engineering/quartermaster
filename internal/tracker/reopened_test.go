package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"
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

func TestBeadworkReopenedAt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	t.Run("create close reopen returns reopen time in UTC", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{replies: map[string]string{"history": `[
			{"hash":"aaa","timestamp":"2026-05-20 08:00","author":"ann","intent":"create bw-a1b2"},
			{"hash":"bbb","timestamp":"2026-05-21 14:30","author":"ann","intent":"close bw-a1b2"},
			{"hash":"ccc","timestamp":"2026-05-22 07:05","author":"ann","intent":"reopen bw-a1b2"}
		]`}}
		got, err := f.tracker().ReopenedAt(ctx, bwRef)
		if err != nil {
			t.Fatal(err)
		}
		if want := (bwCall{"/checkouts/o/r", []string{"history", "bw-a1b2", "--json"}}); len(f.calls) != 1 ||
			f.calls[0].dir != want.dir || !slices.Equal(f.calls[0].args, want.args) {
			t.Errorf("calls %+v, want %+v", f.calls, want)
		}
		want := time.Date(2026, 5, 22, 7, 5, 0, 0, time.UTC)
		if !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("got %v (%s), want %v (UTC)", got, got.Location(), want)
		}
	})
	t.Run("latest reopen regardless of order and word boundary", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{replies: map[string]string{"history": `[
			{"hash":"ddd","timestamp":"2026-05-24 12:00","author":"ann","intent":"comment reopen bw-a1b2"},
			{"hash":"ccc","timestamp":"2026-05-23 11:15","author":"ann","intent":"  reopen\tbw-a1b2"},
			{"hash":"bbb","timestamp":"2026-05-22 07:05","author":"ann","intent":"reopen"},
			{"hash":"eee","timestamp":"2026-05-25 09:00","author":"ann","intent":"reopened bw-a1b2"}
		]`}}
		got, err := f.tracker().ReopenedAt(ctx, bwRef)
		if err != nil {
			t.Fatal(err)
		}
		want := time.Date(2026, 5, 23, 11, 15, 0, 0, time.UTC)
		if !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("no reopen gives zero and no error", func(t *testing.T) {
		t.Parallel()
		for name, reply := range map[string]string{
			"create and close": `[{"hash":"a","timestamp":"2026-05-20 08:00","author":"ann","intent":"create bw-a1b2"},{"hash":"b","timestamp":"2026-05-21 14:30","author":"ann","intent":"close bw-a1b2"}]`,
			"empty":            `[]`,
			"null":             `null`,
		} {
			f := &fakeBW{replies: map[string]string{"history": reply}}
			got, err := f.tracker().ReopenedAt(ctx, bwRef)
			if err != nil || !got.IsZero() {
				t.Errorf("%s: got %v, %v, want zero and nil", name, got, err)
			}
		}
	})
	t.Run("malformed timestamp errors naming the task", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{replies: map[string]string{"history": `[{"hash":"c","timestamp":"2026-05-22T07:05:00Z","author":"ann","intent":"reopen bw-a1b2"}]`}}
		_, err := f.tracker().ReopenedAt(ctx, bwRef)
		if err == nil || !strings.Contains(err.Error(), bwRef.String()) {
			t.Errorf("err %v, want error naming %s", err, bwRef)
		}
	})
	t.Run("errors and invalid refs", func(t *testing.T) {
		t.Parallel()
		f := &fakeBW{}
		if _, err := f.tracker().ReopenedAt(ctx, Ref{Repo: "o/r", N: 1}); err == nil || len(f.calls) != 0 {
			t.Errorf("github ref: err %v, calls %+v", err, f.calls)
		}
		nf := &fakeBW{err: errors.New(`error: no issue found matching "bw-a1b2"`)}
		if _, err := nf.tracker().ReopenedAt(ctx, bwRef); !errors.Is(err, ErrNotFound) {
			t.Errorf("not found: err %v", err)
		}
		bad := &fakeBW{replies: map[string]string{"history": `not json`}}
		if _, err := bad.tracker().ReopenedAt(ctx, bwRef); err == nil || !strings.Contains(err.Error(), bwRef.String()) {
			t.Errorf("bad json: err %v", err)
		}
	})
}
