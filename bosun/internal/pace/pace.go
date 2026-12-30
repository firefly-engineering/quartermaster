// Package pace is how bosun decides whether a firing of its timer runs a full tick
// (docs/bosun.md, "Pace", ADR 0026): the pace state it keeps between ticks in pace.json of its
// state directory (last tick's end, last change, low budget, reports seen), and the rule over it.
// The wake file, which the worklog writes, is beside it.
//
// The package reads neither the environment nor the cwd: the caller gives the paths and the time.
package pace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	// File is the state file's name, in bosun's state directory.
	File = "pace.json"
	// WakeFile is the wake file's name, in bosun's state directory: its being there is a
	// pending wake.
	WakeFile = "wake"
	// tolerance is how early a tick may run and still count as due: the timer's firings do not
	// land to the second.
	tolerance = 2 * time.Second
)

// Why a full tick runs.
const (
	Wake   = "wake"
	Report = "report"
	Active = "active"
	Idle   = "idle"
)

// State is what the last full ticks left.
type State struct {
	Ended   time.Time `json:"ended"`   // the end of the last full tick
	Changed time.Time `json:"changed"` // the last tick that saw or made a change
	// Low is whether that tick found the rate-limit budget of every GitHub identity that the merge and
	// dispatch passes use low, which keeps the pace idle.
	Low bool `json:"low,omitempty"`
	// Reports are the hashes, by record id, of the unapplied reports that tick started with: a
	// report bosun has already ticked for does not call for another.
	Reports map[string]string `json:"reports,omitempty"`
}

// Load reads the state at path. A file that is missing or does not parse is the zero State,
// which is due at once.
func Load(path string) State {
	var s State
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &s) != nil {
		return State{}
	}
	return s
}

// Save writes the state, replacing the file whole.
func (s State) Save(path string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp" // one writer at a time: the pass lock
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// IsActive reports whether bosun is active at now: a change less than hold ago, and not
// every budget low.
func (s State) IsActive(now time.Time, hold time.Duration) bool {
	return !s.Low && !s.Changed.IsZero() && now.Before(s.Changed.Add(hold))
}

// Due is the reason a full tick is due by the clock alone, Active or Idle, or "" when the
// pace's interval has not passed since the last one ended.
func (s State) Due(now time.Time, active, idle, hold time.Duration) string {
	reason, interval := Idle, idle
	if s.IsActive(now, hold) {
		reason, interval = Active, active
	}
	if !s.Ended.IsZero() && !s.Ended.After(now) && now.Add(tolerance).Before(s.Ended.Add(interval)) {
		return ""
	}
	return reason
}

// Pending reports whether a wake waits at path.
func Pending(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Take clears the wake at path and reports whether there was one. A wake written after it
// stays for the next firing.
func Take(path string) (bool, error) {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
