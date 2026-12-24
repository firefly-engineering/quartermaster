package pace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDue(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	const active, idle, hold = time.Minute, 5 * time.Minute, 15 * time.Minute
	quiet := State{Ended: t0}
	busy := State{Ended: t0, Changed: t0}
	low := State{Ended: t0, Changed: t0, Low: true}
	for _, c := range []struct {
		name  string
		s     State
		after time.Duration
		want  string
	}{
		{"never ran", State{}, 0, Idle},
		{"idle, too soon", quiet, 30 * time.Second, ""},
		{"idle, due", quiet, idle, Idle},
		{"active, too soon", busy, 30 * time.Second, ""},
		{"active, due", busy, active, Active},
		{"hold over, too soon", State{Ended: t0.Add(hold), Changed: t0}, hold + active, ""},
		{"hold over, due", State{Ended: t0.Add(hold), Changed: t0}, hold + idle, Idle},
		{"low budget keeps the idle pace", low, active, ""},
		{"low budget, due", low, idle, Idle},
		{"a clock set back", State{Ended: t0.Add(time.Hour)}, 0, Idle},
	} {
		if got := c.s.Due(t0.Add(c.after), active, idle, hold); got != c.want {
			t.Errorf("%s: Due = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStateAndWake(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", File)
	want := State{Ended: time.Unix(10, 0).UTC(), Reports: map[string]string{"a": "h"}}
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); !got.Ended.Equal(want.Ended) || got.Reports["a"] != "h" {
		t.Errorf("Load = %+v", got)
	}

	wake := filepath.Join(dir, WakeFile)
	if was, err := Take(wake); was || err != nil || Pending(wake) {
		t.Errorf("no wake: Take = %v, %v", was, err)
	}
	if err := os.WriteFile(wake, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !Pending(wake) {
		t.Error("Pending = false with a wake file")
	}
	if was, err := Take(wake); !was || err != nil || Pending(wake) {
		t.Errorf("Take = %v, %v", was, err)
	}
}
