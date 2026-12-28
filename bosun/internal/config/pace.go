package config

import (
	"errors"
	"fmt"
	"time"
)

// Pace is the [pace] table: how often a full tick runs when the timer fires more often than that
// (docs/bosun.md, "Pace"). All are Go durations and have no default, and all but probe must
// be stated: without the table every firing is a full tick.
type Pace struct {
	Active string `toml:"active"` // between two full ticks while things are changing
	Idle   string `toml:"idle"`   // between two full ticks otherwise
	Hold   string `toml:"hold"`   // how long after the last change bosun stays active
	// Probe is how often the timer fires, which bosun cannot see; "" is not stated. It counts in Gap alone.
	Probe string `toml:"probe"`
}

// Durations returns the three durations of a validated table.
func (p Pace) Durations() (active, idle, hold time.Duration) {
	active, _ = time.ParseDuration(p.Active)
	idle, _ = time.ParseDuration(p.Idle)
	hold, _ = time.ParseDuration(p.Hold)
	return active, idle, hold
}

// Gap is the longest time between two full ticks of a validated table: a firing just before idle has passed
// finds nothing due, and the next is a probe later. With no probe stated it is idle alone.
func (p Pace) Gap() time.Duration {
	_, idle, _ := p.Durations()
	probe, _ := time.ParseDuration(p.Probe)
	return idle + probe
}

// validate reports why p is not a pace table.
func (p Pace) validate() error {
	var errs []error
	for _, k := range []struct{ name, v string }{{"active", p.Active}, {"idle", p.Idle}, {"hold", p.Hold}} {
		if d, err := time.ParseDuration(k.v); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s %q: want a positive duration such as \"60s\"", k.name, k.v))
		}
	}
	if p.Probe != "" {
		if d, err := time.ParseDuration(p.Probe); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("probe %q: want a positive duration such as \"30s\", or no key", p.Probe))
		}
	}
	if active, idle, _ := p.Durations(); errs == nil && idle < active {
		errs = append(errs, errors.New("idle: want at least active"))
	}
	return errors.Join(errs...)
}
