package worklog

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPulse(t *testing.T) {
	t.Parallel()
	var got []string
	run := func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(`{"verdict":"AFK ok","result":"written","committed":true}`), nil
	}
	reset := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	r, err := New(run, "/w/worklog.toml").Pulse(t.Context(), Pulse{Cap: 3, Budgets: []Budget{
		{Account: "work", Windows: []Window{{Name: "5h", Used: 0.4, Elapsed: 0.5, Reset: reset}}},
		{Account: "home", Unknown: "no reading"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"note", "--no-wake", "--config", "/w/worklog.toml", "pulse",
		`{"cap":3,"budgets":[{"account":"work","windows":[{"name":"5h","used":0.4,"elapsed":0.5,"reset":"2026-12-20T14:00:00Z"}]},{"account":"home","unknown":"no reading"}]}`}
	if !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	if r.Verdict != "AFK ok" || r.Result != "written" || !r.Committed {
		t.Errorf("result %+v", r)
	}
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") }, "").Pulse(t.Context(), Pulse{}); err == nil {
		t.Error("failure not reported")
	}
	if _, err := New(func(context.Context, ...string) ([]byte, error) { return []byte("nope"), nil }, "").Pulse(t.Context(), Pulse{}); err == nil {
		t.Error("bad JSON accepted")
	}
}
